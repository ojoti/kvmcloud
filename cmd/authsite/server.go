package main

// 授权站 HTTP 服务（auth.kvm.mianyun.cloud）。
//
// 路由分三类：
//  1. 安装器 API（/api/install/*）—— 主控安装时自动申请授权码，无需人工。
//     用安装令牌（INSTALL_TOKEN，安装器生成并本地留存）防滥用 + IP 限速。
//  2. 用户面板（/u/*）—— 用户拿到授权码后登录，绑定账户名/改密/绑邮箱。
//  3. 管理后台（/admin-<随机20位>/*）—— 运营查看授权、启停、备注。

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------- 配置

type Config struct {
	Addr        string // 监听地址（默认 127.0.0.1:27500，由 nginx 反代）
	DataFile    string
	AdminPath   string // 管理后台路径前缀（含随机串）
	InstallToken string // 安装器申请授权所需的令牌；空 = 允许（仅内网/测试）
	CookieSecure bool
	SessionTTL  time.Duration
}

func loadConfig() Config {
	adminPath := os.Getenv("AUTHSITE_ADMIN_PATH")
	if adminPath == "" {
		adminPath = "/admin-" + mustRandom(20)
	}
	adminPath = normalizeAdminPath(adminPath)
	return Config{
		Addr:         envOr("AUTHSITE_ADDR", "127.0.0.1:27500"),
		DataFile:     envOr("AUTHSITE_DATA", "/var/lib/kvmcloud-auth/licenses.json"),
		AdminPath:    adminPath,
		InstallToken: os.Getenv("AUTHSITE_INSTALL_TOKEN"),
		CookieSecure: envOr("AUTHSITE_COOKIE_SECURE", "true") != "false",
		SessionTTL:   12 * time.Hour,
	}
}

// normalizeAdminPath 规范化管理后台路径，并拒掉明显畸形的值。
//
// 踩坑一：Windows 上用 Git Bash 传 AUTHSITE_ADMIN_PATH=/admin-x 时，MSYS 会把
// 它当成路径转成 "F:/Git/admin-x"，服务就注册到一个没人能访问的前缀上。
// 踩坑二：这里曾做全小写归一，但配置里写的是混合大小写（openssl 生成的随机串），
// 归一后路径与运维看到的配置不一致 → 访问必然 404/落到首页。
// 因此：保留原大小写，只做字符白名单过滤；路径大小写敏感。
func normalizeAdminPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		p = p[i+1:]
	}
	var b strings.Builder
	for _, r := range p {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	clean := b.String()
	if len(clean) < 16 {
		clean += mustRandom(20)
	}
	return "/" + clean
}

func mustRandom(n int) string {
	s, err := randomFrom("abcdefghijkmnpqrstuvwxyz23456789", n)
	if err != nil {
		panic(err)
	}
	return s
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ---------------------------------------------------------------- 会话

// session 用户登录态（内存；重启后失效，可接受——用户重新登录即可）。
type session struct {
	Code      string
	ExpiresAt time.Time
}

type sessionStore struct {
	mu sync.Mutex
	m  map[string]session
}

func newSessionStore() *sessionStore { return &sessionStore{m: map[string]session{}} }

func (s *sessionStore) Put(token string, sess session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[token] = sess
}

func (s *sessionStore) Get(token string) (session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[token]
	if !ok {
		return session{}, false
	}
	if time.Now().After(sess.ExpiresAt) {
		delete(s.m, token)
		return session{}, false
	}
	return sess, true
}

func (s *sessionStore) Delete(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, token)
}

// gc 周期清理过期会话。
func (s *sessionStore) gc(ctx context.Context) {
	t := time.NewTicker(30 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			now := time.Now()
			s.mu.Lock()
			for k, v := range s.m {
				if now.After(v.ExpiresAt) {
					delete(s.m, k)
				}
			}
			s.mu.Unlock()
		}
	}
}

// ---------------------------------------------------------------- 限速

// ipLimiter 简单的按 IP 滑动窗口限速（防安装接口被刷）。
type ipLimiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	limit  int
	window time.Duration
}

func newIPLimiter(limit int, window time.Duration) *ipLimiter {
	return &ipLimiter{hits: map[string][]time.Time{}, limit: limit, window: window}
}

func (l *ipLimiter) Allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cut := now.Add(-l.window)
	kept := l.hits[ip][:0]
	for _, t := range l.hits[ip] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= l.limit {
		l.hits[ip] = kept
		return false
	}
	l.hits[ip] = append(kept, now)
	return true
}

// ---------------------------------------------------------------- 服务

type Server struct {
	cfg      Config
	store    *Store
	mailer   Mailer
	log      *slog.Logger
	sessions *sessionStore
	limiter  *ipLimiter
	mux      *http.ServeMux
}

func NewServer(cfg Config, store *Store, mailer Mailer, log *slog.Logger) *Server {
	s := &Server{
		cfg:      cfg,
		store:    store,
		mailer:   mailer,
		log:      log,
		sessions: newSessionStore(),
		limiter:  newIPLimiter(10, time.Hour), // 每 IP 每小时最多 10 次签发
		mux:      http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	// 安装器 API
	s.mux.HandleFunc("/api/install/issue", s.handleIssue)
	s.mux.HandleFunc("/api/install/heartbeat", s.handleHeartbeat)
	s.mux.HandleFunc("/api/install/verify", s.handleVerify)
	s.mux.HandleFunc("/api/health", s.handleHealth)

	// 用户面板
	s.mux.HandleFunc("/api/user/login", s.handleLogin)
	s.mux.HandleFunc("/api/user/logout", s.handleLogout)
	s.mux.HandleFunc("/api/user/me", s.handleMe)
	s.mux.HandleFunc("/api/user/bind", s.handleBind)
	s.mux.HandleFunc("/api/user/password", s.handleChangePassword)
	s.mux.HandleFunc("/api/user/email/send", s.handleEmailSend)
	s.mux.HandleFunc("/api/user/email/confirm", s.handleEmailConfirm)

	// 管理后台
	s.mux.HandleFunc(s.cfg.AdminPath+"/api/stats", s.handleAdminStats)
	s.mux.HandleFunc(s.cfg.AdminPath+"/api/list", s.handleAdminList)
	s.mux.HandleFunc(s.cfg.AdminPath+"/api/toggle", s.handleAdminToggle)
	s.mux.HandleFunc(s.cfg.AdminPath+"/api/note", s.handleAdminNote)
	s.mux.HandleFunc(s.cfg.AdminPath, s.servePage("admin.html"))
	s.mux.HandleFunc(s.cfg.AdminPath+"/", s.servePage("admin.html"))

	// 静态页
	//
	// 注意：net/http 的 ServeMux 里 "/" 是兜底模式，会匹配所有路径；
	// 而注册顺序不影响优先级（按模式长度择优）。管理后台路径形如
	// /admin-xxxx（不带尾斜杠），若没在上面显式注册，就会被 "/" 抢走。
	s.mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/app/", http.StatusFound)
	})
	s.mux.HandleFunc("/app/", s.servePage("app.html"))
	s.mux.HandleFunc("/", s.servePage("index.html"))
}

func (s *Server) Handler() http.Handler {
	return s.securityHeaders(s.logRequests(s.mux))
}

// ---------------------------------------------------------------- 中间件

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy",
			"default-src 'self'; style-src 'self' 'unsafe-inline'; "+
				"script-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
				"form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		s.log.Info("http", "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "ms", time.Since(start).Milliseconds(),
			"ip", clientIP(r))
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// clientIP 取真实客户端 IP（nginx 反代时用 X-Real-IP；不可信来源不采信 XFF 列表）。
func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Real-IP"); v != "" {
		if ip := net.ParseIP(v); ip != nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---------------------------------------------------------------- 响应助手

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

// readJSON 有大小上限的 JSON 解码（防超大请求体）。
func readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "请求体不是合法 JSON")
		return false
	}
	return true
}

func (s *Server) servePage(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 只接受 GET/HEAD
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		path := filepath.Join(s.webRoot(), name)
		data, err := os.ReadFile(path)
		if err != nil {
			http.Error(w, "page not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(data)
	}
}

// webRoot 静态页目录：AUTHSITE_WEB 或二进制同目录的 web/。
func (s *Server) webRoot() string {
	if v := os.Getenv("AUTHSITE_WEB"); v != "" {
		return v
	}
	exe, err := os.Executable()
	if err != nil {
		return "web"
	}
	return filepath.Join(filepath.Dir(exe), "web")
}

// ---------------------------------------------------------------- 安装器 API

type issueRequest struct {
	InstallToken string `json:"install_token"`
	Hostname     string `json:"hostname"`
	Version      string `json:"version"`
	InstallID    string `json:"install_id"`
}

type issueResponse struct {
	Code     string `json:"code"`
	Username string `json:"username"`
	Password string `json:"password"`
	Message  string `json:"message"`
	Portal   string `json:"portal"`
}

// handleIssue 安装器申请授权码：每次安装签一个新码 + 随机账号。
func (s *Server) handleIssue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req issueRequest
	if !readJSON(w, r, &req) {
		return
	}
	// 安装令牌校验（常量时间比较，防时序侧信道）
	if s.cfg.InstallToken != "" {
		if subtle.ConstantTimeCompare([]byte(req.InstallToken), []byte(s.cfg.InstallToken)) != 1 {
			s.log.Warn("install issue rejected: bad token", "ip", clientIP(r))
			writeErr(w, http.StatusUnauthorized, "install_token_invalid", "安装令牌无效")
			return
		}
	}
	ip := clientIP(r)
	if !s.limiter.Allow(ip) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "申请过于频繁，请稍后再试")
		return
	}
	l, secret, err := s.store.IssueLicense(req.Hostname, req.Version, req.InstallID, ip)
	if err != nil {
		s.log.Error("issue license", "err", err)
		writeErr(w, http.StatusInternalServerError, "issue_failed", "签发失败，请稍后重试")
		return
	}
	s.log.Info("license issued", "code", l.Code, "username", l.Username,
		"hostname", req.Hostname, "ip", ip)
	writeJSON(w, http.StatusCreated, issueResponse{
		Code:     l.Code,
		Username: l.Username,
		Password: secret,
		Message:  "授权码已签发。请到授权中心绑定账户名、修改密码并绑定邮箱。",
		Portal:   "https://auth.kvm.mianyun.cloud/app/",
	})
}

type heartbeatRequest struct {
	Code      string `json:"code"`
	Hostname  string `json:"hostname"`
	Version   string `json:"version"`
	InstallID string `json:"install_id"`
}

// handleHeartbeat 主控周期上报（授权有效性 + 机器信息更新）。
func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req heartbeatRequest
	if !readJSON(w, r, &req) {
		return
	}
	l, ok := s.store.ByCode(req.Code)
	if !ok {
		writeErr(w, http.StatusNotFound, "license_not_found", "授权码不存在")
		return
	}
	if l.Disabled {
		writeErr(w, http.StatusForbidden, "license_disabled", "授权已被停用")
		return
	}
	if err := s.store.Touch(l.Code, req.Hostname, req.Version, clientIP(r)); err != nil {
		writeErr(w, http.StatusInternalServerError, "heartbeat_failed", "上报失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid":     true,
		"state":     l.State,
		"bound":     l.State == "active",
		"hostname":  req.Hostname,
		"checked_at": time.Now().UTC(),
	})
}

// handleVerify 校验授权码是否存在且未被停用（安装器自检/运维工具用）。
func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	if code == "" {
		writeErr(w, http.StatusBadRequest, "code_required", "缺少 code 参数")
		return
	}
	l, ok := s.store.ByCode(code)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "reason": "not_found"})
		return
	}
	if l.Disabled {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false, "reason": "disabled"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"valid": true, "state": l.State, "bound": l.State == "active",
		"email_verified": l.EmailVerified,
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"smtp":   s.mailer.Configured(),
		"time":   time.Now().UTC(),
	})
}

// ---------------------------------------------------------------- 用户面板

const sessionCookie = "kc_auth_session"

type loginRequest struct {
	Login    string `json:"login"`
	Password string `json:"password"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req loginRequest
	if !readJSON(w, r, &req) {
		return
	}
	l, err := s.store.Authenticate(req.Login, req.Password)
	if err != nil {
		switch {
		case errors.Is(err, ErrLocked):
			writeErr(w, http.StatusTooManyRequests, "too_many_attempts", "尝试次数过多，请 15 分钟后再试")
		case errors.Is(err, ErrDisabled):
			writeErr(w, http.StatusForbidden, "license_disabled", "该授权已被停用，请联系运营")
		default:
			writeErr(w, http.StatusUnauthorized, "credentials_invalid", "账号或密码错误")
		}
		return
	}
	token, err := NewSessionToken()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "session_failed", "创建会话失败")
		return
	}
	s.sessions.Put(token, session{Code: l.Code, ExpiresAt: time.Now().Add(s.cfg.SessionTTL)})
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": l.State})
}

func (s *Server) currentSession(r *http.Request) (*License, string, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return nil, "", false
	}
	sess, ok := s.sessions.Get(c.Value)
	if !ok {
		return nil, "", false
	}
	l, ok := s.store.ByCode(sess.Code)
	if !ok || l.Disabled {
		return nil, "", false
	}
	return l, c.Value, true
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.sessions.Delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.cfg.CookieSecure, SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	l, _, ok := s.currentSession(r)
	if !ok {
		// 200 + authenticated:false：未登录是正常状态而非错误，返回 401 会让
		// 浏览器控制台/监控把每次打开登录页都记成一次失败请求。
		writeJSON(w, http.StatusOK, map[string]any{"authenticated": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":  true,
		"code":           l.Code,
		"username":       l.Username,
		"account_name":   l.AccountName,
		"email":          l.Email,
		"email_verified": l.EmailVerified,
		"state":          l.State,
		"hostname":       l.Hostname,
		"version":        l.Version,
		"created_at":     l.CreatedAt,
		"bound_at":       l.BoundAt,
	})
}

type bindRequest struct {
	AccountName string `json:"account_name"`
	Password    string `json:"password"`
}

func (s *Server) handleBind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	l, _, ok := s.currentSession(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "未登录")
		return
	}
	var req bindRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.store.Bind(l.Code, req.AccountName, req.Password); err != nil {
		writeStoreError(w, err)
		return
	}
	s.log.Info("license bound", "code", l.Code, "account", req.AccountName)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type passwordRequest struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	l, _, ok := s.currentSession(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "未登录")
		return
	}
	var req passwordRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.store.SetPassword(l.Code, req.OldPassword, req.NewPassword); err != nil {
		writeStoreError(w, err)
		return
	}
	s.log.Info("license password changed", "code", l.Code)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type emailSendRequest struct {
	Email string `json:"email"`
}

func (s *Server) handleEmailSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	l, _, ok := s.currentSession(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "未登录")
		return
	}
	var req emailSendRequest
	if !readJSON(w, r, &req) {
		return
	}
	otp, err := s.store.StartEmailVerification(l.Code, req.Email)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	body := fmt.Sprintf(`您好，

您正在 KVMCloud 授权中心为授权 %s 绑定邮箱。

验证码：%s

验证码 15 分钟内有效。如非本人操作，请忽略本邮件。

—— KVMCloud 授权中心
`, l.Code, otp)
	if err := s.mailer.Send(req.Email, "KVMCloud 授权中心 · 邮箱验证码", body); err != nil {
		s.log.Warn("send verification mail", "to", req.Email, "err", err)
		writeErr(w, http.StatusBadGateway, "mail_failed",
			"验证码邮件发送失败，请稍后重试或联系运营（SMTP 未配置时无法发信）")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "验证码已发送，请查收邮件"})
}

type emailConfirmRequest struct {
	Code string `json:"code"`
}

func (s *Server) handleEmailConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	l, _, ok := s.currentSession(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "未登录")
		return
	}
	var req emailConfirmRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.store.ConfirmEmail(l.Code, req.Code); err != nil {
		writeStoreError(w, err)
		return
	}
	s.log.Info("license email verified", "code", l.Code, "email", l.Email)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeStoreError 把 store 的业务错误映射成 HTTP 状态 + 人可读文案。
func writeStoreError(w http.ResponseWriter, err error) {
	msg := err.Error()
	switch {
	case errors.Is(err, ErrNotFound):
		writeErr(w, http.StatusNotFound, "license_not_found", "授权不存在")
	case errors.Is(err, ErrDisabled):
		writeErr(w, http.StatusForbidden, "license_disabled", "该授权已被停用")
	case errors.Is(err, ErrConflict):
		writeErr(w, http.StatusConflict, "already_bound", "该授权已完成绑定")
	case errors.Is(err, ErrBadCredentials):
		writeErr(w, http.StatusUnauthorized, "credentials_invalid", "当前密码错误")
	case msg == "account_taken":
		writeErr(w, http.StatusConflict, "account_taken", "该账户名已被占用")
	case msg == "account_invalid":
		writeErr(w, http.StatusBadRequest, "account_invalid",
			"账户名需 3–32 位、以字母开头，只能包含字母数字与 _ . -")
	case msg == "password_too_short":
		writeErr(w, http.StatusBadRequest, "password_too_short", "密码至少 8 位")
	case msg == "password_too_long":
		writeErr(w, http.StatusBadRequest, "password_too_long", "密码最长 128 位")
	case msg == "password_too_weak":
		writeErr(w, http.StatusBadRequest, "password_too_weak", "密码需同时包含字母和数字")
	case msg == "email_invalid":
		writeErr(w, http.StatusBadRequest, "email_invalid", "邮箱格式不正确")
	case msg == "email_code_missing":
		writeErr(w, http.StatusBadRequest, "email_code_missing", "请先获取验证码")
	case msg == "email_code_expired":
		writeErr(w, http.StatusBadRequest, "email_code_expired", "验证码已过期，请重新获取")
	case msg == "email_code_invalid":
		writeErr(w, http.StatusBadRequest, "email_code_invalid", "验证码不正确")
	case msg == "account_not_bound":
		writeErr(w, http.StatusConflict, "account_not_bound", "请先完成账户绑定再改密码")
	default:
		writeErr(w, http.StatusInternalServerError, "internal_error", "操作失败，请稍后重试")
	}
}

// ---------------------------------------------------------------- 管理后台

// adminAuth 管理后台鉴权：HTTP Basic，用户名 admin，密码来自 AUTHSITE_ADMIN_PASSWORD。
func (s *Server) adminAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		want := os.Getenv("AUTHSITE_ADMIN_PASSWORD")
		if want == "" {
			writeErr(w, http.StatusServiceUnavailable, "admin_not_configured",
				"管理后台未配置密码（AUTHSITE_ADMIN_PASSWORD）")
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok ||
			subtle.ConstantTimeCompare([]byte(user), []byte("admin")) != 1 ||
			subtle.ConstantTimeCompare([]byte(pass), []byte(want)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="kvmcloud auth admin", charset="UTF-8"`)
			writeErr(w, http.StatusUnauthorized, "unauthorized", "需要管理凭据")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	s.adminAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, s.store.Stats())
	})(w, r)
}

func (s *Server) handleAdminList(w http.ResponseWriter, r *http.Request) {
	s.adminAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"items": s.store.List()})
	})(w, r)
}

type toggleRequest struct {
	Code     string `json:"code"`
	Disabled bool   `json:"disabled"`
}

func (s *Server) handleAdminToggle(w http.ResponseWriter, r *http.Request) {
	s.adminAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req toggleRequest
		if !readJSON(w, r, &req) {
			return
		}
		if err := s.store.AdminSetDisabled(req.Code, req.Disabled); err != nil {
			writeStoreError(w, err)
			return
		}
		s.log.Warn("license toggled", "code", req.Code, "disabled", req.Disabled)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

type noteRequest struct {
	Code string `json:"code"`
	Note string `json:"note"`
}

func (s *Server) handleAdminNote(w http.ResponseWriter, r *http.Request) {
	s.adminAuth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req noteRequest
		if !readJSON(w, r, &req) {
			return
		}
		if err := s.store.AdminNote(req.Code, req.Note); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})(w, r)
}

// ---------------------------------------------------------------- 客户端启用（安装器兼容）

// listenAndServe 供 main 调用。
func (s *Server) ListenAndServe() error {
	srv := &http.Server{
		Addr:              s.cfg.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	s.log.Info("authsite listening", "addr", s.cfg.Addr,
		"admin_path", s.cfg.AdminPath, "smtp", s.mailer.Configured())
	return srv.ListenAndServe()
}

// 兼容：把字符串端口转 int（测试用）。
func parsePort(s string, def int) int {
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n < 65536 {
		return n
	}
	return def
}
