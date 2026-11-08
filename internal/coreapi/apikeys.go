package coreapi

// 72 API 对接密钥（v0.7.0）。
//
// 用途：给外部系统（计费、监控、CMDB 等）做 API 对接鉴权。与会话令牌的区别：
//   - 密钥是 256 bit（32 字节）随机值，base64url 编码，前缀 kc_ 便于识别；
//   - 只返回一次明文，库里仅存 SHA-256 摘要（001 的 key_sha256 bytea(32) UNIQUE）；
//   - 固定 expires_at（默认 365 天），可随时撤销；
//   - 每次使用 best-effort 回写 last_used_at（不阻塞请求）。
//
// 鉴权：Bearer 值以 kc_ 开头时按对接密钥解析（SHA-256 → 查 api_keys →
// 有效未过期未撤销 → 还原 Principal）。007 的 api_key_auth_lookup 策略
// 让该查询在未绑定租户时也能命中。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"net/http"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const (
	apiKeyPrefix  = "kc_"
	apiKeyBytes   = 32 // 256 bit
	apiKeyDefTTL  = 365 * 24 * time.Hour
	apiKeyMaxTTL  = 730 * 24 * time.Hour
	apiKeyNameMax = 64
	apiKeyListMax = 200
)

// apiKeyScopesAllowed 可签发给对接密钥的 scope 白名单（最小权限：管理类
// settings:/nodes:enroll/bandwidth:priority 不对接密钥开放）。
// platform:read（v0.9.0）给财务/业务系统做跨租户只读对账，是最敏感的一项，
// 签发时应在密钥名称里注明用途。
var apiKeyScopesAllowed = map[string]bool{
	"vms:read": true, "vms:write": true,
	"images:read": true, "images:write": true,
	"volumes:read": true, "volumes:write": true,
	"nodes:read": true, "tenants:read": true,
	"dashboard:read": true, "billing:read": true, "billing:write": true,
	"audit:read":    true,
	"platform:read": true,
}

// apiKeyScopesDefault 未显式指定时的只读集合。
var apiKeyScopesDefault = []string{
	"vms:read", "volumes:read", "images:read", "nodes:read",
	"tenants:read", "dashboard:read", "billing:read", "audit:read",
}

// generateAPIKey 生成 256 bit 随机密钥（明文 + SHA-256 摘要）。
func generateAPIKey() (string, []byte, error) {
	raw := make([]byte, apiKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	plain := apiKeyPrefix + base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(plain))
	return plain, sum[:], nil
}

// apiKeyDigest 密钥摘要（鉴权与查重共用）。
func apiKeyDigest(plain string) []byte {
	sum := sha256.Sum256([]byte(plain))
	return sum[:]
}

// IsAPIKey Bearer 值是否形如对接密钥（kc_ + 43 字符 base64url）。
// 会话 token 为 64 字符 hex，静态令牌为 48 字符，均不匹配此形状。
func IsAPIKey(token string) bool {
	return strings.HasPrefix(token, apiKeyPrefix) && len(token) == len(apiKeyPrefix)+43
}

// ResolveAPIKey 按密钥解析 Principal（authenticate 钩子调用）。
// 命中且有效返回主体；无效/过期/撤销/主体禁用或成员关系已撤销一律 false。
func ResolveAPIKey(ctx context.Context, db *sql.DB, plain string) (Principal, bool) {
	if !IsAPIKey(plain) {
		return Principal{}, false
	}
	var (
		tenantID, principalID string
		username              sql.NullString
		scopes                pq.StringArray
		disabled              sql.NullTime
	)
	// api_keys 的 auth policy 允许未绑定租户查询有效密钥；membership 则必须
	// 在单独事务绑定 app.principal_id 后验证，避免撤销成员关系后旧密钥继续可用。
	err := db.QueryRowContext(ctx,
		"SELECT k.tenant_id::text, k.principal_id::text, k.scopes, "+
			"COALESCE(p.username, ''), p.disabled_at "+
			"FROM kvmcloud_core.api_keys k "+
			"LEFT JOIN kvmcloud_core.principals p ON p.id = k.principal_id "+
			"WHERE k.key_sha256 = $1 AND k.revoked_at IS NULL AND k.expires_at > now()",
		apiKeyDigest(plain)).
		Scan(&tenantID, &principalID, &scopes, &username, &disabled)
	if err != nil {
		return Principal{}, false
	}
	if disabled.Valid {
		return Principal{}, false
	}
	tid, err := uuid.Parse(tenantID)
	if err != nil || tid == uuid.Nil {
		return Principal{}, false
	}
	pid, err := uuid.Parse(principalID)
	if err != nil || pid == uuid.Nil {
		return Principal{}, false
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Principal{}, false
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.principal_id', $1, true)", pid.String()); err != nil {
		return Principal{}, false
	}
	var membership int
	err = tx.QueryRowContext(ctx,
		"SELECT 1 FROM kvmcloud_core.tenant_memberships WHERE tenant_id = $1 AND principal_id = $2 LIMIT 1",
		tid.String(), pid.String()).Scan(&membership)
	if err != nil {
		return Principal{}, false
	}
	if err = tx.Commit(); err != nil {
		return Principal{}, false
	}
	// last_used_at best-effort（失败忽略：鉴权不因遥测写失败而阻断）。
	_, _ = db.ExecContext(context.WithoutCancel(ctx),
		"UPDATE kvmcloud_core.api_keys SET last_used_at = now() WHERE key_sha256 = $1",
		apiKeyDigest(plain))

	scopeSet := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		scopeSet[s] = true
	}
	return Principal{
		ID: pid, TenantID: tid, Scopes: scopeSet,
		Username: username.String,
	}, true
}

// ---------------- 管理端点（控制台用，需 settings:write） ----------------

type createAPIKeyRequest struct {
	Name     string   `json:"name"`
	Scopes   []string `json:"scopes"`
	TTLHours int      `json:"ttl_hours"` // 0 = 默认 365 天
}

// CreateAPIKey POST /api/v1/api-keys — 签发对接密钥（明文仅本次返回）。
func (a *API) CreateAPIKey(c *gin.Context) {
	p, ok := principal(c, "settings:write", true)
	if !ok {
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var req createAPIKeyRequest
	if !strictJSON(c, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > apiKeyNameMax {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_api_key",
			gin.H{"field": "name", "reason": "must_be_1_to_64_chars"})
		return
	}
	scopes := req.Scopes
	if len(scopes) == 0 {
		// 默认集合也要收敛到调用者权限内：调用者缺某 scope 时不能借"默认值"
		// 拿到它（M-03 的另一半）。
		scopes = make([]string, 0, len(apiKeyScopesDefault))
		for _, s := range apiKeyScopesDefault {
			if p.Scopes[s] {
				scopes = append(scopes, s)
			}
		}
		if len(scopes) == 0 {
			failWithDetails(c, http.StatusForbidden, "invalid_api_key",
				gin.H{"field": "scopes", "reason": "caller_has_no_assignable_scope"})
			return
		}
	}
	for _, s := range scopes {
		if !apiKeyScopesAllowed[s] {
			failWithDetails(c, http.StatusUnprocessableEntity, "invalid_api_key",
				gin.H{"field": "scopes", "reason": "scope_not_allowed", "scope": s})
			return
		}
		// 权限放大防护（M-03）：只能签发"自己已拥有"的 scope。
		// 之前只对照全局白名单，于是任何持 settings:write 的调用方（含
		// 不含 platform:read 的静态 console token）都能铸造更高权限的密钥。
		if !p.Scopes[s] {
			failWithDetails(c, http.StatusForbidden, "invalid_api_key",
				gin.H{"field": "scopes", "reason": "scope_exceeds_caller", "scope": s})
			return
		}
	}
	ttl := apiKeyDefTTL
	if req.TTLHours > 0 {
		ttl = time.Duration(req.TTLHours) * time.Hour
		if ttl > apiKeyMaxTTL {
			failWithDetails(c, http.StatusUnprocessableEntity, "invalid_api_key",
				gin.H{"field": "ttl_hours", "reason": "max_17520"})
			return
		}
	}

	plain, digest, err := generateAPIKey()
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "entropy_unavailable")
		return
	}
	_, hash, err := digestJSON(req)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_request")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	replayed, err := a.claimIdempotency(ctx, tx, c, p, "POST /api/v1/api-keys", key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return // 重放：不再返回明文（幂等缓存里只有元数据）
	}

	keyID := uuid.New()
	expires := a.Now().UTC().Add(ttl)
	if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.api_keys").
		Columns("id", "tenant_id", "principal_id", "key_sha256", "scopes", "expires_at", "name").
		Values(keyID.String(), p.TenantID.String(), p.ID.String(), digest,
			pq.StringArray(scopes), expires, req.Name)); err != nil {
		databaseError(c, err)
		return
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "api_keys.create", "api_key", keyID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, "POST /api/v1/api-keys", key, "",
		http.StatusCreated, gin.H{"id": keyID, "name": req.Name, "scopes": scopes,
			"expires_at": expires})
	if err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	// 明文密钥只在本次响应出现（不进幂等缓存、不写日志/审计）。
	c.JSON(http.StatusCreated, gin.H{"id": keyID, "name": req.Name, "key": plain,
		"scopes": scopes, "expires_at": expires,
		"notice": "密钥仅显示这一次，请立即保存到安全位置"})
	_ = response
}

// ListAPIKeys GET /api/v1/api-keys — 密钥列表（永不含明文）。
func (a *API) ListAPIKeys(c *gin.Context) {
	p, ok := principal(c, "settings:read", true)
	if !ok {
		return
	}
	b := query.Select("id", "name", "scopes", "expires_at", "revoked_at",
		"created_at", "last_used_at").
		From("kvmcloud_core.api_keys").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		OrderBy("created_at DESC").Limit(apiKeyListMax)
	rowsJSONList(c, a, p, b, []string{"id", "name", "scopes", "expires_at",
		"revoked_at", "created_at", "last_used_at"})
}

// RevokeAPIKey DELETE /api/v1/api-keys/{id} — 撤销（保留审计记录，不物理删除）。
func (a *API) RevokeAPIKey(c *gin.Context) {
	p, ok := principal(c, "settings:write", true)
	if !ok {
		return
	}
	keyID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	res, err := exec(ctx, tx, query.Update("kvmcloud_core.api_keys").
		Set("revoked_at", a.Now().UTC()).
		Where(sq.Eq{"id": keyID.String(), "tenant_id": p.TenantID.String(),
			"revoked_at": nil}))
	if err != nil {
		databaseError(c, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		fail(c, http.StatusNotFound, "api_key_not_found")
		return
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "api_keys.revoke", "api_key", keyID); err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": keyID, "revoked": true})
}
