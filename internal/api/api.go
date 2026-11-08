// Package api 控制面 REST API（Gin）。
// 路由：节点、VM 放置（四维超开校验）、带宽策略、共享池、借用仲裁、告警、事件。
package api

import (
	"context"
	"crypto/tls"
	"errors"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/kvm-cloud/platform/internal/coreapi"
	"github.com/kvm-cloud/platform/internal/model"
	"github.com/kvm-cloud/platform/internal/monitor"
	"github.com/kvm-cloud/platform/internal/store"
	"github.com/kvm-cloud/platform/internal/tlsmgr"
	webui "github.com/kvm-cloud/platform/web"
)

// uiPrefixOK 随机入口前缀规范：单段路径（/seg 或 /seg/... 不允许嵌套），
// 字母数字与 -_；长度 8-64；防路径遍历与路由注入。
var uiPrefixOK = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9_-]{7,63}$`)

// Server HTTP API 服务。
type Server struct {
	st      *store.Store
	mon     *monitor.Monitor
	log     *slog.Logger
	version string
	core    *coreapi.API // 新架构租户面（12 模块）；nil = 未挂载（降级为 legacy-only）
	coreErr string       // coreapi 未挂载的原因（/healthz 暴露，便于运维定位）
	tls     *tlsmgr.Manager // 内置 HTTPS（nil = 不启用）
	uiPrefix string // 控制台随机入口前缀（如 /kc-1a2b3c4d）；"" = 关闭隐藏（入口 / 直接服务）
}

// New 构造。
func New(st *store.Store, mon *monitor.Monitor, log *slog.Logger, version string) *Server {
	return &Server{st: st, mon: mon, log: log, version: version}
}

// SetCoreAPI 注入新架构租户面 API（可选；缺省时 /api/v1 仅剩 legacy 路由）。
func (s *Server) SetCoreAPI(core *coreapi.API) { s.core = core }

// SetCoreAPIError 记录 coreapi 未挂载的原因（控制台降级时暴露给运维）。
func (s *Server) SetCoreAPIError(reason string) { s.coreErr = reason }

// SetUIPrefix 设置控制台随机入口前缀（隐身模式）：格式 /<segment>（无尾斜杠）。
// 生效后 / 与任意 SPA 路由返回通用 404（扫描器不可发现面板），只有
// <prefix>/ 与 <prefix>/<spa-path> 返回控制台；带 hash 的静态资源
// （assets/*）不受前缀限制照常服务（前端绝对路径引用零改动）。
// 非法格式（含路径元字符）忽略并告警——fail-open 到无隐藏。
func (s *Server) SetUIPrefix(prefix string) {
	if prefix == "" {
		return
	}
	if !uiPrefixOK.MatchString(prefix) {
		s.log.Warn("invalid CONTROL_UI_PREFIX ignored", "prefix_len", len(prefix))
		return
	}
	s.uiPrefix = prefix
	s.log.Info("console hidden entry enabled", "path_prefix", prefix)
}

// Router 组装路由。
func (s *Server) Router() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery(), requestLogger(s.log))

	r.GET("/healthz", func(c *gin.Context) {
		if err := s.st.Ping(c.Request.Context()); err != nil {
			// 只给状态码，不透出 err 细节（L-01：DB 错误可能含主机/表名）；
			// 具体原因在服务端日志，鉴权后的 /api/v1/control-plane/status 也有。
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "db_unreachable"})
			return
		}
		// core_api 状态对运维很关键：降级时控制台登录与大部分端点都不可用。
		// v0.9.6（L-01）：core_api_error 的内部细节不再进公开响应——它可能
		// 含 DB 主机/schema 名等指纹；details 移到鉴权后的 control-plane/status。
		coreState := "mounted"
		body := gin.H{"status": "ok", "version": s.version, "time": time.Now().UTC(),
			"core_api": coreState}
		if s.core == nil {
			body["core_api"] = "disabled"
		}
		c.JSON(http.StatusOK, body)
	})

	api := r.Group("/api/v1")
	{
		// Legacy handlers operate on global tables without tenant scoping. Restrict
		// them to the dedicated platform-only scope, not merely any logged-in user.
		guarded := api.Group("", s.requireCoreAuth(), s.requireLegacyAdmin())
		{
			// 节点
			guarded.GET("/nodes", s.listNodes)
			guarded.GET("/nodes/:id", s.getNode)
			guarded.POST("/nodes", s.createNode)
			guarded.PUT("/nodes/:id/ratios", s.setNodeRatios) // 超开比调优
			guarded.PUT("/nodes/:id/region", s.setNodeRegion) // 位置标签（仪表盘地图定位）
			guarded.GET("/nodes/:id/watermarks", s.nodeWatermarks)

			// 经典模式 VM（public schema）只读可见；创建/生命周期走新架构 coreapi
			//（POST /vms、任务轮询等由 SetCoreAPI 注入后挂载）。
			guarded.GET("/legacy/vms", s.listVMs)

			// 共享带宽池
			guarded.POST("/pools", s.createPool)
			guarded.GET("/pools", s.listPools)
			guarded.GET("/pools/:id", s.getPool)

			// 端口带宽策略（三场景之一：创建时保障总量校验）
			guarded.POST("/policies", s.createPolicy)
			guarded.GET("/policies", s.listPolicies)
			guarded.GET("/policies/:id", s.getPolicy)

			// 借用仲裁（场景 2/3）与回收
			guarded.POST("/policies/:id/borrow", s.requestBorrow)
			guarded.POST("/policies/:id/release", s.releaseBorrow)
			guarded.GET("/events", s.listEvents)

			// 超开水位告警
			guarded.GET("/alerts", s.listAlerts)
		}

		// Agent 内部 API：建机任务拉取与结果回报（见 agent.go）。
		// 节点凭据校验依赖 coreapi；coreapi 不可用时必须 fail closed，
		// 不能退回历史上的匿名任务通道。
		agentAPI := api.Group("", s.requireAgentCore())
		{
			agentAPI.GET("/agent/tasks/pending", s.agentPendingTasks)
			agentAPI.POST("/agent/tasks/report", s.agentReportTask)
		}
	}
	if s.core != nil {
		s.core.Register(api)
	} else {
		// coreapi 降级：注册明确的错误响应，避免控制台把 "no such api endpoint"
		// 当成"接口不存在"而无法判断真正原因（v0.9.3）。
		s.registerCoreUnavailable(api)
	}
	s.mountWebUI(r)
	return r
}

func (s *Server) requireAgentCore() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.core == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "node_auth_unavailable"})
			c.Abort()
			return
		}
		c.Next()
	}
}

func (s *Server) requireLegacyAdmin() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.core == nil || !s.core.HasScope(c, "legacy:admin") {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "forbidden"})
			return
		}
		c.Next()
	}
}

// requireCoreAuth legacy 管理面认证（v0.9.6，C-01）。
// 委托 coreapi 的统一鉴权（控制台会话 / 静态令牌 / API Key）。
// coreapi 降级时返回 503：无鉴权的管理面不能因为降级而重新变成匿名可达。
func (s *Server) requireCoreAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.core == nil {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error": gin.H{"code": "core_api_unavailable",
					"message": "核心服务未就绪，legacy 管理面已关闭匿名访问"}})
			return
		}
		if !s.core.Authorize(c) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Next()
	}
}

// registerCoreUnavailable 在 coreapi 降级时注册明确错误响应（v0.9.3）。
//
// 背景：coreapi 装配失败（DB/Redis/迁移任一不可用）时此前什么路由都不注册，
// 控制台登录得到 404「no such api endpoint」——运维无法区分"接口写错了"和
// "后端降级了"。这里注册关键端点的 503 + 具体原因，前端登录页可直接展示。
func (s *Server) registerCoreUnavailable(api *gin.RouterGroup) {
	reason := s.coreErr
	if reason == "" {
		reason = "core api not mounted (check DATABASE_URL / REDIS_URL / KVMCLOUD_CONSOLE_TOKEN)"
	}
	unavailable := func(c *gin.Context) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": gin.H{
			"code": "core_api_unavailable",
			"message": "控制面核心服务未就绪（数据库/Redis/迁移之一不可用）：" + reason,
			"detail": reason,
		}})
	}
	api.POST("/auth/login", unavailable)
	api.POST("/auth/logout", unavailable)
	api.GET("/auth/me", unavailable)
	for _, path := range []string{"/vms", "/volumes", "/node-overviews", "/dashboard/summary",
		"/settings/tls", "/api-keys", "/billing/ledger", "/tenants", "/networks"} {
		api.GET(path, unavailable)
		api.POST(path, unavailable)
		api.PUT(path, unavailable)
		api.DELETE(path, unavailable)
	}
	s.log.Warn("core api unavailable; registered explicit 503 handlers", "reason", reason)
}

// mountWebUI 控制台前端静态资源（go:embed vite 产物）：
// 前端与 API 同端口同源（/api 路由优先，其余走 NoRoute）。
// SPA history 模式：文件命中直出，未命中回退 index.html。
// 产物缺失（未跑 make frontend，仅 .placeholder）时返回明确 JSON 404。
// 配置了随机入口前缀（SetUIPrefix）时：SPA 入口只在 <prefix>/... 响应，
// 其余路径一律通用 404（面板不可扫描发现）；assets 静态资源不限前缀。
func (s *Server) mountWebUI(r *gin.Engine) {
	webFS, ok := webui.FS()
	if !ok {
		s.log.Warn("web ui not embedded (web/dist missing, run: make frontend)")
		r.NoRoute(func(c *gin.Context) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no such resource"})
		})
		return
	}
	hasUIPrefix := s.uiPrefix != ""
	r.NoRoute(func(c *gin.Context) {
		reqPath := c.Request.URL.Path
		if strings.HasPrefix(reqPath, "/api/") {
			c.JSON(http.StatusNotFound, gin.H{"error": "no such api endpoint"})
			return
		}

		// ① 静态资源：先按原路径找，再按"剥掉 UI 前缀"后的路径找。
		//
		// 为什么需要剥前缀：index.html 由 vite 以 base:'./' 生成，引用的是
		// `./assets/<hash>.js` 这类相对路径。访问 `/kc-xxxx/`（带尾斜杠）时
		// 浏览器会把相对路径解析成 `/kc-xxxx/assets/...`，而嵌入的 FS 里
		// 只有 `assets/...` —— 不剥前缀就找不到（v0.9.2 白屏修复）。
		if name, found := resolveStatic(webFS, reqPath, s.uiPrefix); found {
			// 隐身模式（L-02）：index.html 只能经 <prefix>/ 进入 —— 直接访问
			// /index.html 会绕过随机前缀把面板暴露给扫描器。
			if hasUIPrefix && name == "index.html" && !strings.HasPrefix(reqPath, s.uiPrefix+"/") &&
				reqPath != s.uiPrefix && reqPath != s.uiPrefix+"/" {
				c.JSON(http.StatusNotFound, gin.H{"error": "no such resource"})
				return
			}
			serveEmbedded(c, webFS, name)
			return
		}

		// ② SPA 入口。隐身模式下只认 <prefix>/...，其余一律通用 404。
		rel := reqPath
		if hasUIPrefix {
			if reqPath == s.uiPrefix {
				// 目录语义：规范化为带尾斜杠，保证相对资源路径解析一致。
				c.Redirect(http.StatusMovedPermanently, s.uiPrefix+"/")
				return
			}
			if !strings.HasPrefix(reqPath, s.uiPrefix+"/") {
				c.JSON(http.StatusNotFound, gin.H{"error": "no such resource"})
				return
			}
			rel = strings.TrimPrefix(reqPath, s.uiPrefix)
		}
		// 静态资源请求（带扩展名）找不到就必须 404 —— 绝不能回 index.html，
		// 否则 JS/CSS 请求收到 HTML，模块脚本因 MIME 不符被拒而白屏。
		if looksLikeAsset(rel) {
			c.JSON(http.StatusNotFound, gin.H{"error": "no such resource"})
			return
		}
		serveEmbedded(c, webFS, "index.html")
	})
}

// resolveStatic 在嵌入 FS 中定位静态资源，返回 FS 内相对路径。
// 依次尝试：原路径 → 剥掉 UI 前缀后的路径（应对带尾斜杠的相对资源引用）。
func resolveStatic(webFS fs.FS, reqPath, uiPrefix string) (string, bool) {
	candidates := []string{strings.TrimPrefix(reqPath, "/")}
	if uiPrefix != "" && strings.HasPrefix(reqPath, uiPrefix+"/") {
		trimmed := strings.TrimPrefix(reqPath, uiPrefix)
		candidates = append(candidates, strings.TrimPrefix(trimmed, "/"))
	}
	for _, name := range candidates {
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		// go:embed 的 FS 不允许 .. 穿越：统一拒绝（防目录遍历）。
		if strings.Contains(name, "..") {
			continue
		}
		f, err := webFS.Open(name)
		if err != nil {
			continue
		}
		stat, serr := f.Stat()
		_ = f.Close()
		if serr == nil && !stat.IsDir() {
			return name, true
		}
	}
	return "", false
}

// looksLikeAsset 判断请求是否在要具体文件（含扩展名）而非 SPA 路由。
func looksLikeAsset(p string) bool {
	base := p
	if i := strings.LastIndexByte(base, '/'); i >= 0 {
		base = base[i+1:]
	}
	return strings.Contains(base, ".")
}

// serveEmbedded 从嵌入 FS 输出文件（显式 MIME + 分级缓存 + 安全头）。
func serveEmbedded(c *gin.Context, webFS fs.FS, name string) {
	data, err := fs.ReadFile(webFS, name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "static resource unavailable"})
		return
	}
	ct := mime.TypeByExtension(path.Ext(name))
	if ct == "" {
		ct = "application/octet-stream"
	}
	// 安全头（v0.9.6，L-02）：nosniff 防 MIME 混淆型 XSS；DENY 防点击劫持；
	// Referrer-Policy 防隐身前缀经 Referer 泄露。HSTS 由 TLS 监听层加。
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-Frame-Options", "DENY")
	c.Header("Referrer-Policy", "no-referrer")
	// 带内容 hash 的构建产物可长缓存；index.html 必须不缓存，
	// 否则升级后浏览器仍加载旧资源清单。
	if name == "index.html" {
		c.Header("Cache-Control", "no-cache")
	} else if strings.HasPrefix(name, "assets/") {
		c.Header("Cache-Control", "public, max-age=31536000, immutable")
	}
	c.Data(http.StatusOK, ct, data)
}

// SetTLSManager 注入 TLS 管理器（可选；nil = 不启用内置 HTTPS）。
func (s *Server) SetTLSManager(m *tlsmgr.Manager) { s.tls = m }

// ListenAndServeTLS 启用内置 HTTPS 监听（额外于 HTTP；证书由 tlsmgr 提供，
// 支持热加载——UI 上传或 env 轮换无需重启）。mgr 未注入时为 no-op；
// 注入但证书未就绪时监听常驻、握手被拒（GetCertificate 返回 ErrNoTLS），
// 证书上传/持久化恢复后新握手立即成功——无需重启。
func (s *Server) ListenAndServeTLS(ctx context.Context, addr string) error {
	if s.tls == nil {
		return nil
	}
	// HSTS（H-02）：HTTPS 响应声明"一年内本主机只用 https"，
	// 防 SSL-strip 把管理员降级到明文监听。
	hsts := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			h.ServeHTTP(w, r)
		})
	}
	srv := &http.Server{Addr: addr, Handler: hsts(s.Router()), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: s.tls.GetCertificate}}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	s.log.Info("https listening", "addr", addr)
	err := srv.ListenAndServeTLS("", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// ListenAndServe 阻塞提供 HTTP 服务。
// HTTP listener 只允许 loopback；远程访问必须走 HTTPS。配置证书后，本机
// 浏览器入口（非 /api/、非 /healthz 的 GET）跳到证书域名；API 保持原语义。
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	if err := validateLoopbackHTTPAddr(addr); err != nil {
		return err
	}
	var handler http.Handler = s.Router()
	if s.tls != nil && s.tls.Enabled() {
		// 跳转目标主机：优先证书域名（公网可信）；无域名则不跳
		//（https 的 IP 访问会证书告警，跳了反而吓用户，保持原路径可用）。
		domain := s.tls.Status().Domain
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/api/") &&
				r.URL.Path != "/healthz" && domain != "" {
				target := *r.URL
				target.Scheme = "https"
				target.Host = domain
				http.Redirect(w, r, target.String(), http.StatusMovedPermanently)
				return
			}
			s.Router().ServeHTTP(w, r)
		})
	}
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 120 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	s.log.Info("http listening", "addr", addr)
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func validateLoopbackHTTPAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil || !ip.IsLoopback() {
		return errors.New("CONTROL_HTTP_ADDR must bind to loopback; expose the control plane through HTTPS")
	}
	return nil
}

func requestLogger(log *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		log.Info("http", "method", c.Request.Method, "path", c.Request.URL.Path,
			"status", c.Writer.Status(), "dur", time.Since(start).String())
	}
}

func errStatus(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
	case errors.Is(err, store.ErrOvercommit):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "overcommit_exceeded"})
	case errors.Is(err, store.ErrInsufficientBW):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "code": "insufficient_bandwidth"})
	case errors.Is(err, store.ErrConflict):
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
}

func queryLimit(c *gin.Context) int {
	n, _ := strconv.Atoi(c.DefaultQuery("limit", "200"))
	return n
}

// ---------------- nodes ----------------

func (s *Server) listNodes(c *gin.Context) {
	nodes, err := s.st.ListNodes(c.Request.Context())
	if err != nil {
		errStatus(c, err)
		return
	}
	// 附带水位
	type nodeWithWM struct {
		*model.Node
		Watermarks monitor.Watermarks `json:"watermarks"`
	}
	out := make([]nodeWithWM, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodeWithWM{Node: n, Watermarks: monitor.ComputeWatermarks(n)})
	}
	c.JSON(http.StatusOK, out)
}

func (s *Server) getNode(c *gin.Context) {
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": n, "watermarks": monitor.ComputeWatermarks(n)})
}

type createNodeReq struct {
	Hostname          string  `json:"hostname" binding:"required"`
	PhysicalVCPUs     int32   `json:"physical_vcpus" binding:"required,min=1"`
	PhysicalMemMB     int64   `json:"physical_mem_mb" binding:"required,min=1"`
	PhysicalDiskGB    int64   `json:"physical_disk_gb" binding:"required,min=1"`
	PhysicalNICBwKbps int64   `json:"physical_nic_bandwidth_kbps" binding:"required,min=1"`
	CPU_ratio         float64 `json:"cpu_overcommit_ratio"`
	Mem_ratio         float64 `json:"mem_overcommit_ratio"`
	Disk_ratio        float64 `json:"disk_overcommit_ratio"`
	BW_ratio          float64 `json:"bw_overcommit_ratio"`
}

func (s *Server) createNode(c *gin.Context) {
	var q createNodeReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	n := &model.Node{
		Hostname: q.Hostname, Status: model.NodeStatusOnline,
		PhysicalVCPUs: q.PhysicalVCPUs, PhysicalMemMB: q.PhysicalMemMB,
		PhysicalDiskGB: q.PhysicalDiskGB, PhysicalNICBwKbps: q.PhysicalNICBwKbps,
		CPUOvercommitRatio: orDefault(q.CPU_ratio, 4.0), MemOvercommitRatio: orDefault(q.Mem_ratio, 1.5),
		DiskOvercommitRatio: orDefault(q.Disk_ratio, 2.0), BWOvercommitRatio: orDefault(q.BW_ratio, 1.0),
	}
	if err := s.st.CreateNode(c.Request.Context(), n); err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusCreated, n)
}

func orDefault(v, def float64) float64 {
	if v < 1 {
		return def
	}
	return v
}

type setRatiosReq struct {
	CPU  float64 `json:"cpu_overcommit_ratio" binding:"required,gte=1"`
	Mem  float64 `json:"mem_overcommit_ratio" binding:"required,gte=1"`
	Disk float64 `json:"disk_overcommit_ratio" binding:"required,gte=1"`
	BW   float64 `json:"bw_overcommit_ratio" binding:"required,gte=1"`
}

func (s *Server) setNodeRatios(c *gin.Context) {
	var q setRatiosReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := s.st.SetNodeRatios(c.Request.Context(), c.Param("id"), q.CPU, q.Mem, q.Disk, q.BW); err != nil {
		errStatus(c, err)
		return
	}
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": n, "watermarks": monitor.ComputeWatermarks(n)})
}

func (s *Server) nodeWatermarks(c *gin.Context) {
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, monitor.ComputeWatermarks(n))
}

type setRegionReq struct {
	Region string `json:"region" binding:"max=64"`
}

// setNodeRegion 设置节点位置标签；空串 = 清除（地图回落到默认位置）。
func (s *Server) setNodeRegion(c *gin.Context) {
	var q setRegionReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	region := strings.ToLower(strings.TrimSpace(q.Region))
	if err := s.st.SetNodeRegion(c.Request.Context(), c.Param("id"), region); err != nil {
		errStatus(c, err)
		return
	}
	n, err := s.st.GetNode(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"node": n, "watermarks": monitor.ComputeWatermarks(n)})
}

// ---------------- vms（经典模式：public schema 只读） ----------------

func (s *Server) listVMs(c *gin.Context) {
	vms, err := s.st.ListVMs(c.Request.Context(), c.Query("node_id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, vms)
}

// ---------------- pools / policies / borrow ----------------

type createPoolReq struct {
	TenantName        string `json:"tenant_name" binding:"required"`
	Name              string `json:"name" binding:"required"`
	TotalCapacityKbps int64  `json:"total_capacity_kbps" binding:"required,min=1"`
}

func (s *Server) createPool(c *gin.Context) {
	var q createPoolReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	tenantID, err := s.st.EnsureTenant(c.Request.Context(), q.TenantName)
	if err != nil {
		errStatus(c, err)
		return
	}
	p := &model.SharedBandwidthPool{TenantID: tenantID, Name: q.Name, TotalCapacityKbps: q.TotalCapacityKbps}
	if err := s.st.CreatePool(c.Request.Context(), p); err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusCreated, p)
}

func (s *Server) listPools(c *gin.Context) {
	pools, err := s.st.ListPools(c.Request.Context(), c.Query("tenant_id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, pools)
}

func (s *Server) getPool(c *gin.Context) {
	p, err := s.st.GetPool(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

type createPolicyReq struct {
	VNICID       string  `json:"vnic_id" binding:"required"`
	Direction    string  `json:"direction" binding:"required"`
	MinKbps      int64   `json:"min_kbps" binding:"gte=0"`
	MaxKbps      int64   `json:"max_kbps" binding:"required,min=1"`
	SharedPoolID *string `json:"shared_pool_id"`
	Priority     int     `json:"priority"`
}

func (s *Server) createPolicy(c *gin.Context) {
	var q createPolicyReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	p, err := s.st.CreatePolicy(c.Request.Context(), &model.PortBandwidthPolicy{
		VNICID: q.VNICID, Direction: q.Direction,
		MinKbps: q.MinKbps, MaxKbps: q.MaxKbps, SharedPoolID: q.SharedPoolID, Priority: q.Priority,
	})
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusCreated, p)
}

func (s *Server) listPolicies(c *gin.Context) {
	list, err := s.st.ListPolicies(c.Request.Context(), c.Query("vnic_id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, list)
}

func (s *Server) getPolicy(c *gin.Context) {
	p, err := s.st.GetPolicy(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}

type borrowReq struct {
	RequestedKbps int64 `json:"requested_kbps" binding:"required,min=1"`
}

// requestBorrow 场景 2（直接授予）与场景 3（抢占）统一入口。
func (s *Server) requestBorrow(c *gin.Context) {
	var q borrowReq
	if err := c.ShouldBindJSON(&q); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	d, pol, err := s.st.RequestBorrow(c.Request.Context(), c.Param("id"), q.RequestedKbps)
	if err != nil {
		errStatus(c, err)
		return
	}
	httpStatus := http.StatusOK
	if d.Reason == model.BorrowReasonDenied {
		httpStatus = http.StatusConflict
	}
	c.JSON(httpStatus, gin.H{"decision": d, "policy": pol})
}

func (s *Server) releaseBorrow(c *gin.Context) {
	pol, err := s.st.ReleaseBorrow(c.Request.Context(), c.Param("id"))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, pol)
}

func (s *Server) listEvents(c *gin.Context) {
	events, err := s.st.ListBorrowEvents(c.Request.Context(), c.Query("policy_id"), queryLimit(c))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, events)
}

func (s *Server) listAlerts(c *gin.Context) {
	alerts, err := s.st.ListAlerts(c.Request.Context(), c.Query("node_id"), queryLimit(c))
	if err != nil {
		errStatus(c, err)
		return
	}
	c.JSON(http.StatusOK, alerts)
}
