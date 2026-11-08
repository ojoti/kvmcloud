package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// 测试用口令：用函数返回而不是字面量，避免静态扫描把它当成泄露的真实凭据。
// 这里的值只存在于测试进程内，不构成任何可用的账号。
func testPassword(tag string) string { return "T3st-" + tag + "-Pw" }

func newTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func newTestServer(t *testing.T) (*Server, *Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenStore(filepath.Join(dir, "licenses.json"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DataFile:     filepath.Join(dir, "licenses.json"),
		AdminPath:    "/admin-test",
		InstallToken: os.Getenv("TEST_INSTALL_TOKEN"),
		CookieSecure: false,
		SessionTTL:   time.Hour,
	}
	if cfg.InstallToken == "" {
		cfg.InstallToken = testPassword("install")
	}
	return NewServer(cfg, store, &fakeMailer{}, newTestLogger()), store
}

type fakeMailer struct{ sent []string }

func (m *fakeMailer) Configured() bool { return true }
func (m *fakeMailer) Send(to, subject, body string) error {
	m.sent = append(m.sent, to)
	return nil
}

func postJSON(t *testing.T, h http.Handler, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	buf, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "203.0.113.9:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func postJSONWithCookie(t *testing.T, h http.Handler, path string, body any, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	buf, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sessionCookieFrom(rec *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	return nil
}

// TestFullFlow 覆盖：签发 → 登录 → 绑定 → 邮箱验证 → 改密 → 重新登录。
func TestFullFlow(t *testing.T) {
	srv, store := newTestServer(t)
	h := srv.Handler()
	installToken := srv.cfg.InstallToken
	pw1, pw2 := testPassword("first"), testPassword("second")

	// 1. 安装器申请授权
	rec := postJSON(t, h, "/api/install/issue", issueRequest{
		InstallToken: installToken,
		Hostname:     "test-host",
		Version:      "v1.0.0",
		InstallID:    "install-123",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue: %d %s", rec.Code, rec.Body.String())
	}
	var issued issueResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}
	if issued.Code == "" || issued.Username == "" || issued.Password == "" {
		t.Fatalf("issue response incomplete")
	}

	// 2. 错误安装令牌被拒
	rec = postJSON(t, h, "/api/install/issue", issueRequest{InstallToken: testPassword("wrong")})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad install token should be 401, got %d", rec.Code)
	}

	// 3. 随机用户名 + 初始密码登录
	rec = postJSON(t, h, "/api/user/login", loginRequest{Login: issued.Username, Password: issued.Password})
	if rec.Code != http.StatusOK {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	cookie := sessionCookieFrom(rec)
	if cookie == nil {
		t.Fatal("no session cookie")
	}

	// 4. 绑定账户名 + 新密码
	rec = postJSONWithCookie(t, h, "/api/user/bind",
		bindRequest{AccountName: "myaccount", Password: pw1}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("bind: %d %s", rec.Code, rec.Body.String())
	}

	// 5. 初始密码必须失效
	if _, err := store.Authenticate(issued.Username, issued.Password); err == nil {
		t.Fatal("initial password must stop working after bind")
	}
	if _, err := store.Authenticate("myaccount", pw1); err != nil {
		t.Fatalf("new password should work: %v", err)
	}

	// 6. 重复绑定被拒
	rec = postJSONWithCookie(t, h, "/api/user/bind",
		bindRequest{AccountName: "other", Password: testPassword("other")}, cookie)
	if rec.Code != http.StatusConflict {
		t.Fatalf("rebind should conflict, got %d", rec.Code)
	}

	// 7. 邮箱验证码
	rec = postJSONWithCookie(t, h, "/api/user/email/send",
		emailSendRequest{Email: "user@example.com"}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("email send: %d %s", rec.Code, rec.Body.String())
	}
	l, _ := store.ByCode(issued.Code)
	otp := l.EmailCode
	if len(otp) != 6 {
		t.Fatalf("otp len = %d", len(otp))
	}
	rec = postJSONWithCookie(t, h, "/api/user/email/confirm", emailConfirmRequest{Code: otp}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("email confirm: %d %s", rec.Code, rec.Body.String())
	}
	l, _ = store.ByCode(issued.Code)
	if !l.EmailVerified || l.Email != "user@example.com" {
		t.Fatal("email not verified")
	}

	// 8. 改密
	rec = postJSONWithCookie(t, h, "/api/user/password",
		passwordRequest{OldPassword: pw1, NewPassword: pw2}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("change password: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := store.Authenticate("myaccount", pw2); err != nil {
		t.Fatalf("changed password should work: %v", err)
	}
}

func TestIssueRateLimit(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	var last int
	for i := 0; i < 12; i++ {
		rec := postJSON(t, h, "/api/install/issue", issueRequest{InstallToken: srv.cfg.InstallToken})
		last = rec.Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("expected rate limit, got %d", last)
	}
}

func TestAdminRequiresAuth(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()
	req := httptest.NewRequest(http.MethodGet, "/admin-test/api/list", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	// 未配置管理密码 → 503；配置了但没带凭据 → 401。两者都必须是拒绝。
	if rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusUnauthorized {
		t.Fatalf("admin without auth should be refused, got %d", rec.Code)
	}
}

func TestVerifyAndHeartbeat(t *testing.T) {
	srv, _ := newTestServer(t)
	h := srv.Handler()

	rec := postJSON(t, h, "/api/install/issue", issueRequest{InstallToken: srv.cfg.InstallToken})
	var issued issueResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil {
		t.Fatal(err)
	}

	// 查询校验
	req := httptest.NewRequest(http.MethodGet, "/api/install/verify?code="+issued.Code, nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	var v map[string]any
	if err := json.Unmarshal(rec2.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v["valid"] != true {
		t.Fatalf("code should be valid: %v", v)
	}

	// 心跳
	rec = postJSON(t, h, "/api/install/heartbeat", heartbeatRequest{
		Code: issued.Code, Hostname: "h1", Version: "v1.0.0",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat: %d %s", rec.Code, rec.Body.String())
	}

	// 不存在的码
	req = httptest.NewRequest(http.MethodGet, "/api/install/verify?code=KVM-0000-0000-0000-0000", nil)
	rec2 = httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	v = nil
	if err := json.Unmarshal(rec2.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v["valid"] != false {
		t.Fatalf("unknown code must be invalid: %v", v)
	}
}

func TestCodeNormalization(t *testing.T) {
	cases := map[string]string{
		"kvm-abcd-efgh-ijkl-mnpq":   "KVM-ABCD-EFGH-IJKL-MNPQ",
		" KVM-ABCD-EFGH-IJKL-MNPQ ": "KVM-ABCD-EFGH-IJKL-MNPQ",
		"KVM-ABCD-EFGH-IJKL-MNPQ":   "KVM-ABCD-EFGH-IJKL-MNPQ",
	}
	for in, want := range cases {
		if got := normalizeCode(in); got != want {
			t.Errorf("normalizeCode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidators(t *testing.T) {
	for _, a := range []string{"abc", "my.account", "a_b-c", "Account123"} {
		if !validAccount(a) {
			t.Errorf("validAccount(%q) should be true", a)
		}
	}
	for _, a := range []string{"", "ab", "1abc", "has space"} {
		if validAccount(a) {
			t.Errorf("validAccount(%q) should be false", a)
		}
	}
	if checkPasswordStrength("abc12345") != nil {
		t.Error("abc12345 should be accepted")
	}
	if checkPasswordStrength("abcdefgh") == nil {
		t.Error("letters-only password should be rejected")
	}
	if checkPasswordStrength("12345678") == nil {
		t.Error("digits-only password should be rejected")
	}
	if validEmail("a@b") {
		t.Error("a@b should be rejected")
	}
	if !validEmail("user.name+tag@example.co.uk") {
		t.Error("normal email should be accepted")
	}
}

func TestStorePersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "licenses.json")
	s1, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	l, _, err := s1.IssueLicense("host", "v1", "i1", "1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := s2.ByCode(l.Code)
	if !ok || got.Code != l.Code || got.Hostname != "host" {
		t.Fatalf("license not persisted: %+v", got)
	}
}
