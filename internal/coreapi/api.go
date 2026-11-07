package coreapi

// 控制面 HTTP 框架：鉴权、租户事务、幂等、审计、错误脱敏。
// 安全基线（docs/api/core-design.md）：
//   - 身份只来自 Authenticate 钩子（OIDC/API Key 网关层），绝不信任请求体；
//   - 所有 SQL 经 squirrel 参数绑定；错误响应只含机器可读 code，不泄漏驱动文本；
//   - 事务内第一条语句绑定 app.tenant_id（RLS）+ lock/statement timeout。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kvm-cloud/platform/internal/tlsmgr"
)

// Cache 抽象控制面用到的 Redis 命令；实现必须把 redis.Nil 映射为 ErrCacheMiss。
type Cache interface {
	Get(ctx context.Context, key string) (string, error)
	SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error)
	Eval(ctx context.Context, script string, keys []string, args ...any) (any, error)
}

// ErrCacheMiss 键不存在；errors.Is 判定。
var ErrCacheMiss = errors.New("cache miss")

// Principal 来自网关验签（OIDC / API Key SHA-256 / 用户名密码会话），
// 禁止从请求体注入。
type Principal struct {
	ID       uuid.UUID
	TenantID uuid.UUID
	Scopes   map[string]bool
	Username string // 登录用户名；静态令牌 fallback 主体为 "console"
	Role     string // tenant_memberships.role（owner/operator/viewer/billing）；静态主体 = "console"
}

// API 租户面 HTTP 服务。DB 为 RLS 受限连接（kvmcloud_core_api），
// AdminDB 为接入签发专用连接（kvmcloud_core_enrollment）。
type API struct {
	DB              *sql.DB
	AdminDB         *sql.DB
	CommandDB       *sql.DB // Agent 命令 worker 连接（004_worker_grants；nil = 回退 DB）
	Redis           Cache
	Authenticate    func(ctx context.Context, r *http.Request) (Principal, error)
	InstallerURL    string
	InstallerSHA256 string
	Now             func() time.Time
	tls             *tlsmgr.Manager // 内置 HTTPS 证书管理器（nil = 未启用内置 HTTPS）
	router          *gin.Engine
}

// SetTLSManager 注入内置 HTTPS 证书管理器（控制面启动时接线；nil 安全）。
func (a *API) SetTLSManager(m *tlsmgr.Manager) { a.tls = m }

var query = sq.StatementBuilder.PlaceholderFormat(sq.Dollar)

// New 构建租户面 API。installerURL/InstallerSHA256 可选：缺省时其余端点正常，
// 仅节点接入（GenerateInstallToken）在运行时返回 installer_not_configured；
// 非空时校验必须 https 且无 shell 元字符（会被内嵌进单引号 shell 命令并打印终端）。
func New(db, adminDB *sql.DB, cache Cache,
	authenticate func(context.Context, *http.Request) (Principal, error),
	installerURL, installerSHA256 string) (*API, error) {
	a := &API{DB: db, AdminDB: adminDB, Redis: cache, Authenticate: authenticate,
		Now: func() time.Time { return time.Now().UTC() }}
	if installerURL != "" || installerSHA256 != "" {
		parsed, err := url.Parse(installerURL)
		if err != nil {
			return nil, fmt.Errorf("installer url: %w", err)
		}
		if parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil ||
			parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" ||
			parsed.Path == "" || strings.ContainsAny(parsed.Host, "'\"`$&;<>\\") ||
			strings.ContainsAny(parsed.Path, "'\"`$&;<>\\") {
			return nil, errors.New("installer url must be https, without userinfo/query/fragment/shell metacharacters")
		}
		if !fingerprint.MatchString(installerSHA256) {
			return nil, errors.New("installer sha256 must be 64 hex characters")
		}
		a.InstallerURL, a.InstallerSHA256 = installerURL, installerSHA256
	}
	if db == nil || adminDB == nil || cache == nil || authenticate == nil {
		return nil, errors.New("missing api dependencies")
	}
	a.router = a.buildRouter()
	return a, nil
}

func (a *API) Router() *gin.Engine { return a.router }

// buildRouter 独立引擎（测试/单进程部署用）。
// 鉴权不挂引擎级：Register 内按路由族分组（租户面 identity / Agent 命令通道
// 内网信任域），保证两条鉴权域互不渗透。
func (a *API) buildRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	a.Register(r.Group("/api/v1"))
	return r
}

// Register 将全部租户面路由挂载到给定路由组（控制面共享引擎时使用）。
// 鉴权中间件只作用于本组内注册的路由，不影响同组 legacy 路由；
// Agent 命令通道（/agent/commands/*）独立子组：内网信任域 + node 归属校验，
// 与 legacy /agent/tasks/* 同一信任层级（节点级凭据随 auth 演进补齐）。
func (a *API) Register(parent *gin.RouterGroup) {
	agent := parent.Group("")
	{
		agent.GET("/agent/commands/pending", a.agentCommandsPending)
		agent.POST("/agent/commands/report", a.agentCommandsReport)
	}
	// 登录端点：公开（免 identity，内部自带限速与凭据校验）。
	auth := parent.Group("")
	{
		auth.POST("/auth/login", a.Login)
	}
	// Agent 内部通道（内网信任域）：命令领取/回报 + 用量上报（v0.9.1）。
	// 用量上报与命令通道同一信任层级（hostname 归属校验）。
	agentAuth := parent.Group("")
	{
		agentAuth.POST("/agent/usage", a.AgentUsageReport)
	}
	v1 := parent.Group("", a.identity())
	v1.POST("/auth/logout", a.Logout)
	v1.GET("/auth/me", a.Me)
	v1.GET("/tasks", a.ListTasks)
	v1.GET("/tasks/:id", a.GetTask)
	v1.POST("/vms", a.CreateVM)
	v1.GET("/vms", a.ListVMs)
	v1.GET("/vms/:id", a.GetVM)
	v1.GET("/vms/:id/addresses", a.ListVMAddresses)
	v1.POST("/vms/adopt", a.AdoptVMs)
	v1.PUT("/vms/:id/bandwidth", a.SetVMBandwidth)
	v1.GET("/vms/:id/bandwidth", a.GetVMBandwidth)
	v1.GET("/vms/:id/bandwidth-metrics", a.GetVMBandwidthMetrics)
	v1.POST("/vms/:id/actions/:action", a.PowerVM)
	v1.POST("/vms/:id/reset-password", a.ResetVMPassword)
	v1.POST("/vms/:id/reinstall", a.ReinstallVM)
	v1.POST("/vms/:id/restore", a.RestoreVM)
	v1.POST("/vms/:id/port-forwardings", a.CreatePortForwarding)
	v1.GET("/vms/:id/port-forwardings", a.ListVMPortForwardings)
	v1.POST("/vms/:id/resize", a.ResizeVM)
	v1.POST("/vms/:id/migrate", a.MigrateVM)
	v1.DELETE("/vms/:id", a.DeleteVM)
	v1.PUT("/vms/:id/security-groups", a.SetVMSecurityGroups)
	v1.GET("/vms/:id/security-groups", a.ListVMSecurityGroups)
	v1.POST("/volumes/:id/snapshots", a.CreateSnapshot)
	v1.GET("/volumes", a.ListVolumes)
	v1.GET("/volumes/:id/snapshots", a.ListVolumeSnapshots)
	v1.DELETE("/snapshots/:id", a.DeleteSnapshot)
	v1.GET("/public-ips", a.ListPublicIPs)
	v1.DELETE("/vms/:id/port-forwardings/:fid", a.DeletePortForwarding)
	v1.GET("/security-groups", a.ListSecurityGroups)
	v1.POST("/security-groups", a.CreateSecurityGroup)
	v1.POST("/tenants/:id/traffic-packages", a.PurchaseTrafficPackage)
	v1.GET("/nodes/:id/metrics", a.GetNodeMetrics)
	v1.GET("/node-overviews", a.GetNodeOverviews)
	v1.GET("/control-plane/status", a.GetControlPlaneStatus)
	v1.GET("/tenants/:id/quotas", a.GetTenantQuotas)
	v1.GET("/tenants/:id/traffic-packages", a.GetTrafficPackages)
	v1.GET("/traffic-products", a.ListTrafficProducts)
	v1.GET("/dashboard/summary", a.GetDashboardSummary)
	v1.GET("/audit-logs", a.ListAuditLogs)
	v1.POST("/nodes/install-token", a.GenerateInstallToken)
	// 镜像源管理（模块 13）。
	v1.GET("/image-sources", a.ListImageSources)
	v1.POST("/image-sources", a.CreateImageSource)
	v1.PUT("/image-sources/:id", a.UpdateImageSource)
	v1.DELETE("/image-sources/:id", a.DeleteImageSource)
	v1.POST("/image-sources/:id/sync", a.SyncImageSources)
	v1.GET("/remote-images", a.ListRemoteImages)
	v1.POST("/local-images/pull", a.PullLocalImage)
	v1.GET("/local-images", a.ListLocalImages)
	// 系统设置（模块 14）：控制台 TLS/域名。
	v1.GET("/settings/tls", a.GetTLSSettings)
	v1.PUT("/settings/tls", a.PutTLSSettings)
	// API 对接密钥（模块 72，v0.7.0）：签发/列表/撤销（明文仅签发时返回）。
	v1.GET("/api-keys", a.ListAPIKeys)
	v1.POST("/api-keys", a.CreateAPIKey)
	v1.DELETE("/api-keys/:id", a.RevokeAPIKey)
	// 节点网络模式（模块 73，v0.8.0）：每节点 NAT/桥接 + 公网 IP 登记。
	v1.GET("/nodes/:id/network", a.GetNodeNetwork)
	v1.PUT("/nodes/:id/network", a.PutNodeNetwork)
	v1.POST("/public-ips", a.CreatePublicIP)
	v1.DELETE("/public-ips/:id", a.DeletePublicIP)
	// 财务/业务系统对接（模块 74，v0.9.0）：
	// 账单流水/订单/钱包/用量明细（keyset 游标），钱包充值，平台基础数据。
	v1.GET("/billing/ledger", a.ListBillingLedger)
	v1.GET("/billing/orders", a.ListBillingOrders)
	v1.GET("/billing/wallets", a.ListBillingWallets)
	v1.GET("/billing/usage-reports", a.ListUsageReports)
	v1.GET("/billing/traffic-debits", a.ListTrafficDebits)
	v1.GET("/billing/usage-summary", a.GetUsageSummary)
	v1.POST("/billing/wallets/:currency/topups", a.TopupWallet)
	v1.GET("/tenants", a.ListTenants)
	v1.GET("/networks", a.ListNetworks)
}

const (
	principalKey = "coreapi.principal"
	requestIDKey = "coreapi.request_id"
)

// identity 每请求鉴权一次，注入 Principal 与 request_id。
func (a *API) identity() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := uuid.NewString()
		c.Set(requestIDKey, requestID)
		c.Header("X-Request-ID", requestID)
		p, err := a.Authenticate(c.Request.Context(), c.Request)
		if err != nil || p.ID == uuid.Nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized,
				gin.H{"error": gin.H{"code": "unauthorized", "request_id": requestID}})
			return
		}
		c.Set(principalKey, p)
		c.Next()
	}
}

// principal 返回当前主体并强制 scope / 租户归属。fail-closed。
func principal(c *gin.Context, scope string, requireTenant bool) (Principal, bool) {
	value, exists := c.Get(principalKey)
	p, valid := value.(Principal)
	if !exists || !valid || p.ID == uuid.Nil {
		fail(c, http.StatusUnauthorized, "unauthorized")
		return Principal{}, false
	}
	if scope != "" && !p.Scopes[scope] {
		fail(c, http.StatusForbidden, "forbidden")
		return Principal{}, false
	}
	if requireTenant && p.TenantID == uuid.Nil {
		fail(c, http.StatusForbidden, "forbidden")
		return Principal{}, false
	}
	return p, true
}

var jsonRequired = regexp.MustCompile(`^application/(hal\+)?json$`)

// strictJSON 拒绝未知字段与尾随 JSON；凭据形态字段（password/ssh_credentials/
// command 等）因 DisallowUnknownFields 直接 400。
func strictJSON(c *gin.Context, dst any) bool {
	if c.Request.Body == nil || !jsonRequired.MatchString(c.GetHeader("Content-Type")) {
		fail(c, http.StatusUnsupportedMediaType, "json_required")
		return false
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<10)
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		fail(c, http.StatusBadRequest, "invalid_json")
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		fail(c, http.StatusBadRequest, "invalid_json")
		return false
	}
	return true
}

func fail(c *gin.Context, status int, code string) {
	failWithDetails(c, status, code, nil)
}

// failWithDetails 统一错误出口；details 仅允许用于 422 声明式入参校验类错误
//（字段级定位，不含任何敏感面），5xx/数据库错误必须保持脱敏。
func failWithDetails(c *gin.Context, status int, code string, details any) {
	errBody := gin.H{"code": code, "request_id": c.GetString(requestIDKey)}
	if details != nil {
		errBody["details"] = details
	}
	c.JSON(status, gin.H{"error": errBody})
}

// databaseError 永不回传 SQL/驱动/宿主信息；唯一冲突单独成码。
func databaseError(c *gin.Context, err error) {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		fail(c, http.StatusConflict, "resource_conflict")
		return
	}
	fail(c, http.StatusServiceUnavailable, "transaction_retry")
}

// beginTenant 开启事务并绑定租户/超时；调用方 defer Rollback，成功路径显式 Commit。
func beginTenant(ctx context.Context, db *sql.DB, tenantID uuid.UUID) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, err
	}
	sqlText, args, err := query.Select().
		Column(sq.Expr("set_config('app.tenant_id', ?, true)", tenantID.String())).
		Column(sq.Expr("set_config('lock_timeout', '2s', true)")).
		Column(sq.Expr("set_config('statement_timeout', '5s', true)")).ToSql()
	if err == nil {
		_, err = tx.ExecContext(ctx, sqlText, args...)
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func row(ctx context.Context, tx *sql.Tx, b sq.Sqlizer, dst ...any) error {
	sqlText, args, err := b.ToSql()
	if err != nil {
		return err
	}
	return tx.QueryRowContext(ctx, sqlText, args...).Scan(dst...)
}

func exec(ctx context.Context, tx *sql.Tx, b sq.Sqlizer) (sql.Result, error) {
	sqlText, args, err := b.ToSql()
	if err != nil {
		return nil, err
	}
	return tx.ExecContext(ctx, sqlText, args...)
}

func changed(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// audit 追加审计（append-only，触发器拒绝 UPDATE/DELETE）。
// tenant 为 nil 表示平台级动作（接入签发）。
func audit(ctx context.Context, tx *sql.Tx, c *gin.Context, p Principal,
	tenant any, action, resourceType string, resourceID uuid.UUID) error {
	_, err := exec(ctx, tx, query.Insert("kvmcloud_core.audit_logs").
		Columns("id", "tenant_id", "actor_id", "request_id", "action",
			"resource_type", "resource_id", "outcome", "safe_metadata").
		Values(uuid.NewString(), tenant, p.ID.String(), c.GetString(requestIDKey),
			action, resourceType, resourceID.String(), "accepted", "{}"))
	return err
}

// digestJSON 返回规范化 JSON 与其 SHA-256（32 字节，与
// idempotency_keys.request_sha256 CHECK octet_length = 32 对齐）。
func digestJSON(v any) ([]byte, []byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256(body)
	return body, sum[:], nil
}

// idempotencyWhere 幂等作用域：租户 + 主体 + 操作 + 键。
func idempotencyWhere(p Principal, operation, key string) sq.Eq {
	return sq.Eq{"tenant_id": p.TenantID.String(), "principal_id": p.ID.String(),
		"operation": operation, "key": key}
}

// cacheIdempotentResponse 在提交前缓存成功响应（幂等重放源）。
// location 指向异步任务轮询地址（或 201 资源地址）。调用方随后 Commit 并输出 body。
func (a *API) cacheIdempotentResponse(ctx context.Context, tx *sql.Tx, p Principal,
	operation, key, location string, status int, v any) ([]byte, error) {
	body, _, err := digestJSON(v)
	if err != nil {
		return nil, err
	}
	_, err = exec(ctx, tx, query.Update("kvmcloud_core.idempotency_keys").
		Set("response_status", status).Set("response_body", string(body)).
		Set("location", location).Where(idempotencyWhere(p, operation, key)))
	return body, err
}
