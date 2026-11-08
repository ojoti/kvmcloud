package coreapi

// 控制台用户名密码登录体系（v0.6.0）。
//
// 会话模型（纯 Redis，零新表）：
//   - 会话键 kvmcloud:session:v1:<sha256(token)> → HMAC 签名 JSON 快照
//     {claims, signature}，TTL 24h；签名同时绑定原始 token，防止记录互换；
//   - 滑动续期 / 删除 / 纪元读取全部经 Cache.Eval Lua（不改 Cache 接口）；
//   - 纪元 kvmcloud:epoch:v1:<principal_id>：改密码 / 禁用即 INCR，
//     会话内 epoch 落后即失效——改密自动踢全部旧会话，无索引、零 DB 查询；
//   - 登录限速：同用户名 5 次失败锁 15 分钟（Lua INCR+EXPIRE 原子）。
//
// 密码：bcrypt cost 12；哈希永不回显、不进日志/审计。
// 双轨兼容：authenticate 钩子先查会话，未命中回退静态令牌（break-glass）。
//
// RLS：登录路径查 principals（无 RLS）→ 绑定 app.principal_id 后查
// tenant_memberships（006 的 auth_membership_lookup 策略）。

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"

	"github.com/kvm-cloud/platform/internal/coredb"
)

const (
	sessionTTL      = 24 * time.Hour
	bcryptCost      = 12
	loginFailMax    = 5
	loginLockWindow = 15 * time.Minute
	// 单 IP 维度阈值更宽松：同一 NAT 出口常有多个合法用户，
	// 太紧会误伤；但足以挡住"换用户名刷爆"的来源。
	loginIPFailMax = 30
)

// dummyBcryptHash 用于"用户不存在"分支的等时校验。
// bcrypt 的耗时由 cost 决定、与输入无关，对任意口令比一次即可让
// 存在/不存在用户的分支耗时接近，消除用户名枚举的时序侧信道。
// 这是固定测试向量，不含任何真实凭据。
const dummyBcryptHash = "$2a$12$C6UzMDM.H6dfI/f/IKcEe.7Pz0eC4YQZ0ZLBnF0mPJ0lK0Q6n8XEi"

// 登录限速：INCR + 首次 EXPIRE（原子）。
const luaLoginFail = `local c = redis.call('INCR', KEYS[1])
if c == 1 then redis.call('EXPIRE', KEYS[1], ARGV[1]) end
return c`

// 会话滑动续期：键存在则重置 TTL。
const luaSessionTouch = `if redis.call('EXISTS', KEYS[1]) == 1 then
  redis.call('EXPIRE', KEYS[1], ARGV[1]) return 1 end return nil`

// 会话原子删除。
const luaSessionDel = `redis.call('DEL', KEYS[1]) return 1`

// sessionClaims 会话 JSON 快照（Redis 值）。
type sessionClaims struct {
	PrincipalID string   `json:"principal_id"`
	TenantID    string   `json:"tenant_id"`
	Username    string   `json:"username"`
	Role        string   `json:"role"`
	Scopes      []string `json:"scopes"`
	Epoch       int64    `json:"epoch"`
	// ScopesVersion 签发时的 roleScopesVersion；不一致即旧会话，强制重登。
	ScopesVersion int `json:"scopes_version"`
}

type signedSessionClaims struct {
	Claims    sessionClaims `json:"claims"`
	Signature string        `json:"signature"`
}

func sessionKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "kvmcloud:session:v1:" + hex.EncodeToString(sum[:])
}

func epochKey(principalID string) string {
	return "kvmcloud:epoch:v1:" + principalID
}

// loginFailAccountKey 按“用户名 + 来源 IP”计数。
// 不能只按用户名计数，否则攻击者只要知道账号名，就能从多个 IP
// 触发失败次数，把合法用户锁在门外。
func loginFailAccountKey(username, ip string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(username) + "\x00" + ip))
	return "kvmcloud:login-fail-account:v1:" + hex.EncodeToString(sum[:])
}

// loginFailIPKey 按来源 IP 计数的失败键（与用户名键分离，双维度限速）。
func loginFailIPKey(ip string) string {
	return "kvmcloud:login-fail-ip:v1:" + ip
}

// clientIP 取 TCP 对端地址，不信任未显式配置的 X-Forwarded-For 等请求头。
func clientIP(c *gin.Context) string {
	ip := c.RemoteIP()
	if ip == "" {
		return "unknown"
	}
	return ip
}

// loginBlocked 判断是否处于锁定期（只读检查，不写计数）。
// 账号-IP 维度与 IP 维度任一超阈值即拒绝；Redis 故障或损坏状态返回错误。
func (a *API) loginBlocked(ctx context.Context, username, ip string) (bool, error) {
	read := func(key string, max int64) (bool, error) {
		raw, err := a.Redis.Get(ctx, key)
		if errors.Is(err, ErrCacheMiss) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 {
			return false, errors.New("invalid login limiter state")
		}
		return n >= max, nil
	}
	blocked, err := read(loginFailAccountKey(username, ip), loginFailMax)
	if err != nil || blocked {
		return blocked, err
	}
	return read(loginFailIPKey(ip), loginIPFailMax)
}

// noteLoginFailure 记一次失败（账号-IP 与 IP 两个维度都记）。
// 只在"密码确实错误"时调用——历史上每次请求（含成功）都先自增，
// 导致匿名 6 次请求就能把 admin 锁死 15 分钟（M-02）。
func (a *API) noteLoginFailure(ctx context.Context, username, ip string) error {
	win := int(loginLockWindow.Seconds())
	if _, err := a.Redis.Eval(ctx, luaLoginFail, []string{loginFailAccountKey(username, ip)}, win); err != nil {
		return err
	}
	_, err := a.Redis.Eval(ctx, luaLoginFail, []string{loginFailIPKey(ip)}, win)
	return err
}

// clearLoginFailures 登录成功后清两个维度的计数。
func (a *API) clearLoginFailures(ctx context.Context, username, ip string) error {
	if _, err := a.Redis.Eval(ctx, luaSessionDel, []string{loginFailAccountKey(username, ip)}); err != nil {
		return err
	}
	_, err := a.Redis.Eval(ctx, luaSessionDel, []string{loginFailIPKey(ip)})
	return err
}

// roleScopesVersion scope 集合的版本号。角色 scope 有增删时递增：
// 旧会话（版本落后）在下次请求即被判失效，强制重新登录拿到新 scope——
// 避免"升级后老会话缺新权限，页面莫名 403"。
// v3：owner 拆分平台级 scope（H-09）；v4：充值改为平台专用 scope（H-07）。
const roleScopesVersion = 4

// platformOnlyScopes 仅平台租户（平台管理员）可持有的 scope：
//   - platform:read   跨租户对账/平台数据
//   - settings:*      全局 TLS/系统设置（影响整面）
//   - nodes:enroll    签发节点接入令牌（可注册任意节点）
//   - billing:topup   平台代充值入账
//
// 租户 owner 持有它们 = 租户管理员能替换全平台证书/读全部租户账务（H-09）。
var platformOnlyScopes = []string{"platform:read", "settings:read", "settings:write", "nodes:enroll", "legacy:admin", "billing:topup"}

// roleScopes membership 角色 → scope 全集（tenantID 用于平台管理员附加）。
// 注意：新增/使用的 scope 必须在对应角色里出现，否则 handler 的
// principal(c, "<scope>") 会 403——历史上 owner 漏了 volumes:read 导致
// 云盘页 403（见 v0.6.1）。
// 平台租户（PlatformTenantID）的主体附加 platformOnlyScopes；其他租户的
// owner/operator 只拿租户级 scope。
func roleScopes(role, tenantID string) []string {
	var base []string
	switch role {
	case "owner":
		base = []string{"vms:write", "vms:read", "nodes:read", "tenants:read",
			"images:read", "images:write", "dashboard:read", "billing:write", "billing:read",
			"audit:read", "volumes:read", "volumes:write", "bandwidth:priority:high"}
	case "operator":
		base = []string{"vms:write", "vms:read", "nodes:read", "tenants:read",
			"images:read", "images:write", "dashboard:read", "billing:read",
			"audit:read", "volumes:read", "volumes:write"}
	case "viewer":
		base = []string{"vms:read", "nodes:read", "tenants:read", "images:read",
			"dashboard:read", "billing:read", "audit:read", "volumes:read"}
	case "billing":
		base = []string{"billing:read", "billing:write", "dashboard:read"}
	default:
		return nil
	}
	// 平台附加只给 owner（平台管理员的成员关系角色）：
	// viewer/operator/billing 即使在平台租户下也不该拿到 settings:write。
	if tenantID == coredb.PlatformTenantID && role == "owner" {
		base = append(append([]string{}, base...), platformOnlyScopes...)
	}
	return base
}

// hashPassword bcrypt（cost 12）。
func hashPassword(plain string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(plain), bcryptCost)
	return string(b), err
}

// loginRequest 登录请求体。
type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Login POST /api/v1/auth/login（公开端点；限速 + fail-closed）。
func (a *API) Login(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	// 忽略 Idempotency-Key（不拒绝）：登录路径不参与幂等缓存，会话 token 每次
	// 现签，因此"重放已缓存的密钥"在实现上不可能发生——忽略即可满足安全意图。
	// 历史上这里返回 400 secret_replay_not_supported，而前端 api.js 对所有写
	// 请求统一带幂等键，导致登录被自己的客户端打死，且错误码对用户不可读。
	var req loginRequest
	if !strictJSON(c, &req) {
		return
	}
	req.Username = strings.ToLower(strings.TrimSpace(req.Username))
	if req.Username == "" || req.Password == "" || len(req.Username) > 64 {
		fail(c, http.StatusUnprocessableEntity, "invalid_credentials")
		return
	}
	ctx := c.Request.Context()
	ip := clientIP(c)

	// 限速：锁定期内直接 429（只读检查，不自增——自增即会被匿名请求滥用）。
	// 用户名维度挡定向爆破，IP 维度挡"换用户名刷爆"（M-02）。
	blocked, err := a.loginBlocked(ctx, req.Username, ip)
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "login_limiter_unavailable")
		return
	}
	if blocked {
		fail(c, http.StatusTooManyRequests, "login_locked")
		return
	}

	p, err := a.verifyPassword(ctx, req.Username, req.Password)
	if err != nil {
		// 区分"凭据错误"与"后端故障"（v0.9.3）：
		// 迁移失败/表缺失时把 DB 错误报成 401「用户名或密码错误」会让管理员
		// 反复试密码而永远找不到真正原因。
		if isBackendFailure(err) {
			fail(c, http.StatusServiceUnavailable, "auth_backend_unavailable")
			return
		}
		// 只在"确实是凭据问题"时计数：用户不存在 / 密码错 / 账号禁用 / 未设密码。
		// 后端故障与审计异常不计（否则运维一故障就把管理员锁在门外）。
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errBadCredentials) ||
			errors.Is(err, errPrincipalDisabled) || errors.Is(err, errNoPasswordSet) {
			if err := a.noteLoginFailure(ctx, req.Username, ip); err != nil {
				fail(c, http.StatusServiceUnavailable, "login_limiter_unavailable")
				return
			}
		}
		fail(c, http.StatusUnauthorized, "invalid_credentials")
		return
	}

	if err := a.clearLoginFailures(ctx, req.Username, ip); err != nil {
		fail(c, http.StatusServiceUnavailable, "login_limiter_unavailable")
		return
	}
	token, exp, err := a.issueSession(ctx, p)
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "session_unavailable")
		return
	}
	// 审计（append-only）：actor = 登录主体。
	if err := a.auditNoTx(ctx, p, "logins", "principal", p.ID); err != nil {
		// 审计失败不阻断登录（append-only 表不可用属部署级异常，已记日志层）。
		_ = err
	}
	c.Header("X-Session-Expires", exp.Format(http.TimeFormat))
	c.JSON(http.StatusOK, gin.H{"token": token, "expires_at": exp,
		"principal": gin.H{"id": p.ID, "tenant_id": p.TenantID, "username": p.Username}})
}

// errBadCredentials / errPrincipalDisabled 业务性拒绝（与后端故障区分）。
var (
	errBadCredentials    = errors.New("password mismatch")
	errPrincipalDisabled = errors.New("principal disabled")
	errNoPasswordSet     = errors.New("no password set")
)

// isBackendFailure 判断错误是否属"后端不可用"（连接/权限/表缺失），
// 而非用户凭据问题。用于把 503 与 401 分开，避免误导排查方向。
func isBackendFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errBadCredentials) ||
		errors.Is(err, errPrincipalDisabled) || errors.Is(err, errNoPasswordSet) {
		return false
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "42P01", "3F000", // undefined_table / invalid_schema_name
			"42501",                                              // insufficient_privilege
			"08000", "08003", "08006", "08001", "08004", "08007": // connection exceptions
			return true
		}
	}
	// 驱动层错误（连接失败/超时）也归为后端故障。
	return true
}

// verifyPassword 用户名 + 密码校验（principals 无 RLS；membership 经 RLS 绑定查询）。
func (a *API) verifyPassword(ctx context.Context, username, password string) (Principal, error) {
	var (
		id       uuid.UUID
		hash     sql.NullString
		disabled sql.NullTime
	)
	err := a.DB.QueryRowContext(ctx,
		"SELECT id, password_hash, disabled_at FROM kvmcloud_core.principals WHERE username = $1",
		username).Scan(&id, &hash, &disabled)
	if err != nil {
		// 等时处理（M-01）：用户不存在时也跑一次 bcrypt，使两条分支耗时接近，
		// 避免攻击者按响应时间枚举账号。耗时与口令内容无关，只为消耗同等 CPU。
		_ = bcrypt.CompareHashAndPassword([]byte(dummyBcryptHash), []byte(password))
		return Principal{}, err // sql.ErrNoRows → 上层按失败计数
	}
	if disabled.Valid {
		return Principal{}, errPrincipalDisabled
	}
	if !hash.Valid || hash.String == "" {
		return Principal{}, errNoPasswordSet
	}
	if bcrypt.CompareHashAndPassword([]byte(hash.String), []byte(password)) != nil {
		return Principal{}, errBadCredentials
	}
	// 绑定 principal 身份后查成员关系（006 auth_membership_lookup 策略）。
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return Principal{}, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.principal_id', $1, true)", id.String()); err != nil {
		return Principal{}, err
	}
	var tenantID, role string
	err = tx.QueryRowContext(ctx,
		"SELECT tenant_id::text, role FROM kvmcloud_core.tenant_memberships WHERE principal_id = $1 ORDER BY role LIMIT 1",
		id.String()).Scan(&tenantID, &role)
	if err != nil {
		return Principal{}, err
	}
	if err = tx.Commit(); err != nil {
		return Principal{}, err
	}
	tid, err := uuid.Parse(tenantID)
	if err != nil {
		return Principal{}, err
	}
	scopes := map[string]bool{}
	for _, s := range roleScopes(role, tenantID) {
		scopes[s] = true
	}
	return Principal{ID: id, TenantID: tid, Scopes: scopes, Username: username, Role: role}, nil
}

// issueSession 签发会话（SetNX + epoch 快照）。
func (a *API) issueSession(ctx context.Context, p Principal) (token string, expires time.Time, err error) {
	if len(a.sessionHMACKey) < 32 {
		return "", time.Time{}, errors.New("session signing key unavailable")
	}
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return "", time.Time{}, err
	}
	token = hex.EncodeToString(raw)
	epoch := a.currentEpoch(ctx, p.ID.String())
	claims := sessionClaims{
		PrincipalID: p.ID.String(), TenantID: p.TenantID.String(),
		Username: p.Username, Role: p.Role,
		Scopes: sortedScopes(p.Scopes), Epoch: epoch,
		ScopesVersion: roleScopesVersion,
	}
	signature, err := signSessionClaims(a.sessionHMACKey, token, claims)
	if err != nil {
		return "", time.Time{}, err
	}
	value, err := json.Marshal(signedSessionClaims{Claims: claims, Signature: signature})
	if err != nil {
		return "", time.Time{}, err
	}
	ok, err := a.Redis.SetNX(ctx, sessionKey(token), string(value), sessionTTL)
	if err != nil || !ok {
		return "", time.Time{}, errors.New("session write failed")
	}
	return token, a.Now().UTC().Add(sessionTTL), nil
}

// resolveSession 会话还原 + 纪元校验 + 滑动续期；失效返回 false。
func (a *API) resolveSession(ctx context.Context, token string) (Principal, bool) {
	return ResolveSession(ctx, a.Redis, token, a.sessionHMACKey)
}

// ResolveSession 包级会话还原（authenticate 钩子在 API 实例创建前声明，
// 故不依赖实例；调用方必须传入持久化的 32 字节签名密钥。
// 纪元或签名不匹配时会话失效。
func ResolveSession(ctx context.Context, cache Cache, token string, signingKey ...[]byte) (Principal, bool) {
	if cache == nil || len(signingKey) != 1 || len(signingKey[0]) < 32 {
		return Principal{}, false
	}
	raw, err := cache.Get(ctx, sessionKey(token))
	if err != nil {
		return Principal{}, false
	}
	var record signedSessionClaims
	if json.Unmarshal([]byte(raw), &record) != nil || !verifySessionClaims(signingKey[0], token, record.Claims, record.Signature) {
		return Principal{}, false
	}
	claims := record.Claims
	// 角色 scope 定义变更后旧会话失效（例如 v0.6.1 给 owner 补 volumes:read）。
	if claims.ScopesVersion != roleScopesVersion {
		_, _ = cache.Eval(ctx, luaSessionDel, []string{sessionKey(token)})
		return Principal{}, false
	}
	var want int64
	v, err := cache.Get(ctx, epochKey(claims.PrincipalID))
	if err == nil {
		want, err = strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			return Principal{}, false
		}
	} else if !errors.Is(err, ErrCacheMiss) {
		return Principal{}, false
	}
	if want != claims.Epoch {
		// 改密 / 禁用后旧会话一律失效（并清理）。
		_, _ = cache.Eval(ctx, luaSessionDel, []string{sessionKey(token)})
		return Principal{}, false
	}
	_, _ = cache.Eval(ctx, luaSessionTouch, []string{sessionKey(token)},
		int(sessionTTL.Seconds()))
	tid, err := uuid.Parse(claims.TenantID)
	if err != nil {
		return Principal{}, false
	}
	scopes := map[string]bool{}
	for _, s := range claims.Scopes {
		scopes[s] = true
	}
	pid, err := uuid.Parse(claims.PrincipalID)
	if err != nil {
		return Principal{}, false
	}
	return Principal{ID: pid, TenantID: tid, Username: claims.Username,
		Role: claims.Role, Scopes: scopes}, true
}

func signSessionClaims(key []byte, token string, claims sessionClaims) (string, error) {
	if len(key) < 32 {
		return "", errors.New("session signing key must be at least 32 bytes")
	}
	payload, err := json.Marshal(struct {
		Token  string        `json:"token"`
		Claims sessionClaims `json:"claims"`
	}{Token: token, Claims: claims})
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payload)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

func verifySessionClaims(key []byte, token string, claims sessionClaims, signature string) bool {
	provided, err := hex.DecodeString(signature)
	if err != nil || len(provided) != sha256.Size {
		return false
	}
	wantHex, err := signSessionClaims(key, token, claims)
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(wantHex)
	return err == nil && hmac.Equal(provided, want)
}

// currentEpoch 读纪元（键缺失 = 0）。
func (a *API) currentEpoch(ctx context.Context, principalID string) int64 {
	if v, err := a.Redis.Get(ctx, epochKey(principalID)); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// bumpEpochLua 纪元自增脚本（改密码 / 禁用调用）：旧会话全体失效。30 天未续即清。
const bumpEpochLua = `local n = redis.call('INCR', KEYS[1]) redis.call('EXPIRE', KEYS[1], 2592000) return n`

// Logout POST /api/v1/auth/logout（identity 内；幂等）。
func (a *API) Logout(c *gin.Context) {
	const prefix = "Bearer "
	h := c.Request.Header.Get("Authorization")
	if len(h) > len(prefix) {
		_, _ = a.Redis.Eval(c.Request.Context(), luaSessionDel,
			[]string{sessionKey(h[len(prefix):])})
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// Me GET /api/v1/auth/me — 当前主体信息（前端登录态校验）。
func (a *API) Me(c *gin.Context) {
	p, ok := principal(c, "", true)
	if !ok {
		return
	}
	scopes := sortedScopes(p.Scopes)
	c.JSON(http.StatusOK, gin.H{"id": p.ID, "tenant_id": p.TenantID,
		"username": p.Username, "role": p.Role, "scopes": scopes})
}

// sortedScopes map → 有序切片（响应稳定；n≤16 插入排序足够）。
func sortedScopes(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// auditNoTx 无事务审计（登录等非业务事务路径；append-only 单条 INSERT）。
func (a *API) auditNoTx(ctx context.Context, p Principal, action, resourceType string, resourceID uuid.UUID) error {
	// audit_logs 是 FORCE RLS 表，策略要求 app.tenant_id 与行匹配。
	// 裸 ExecContext 没有绑定 GUC → INSERT 被策略拒绝，且调用方吞掉错误，
	// 于是登录/TLS 审计长期静默丢失（M-04）。这里显式在事务内绑定租户。
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 该路径没有 HTTP 上下文（登录成功/CLI），request_id 生成独立值。
	if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.audit_logs").
		Columns("id", "tenant_id", "actor_id", "request_id", "action",
			"resource_type", "resource_id", "outcome", "safe_metadata").
		Values(uuid.NewString(), p.TenantID.String(), p.ID.String(), uuid.NewString(),
			action, resourceType, resourceID.String(), "accepted", "{}")); err != nil {
		return err
	}
	return tx.Commit()
}

// SetPassword 重置密码（CLI/管理路径）：写哈希 + bump epoch（旧会话全体失效）。
// 调用方保证 username 已存在；包级函数供 cmd/control passwd 子命令复用。
func SetPassword(ctx context.Context, db *sql.DB, cache Cache, username, plain string) error {
	if cache == nil {
		return errors.New("session revocation cache unavailable")
	}
	hash, err := hashPassword(plain)
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx,
		"UPDATE kvmcloud_core.principals SET password_hash = $1, password_updated_at = now() "+
			"WHERE username = $2 AND disabled_at IS NULL", hash, username)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("no such enabled principal")
	}
	var id string
	if err := db.QueryRowContext(ctx,
		"SELECT id::text FROM kvmcloud_core.principals WHERE username = $1", username).Scan(&id); err != nil {
		return err
	}
	if _, err := cache.Eval(ctx, bumpEpochLua, []string{epochKey(id)}); err != nil {
		return fmt.Errorf("password changed but session revocation failed: %w", err)
	}
	return nil
}

// BootstrapAdmin 惰性建号 / 补密码（幂等）。
//
// 三种情形：
//  1. 无该 username → 建 principals + owner membership；
//  2. 有 username 但 password_hash 为空（老库升级：006 把 subject='console'
//     改名 admin，但密码列仍为 NULL）→ 只补密码，不改 id/成员关系；
//  3. 已有密码 → 完全不动（不覆盖用户自设密码）。
//
// 调用方负责决定初始密码来源（新装用 ADMIN_PASSWORD；老版本升级回退到
// 静态访问令牌 KVMCLOUD_CONSOLE_TOKEN）。
func (a *API) BootstrapAdmin(ctx context.Context, username, password string) error {
	if username == "" || password == "" {
		return nil
	}
	username = strings.ToLower(strings.TrimSpace(username))
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true), set_config('app.principal_id', '', true)",
		coredb.PlatformTenantID); err != nil {
		return err
	}

	// 情形 2/3：已存在该 username（含 006 改名后的老 admin）。
	var existingID string
	var hasPassword bool
	err = tx.QueryRowContext(ctx,
		"SELECT id::text, (password_hash IS NOT NULL AND password_hash <> '') "+
			"FROM kvmcloud_core.principals WHERE username = $1 FOR UPDATE", username).
		Scan(&existingID, &hasPassword)
	switch {
	case err == nil && hasPassword:
		return nil // 已有密码：不覆盖
	case err == nil:
		// 只有用户名、没有密码（老库升级）：补密码；成员关系 006/seed 已就绪，
		// 缺失时也一并补上 owner（幂等）。
		if _, err = tx.ExecContext(ctx,
			"UPDATE kvmcloud_core.principals SET password_hash = $1, password_updated_at = now() WHERE id = $2",
			hash, existingID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx,
			"INSERT INTO kvmcloud_core.tenant_memberships (tenant_id, principal_id, role) "+
				"VALUES ($1, $2, 'owner') ON CONFLICT DO NOTHING",
			coredb.PlatformTenantID, existingID); err != nil {
			return err
		}
		return tx.Commit()
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}

	// 情形 1：全新安装，建号 + owner 成员关系。
	pid := uuid.New()
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO kvmcloud_core.principals (id, subject, username, password_hash, password_updated_at) "+
			"VALUES ($1, $2, $3, $4, now())",
		pid.String(), "user:"+username, username, hash); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO kvmcloud_core.tenant_memberships (tenant_id, principal_id, role) "+
			"VALUES ($1, $2, 'owner') ON CONFLICT DO NOTHING",
		coredb.PlatformTenantID, pid.String()); err != nil {
		return err
	}
	return tx.Commit()
}
