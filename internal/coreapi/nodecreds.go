package coreapi

// nodecreds.go — 节点命令通道凭据（v0.9.6，审计 C-02）。
//
// 此前 /agent/commands/*、/agent/usage 与 legacy /agent/tasks/* 仅凭可枚举的
// hostname 识别节点：匿名者可领取含明文 root 口令的 vm.reset_password 命令、
// 伪造任务回报、伪造用量。现在节点 enroll 时以 JOIN_TOKEN 换取每节点唯一的
// node secret（明文仅签发时返回一次，库里只存 SHA-256），之后所有 Agent→
// 控制面 HTTP 请求必须带 X-Node-ID + X-Node-Secret。
//
// 未 enroll 的节点也拒绝访问。部署升级时必须先让 Agent 完成凭据签发。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const nodeSecretBytes = 32

// trimAndLower 归一 hostname（Agent 上报值可能是 FQDN 大小写混合）。
func trimAndLower(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// nodeSecretHash 计算凭据摘要（存库形态：64 位小写 hex）。
func nodeSecretHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// EnrollNode POST /api/v1/agent/enroll — JOIN_TOKEN 换节点凭据（公开端点）。
//
// 请求：Authorization: Bearer <JOIN_TOKEN>，body {"hostname": "..."}
// 响应：{"node_id": "<core uuid>", "secret": "<64 hex>"}（secret 明文仅此一次）
func (a *API) EnrollNode(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if a.JoinTokenValidator == nil || !a.JoinTokenValidator.Configured() {
		fail(c, http.StatusServiceUnavailable, "join_token_not_configured")
		return
	}
	var req struct {
		Hostname string `json:"hostname"`
	}
	if !strictJSON(c, &req) {
		return
	}
	hostname := trimAndLower(req.Hostname)
	if hostname == "" || len(hostname) > 255 {
		fail(c, http.StatusUnprocessableEntity, "invalid_hostname")
		return
	}
	token, ok := bearerToken(c)
	if !ok || a.JoinTokenValidator.ValidateEnrollment(token, hostname) != nil {
		fail(c, http.StatusUnauthorized, "invalid_join_token")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	nodeID, err := a.AgentResolveNodeIDByHostname(ctx, hostname)
	if err != nil {
		databaseError(c, err)
		return
	}
	if nodeID == uuid.Nil {
		// 只给"未知节点"同一个 404，不暴露更多差异（未纳管的 hostname 无凭据可领）。
		fail(c, http.StatusNotFound, "unknown_node")
		return
	}
	raw := make([]byte, nodeSecretBytes)
	if _, err = rand.Read(raw); err != nil {
		fail(c, http.StatusServiceUnavailable, "entropy_unavailable")
		return
	}
	secret := hex.EncodeToString(raw)
	// query.Update（Dollar 占位符）：裸 sq.Update 生成 `?`，pgx 直接报错。
	sqlText, args, err := query.Update("kvmcloud_core.nodes").
		Set("node_secret_hash", nodeSecretHash(secret)).
		Where(sq.Eq{"id": nodeID.String(), "node_secret_hash": ""}).ToSql()
	if err != nil {
		fail(c, http.StatusInternalServerError, "internal_error")
		return
	}
	res, err := a.DB.ExecContext(ctx, sqlText, args...)
	if err != nil {
		databaseError(c, err)
		return
	}
	if n, _ := res.RowsAffected(); n != 1 {
		fail(c, http.StatusConflict, "node_already_enrolled")
		return
	}
	c.JSON(http.StatusOK, gin.H{"node_id": nodeID.String(), "secret": secret})
}

// constantTimeBearer 校验 Authorization: Bearer <token>（常数时间）。
func constantTimeBearer(c *gin.Context, want string) bool {
	token, ok := bearerToken(c)
	return ok && subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

func bearerToken(c *gin.Context) (string, bool) {
	const prefix = "Bearer "
	h := c.Request.Header.Get("Authorization")
	if len(h) <= len(prefix) || h[:len(prefix)] != prefix {
		return "", false
	}
	return h[len(prefix):], true
}

// errNoCredentialYet 节点尚未 enroll。
var errNoCredentialYet = errors.New("node credential not enrolled")

// loadNodeCredential 读取节点的凭据哈希。未纳管 → sql.ErrNoRows 透传。
func (a *API) loadNodeCredential(ctx context.Context, nodeID uuid.UUID) (string, error) {
	var hash string
	err := a.DB.QueryRowContext(ctx,
		"SELECT node_secret_hash FROM kvmcloud_core.nodes WHERE id = $1",
		nodeID.String()).Scan(&hash)
	if err != nil {
		return "", err
	}
	if hash == "" {
		return "", errNoCredentialYet
	}
	return hash, nil
}

// verifyNodeSecret 常数时间比对 secret 与存储哈希。
func verifyNodeSecret(hash, secret string) bool {
	if secret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(nodeSecretHash(secret)), []byte(hash)) == 1
}

// ValidateNodeCredential 校验"解析出的 core 节点"的凭据。
//   - 节点未 enroll → 返回错误
//   - 已 enroll 且匹配 → nil
//   - 其余 → 非 nil 错误（含原因码）
func (a *API) ValidateNodeCredential(ctx context.Context, nodeID uuid.UUID,
	idHeader, secret string) error {
	hash, err := a.loadNodeCredential(ctx, nodeID)
	if errors.Is(err, errNoCredentialYet) {
		return errors.New("node credential not enrolled")
	}
	if err != nil {
		return err
	}
	if idHeader != "" && idHeader != nodeID.String() {
		return errors.New("node id mismatch")
	}
	if !verifyNodeSecret(hash, secret) {
		return errors.New("node credential mismatch")
	}
	return nil
}

// ValidateNodeCredentialByHostname legacy 面（public.nodes node_id）复用：
// legacy ID 与 core ID 不同表，按 hostname 桥接解析后再校验凭据。
func (a *API) ValidateNodeCredentialByHostname(ctx context.Context, hostname,
	idHeader, secret string) error {
	nodeID, err := a.AgentResolveNodeIDByHostname(ctx, trimAndLower(hostname))
	if err != nil {
		return err
	}
	if nodeID == uuid.Nil {
		return errors.New("node not enrolled in core")
	}
	return a.ValidateNodeCredential(ctx, nodeID, idHeader, secret)
}

// resolveNodeIDLight hostname → core node_id 的无事务轻量查询。
// nodeAuth 每请求都会走：不能像 AgentResolveNodeIDByHostname 那样
// 为一次 SELECT 开短事务（多一次 begin/commit 往返）。
func (a *API) resolveNodeIDLight(ctx context.Context, hostname string) (uuid.UUID, error) {
	if os.Getenv("KC_TRACE_STACK") != "" {
		debug.PrintStack()
	}
	var id string
	err := a.DB.QueryRowContext(ctx,
		"SELECT id FROM kvmcloud_core.nodes WHERE hostname = $1 ORDER BY created_at LIMIT 1",
		hostname).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil // 未纳管节点：调用方按 unknown_node 处理
	}
	if err != nil {
		return uuid.Nil, err
	}
	return uuid.Parse(id)
}

// nodeAuth Agent 命令通道中间件：按请求的 hostname 解析节点并校验凭据头。
// hostname 是领取语义的一部分（命令按节点投递），凭据头证明"该节点本体"。
func (a *API) nodeAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		hostname := trimAndLower(c.Query("hostname"))
		if hostname == "" {
			c.AbortWithStatusJSON(http.StatusBadRequest,
				gin.H{"error": gin.H{"code": "hostname_required"}})
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
		defer cancel()
		nodeID, err := a.resolveNodeIDLight(ctx, hostname)
		if err != nil {
			databaseError(c, err)
			// databaseError 只写响应不 Abort —— 中间件必须显式中止，
			// 否则链上 handler 照常执行（鉴权形同虚设）。
			c.Abort()
			return
		}
		if nodeID == uuid.Nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized,
				gin.H{"error": gin.H{"code": "node_credential_required"}})
			return
		}
		if err := a.ValidateNodeCredential(ctx, nodeID,
			c.GetHeader("X-Node-ID"), c.GetHeader("X-Node-Secret")); err != nil {
			a.logNodeAuthFailure(hostname, err)
			c.AbortWithStatusJSON(http.StatusUnauthorized,
				gin.H{"error": gin.H{"code": "node_credential_required"}})
			return
		}
		c.Next()
	}
}

// logNodeAuthFailure 限频打日志：同类失败每分钟最多一条，避免日志被刷爆。
var nodeAuthWarn sync.Map // hostname → time.Time

func (a *API) logNodeAuthFailure(hostname string, err error) {
	now := time.Now()
	if v, ok := nodeAuthWarn.Load(hostname); ok {
		if last, ok := v.(time.Time); ok && now.Sub(last) < time.Minute {
			return
		}
	}
	nodeAuthWarn.Store(hostname, now)
	slog.Warn("agent node credential rejected", "hostname", hostname, "err", err)
}

// Authorize 供 legacy 管理面复用的鉴权入口：成功时注入 Principal。
// 返回 false 时调用方应中止请求（401）。
func (a *API) Authorize(c *gin.Context) bool {
	p, err := a.Authenticate(c.Request.Context(), c.Request)
	if err != nil || p.ID == uuid.Nil {
		return false
	}
	if a.PrincipalStatusFn != nil {
		disabled, known := a.PrincipalStatusFn(c.Request.Context(), p.ID)
		if !known || disabled {
			return false
		}
	}
	c.Set(principalKey, p)
	return true
}
