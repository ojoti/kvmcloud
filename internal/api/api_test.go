package api

// 内置控制台静态资源（embed）路由测试：不依赖 DB——Server 的 st/mon 仅在
// 业务 handler 中使用，静态文件与 /api 404 路径不触库。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)
	log := newTestLogger()
	return New(nil, nil, log, "test")
}

func TestWebUIServed(t *testing.T) {
	if _, err := os.Stat(webDistProbe()); err != nil {
		t.Skip("web/dist 未构建（make frontend 后再跑）")
	}
	s := testServer(t)
	r := s.Router()

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		r.ServeHTTP(w, req)
		return w
	}

	// index：/ 返回 HTML。
	if w := get("/"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<div id=\"app\">") {
		t.Fatalf("GET /: code=%d body-len=%d", w.Code, w.Body.Len())
	}
	// SPA fallback：任意前端路由都回 index。
	if w := get("/settings"); w.Code != http.StatusOK ||
		!strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("GET /settings: code=%d ct=%s", w.Code, w.Header().Get("Content-Type"))
	}
	// API 未命中 → JSON 404（不是 HTML）。
	w := get("/api/v1/definitely-not-a-route")
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "error") {
		t.Fatalf("GET /api/v1/nope: code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestWebUIHiddenEntry(t *testing.T) {
	if _, err := os.Stat(webDistProbe()); err != nil {
		t.Skip("web/dist 未构建（make frontend 后再跑）")
	}
	s := testServer(t)
	s.SetUIPrefix("/kc-deadbeef")
	r := s.Router()

	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		r.ServeHTTP(w, req)
		return w
	}

	// 隐身：/ 与旧 SPA 路由 → 通用 404（不泄漏面板存在）。
	if w := get("/"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "app") {
		t.Fatalf("GET /: code=%d body=%s", w.Code, w.Body.String())
	}
	if w := get("/settings"); w.Code != http.StatusNotFound {
		t.Fatalf("GET /settings: code=%d", w.Code)
	}
	if w := get("/kc-deadbeef-not-the-entry"); w.Code != http.StatusNotFound {
		t.Fatalf("GET 近似前缀: code=%d", w.Code)
	}
	// 正确前缀（带斜杠）→ 控制台 index；不带斜杠由后面的规范化断言覆盖。
	if w := get("/kc-deadbeef/"); w.Code != http.StatusOK ||
		!strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("GET /kc-deadbeef/: code=%d", w.Code)
	}
	if w := get("/kc-deadbeef/settings"); w.Code != http.StatusOK {
		t.Fatalf("GET /kc-deadbeef/settings: code=%d", w.Code)
	}
	// 带 hash 的静态资源不限前缀（前端绝对路径引用零改动）。
	asset := "/assets/" + webDistAssetName(t)
	if w := get(asset); w.Code != http.StatusOK {
		t.Fatalf("GET %s: code=%d", asset, w.Code)
	}
	// 关键回归（v0.9.2 白屏修复）：带尾斜杠访问入口时，index.html 里的
	// 相对路径 `./assets/...` 会被浏览器解析成 `<prefix>/assets/...`，
	// 后端必须剥前缀后仍能命中静态资源，且必须是 JS 而不是 HTML。
	if w := get("/kc-deadbeef/" + strings.TrimPrefix(asset, "/")); w.Code != http.StatusOK {
		t.Fatalf("GET prefix+asset: code=%d body=%.80s", w.Code, w.Body.String())
	}
	if w := get("/kc-deadbeef/" + strings.TrimPrefix(asset, "/")); strings.Contains(
		w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("prefix+asset 返回了 HTML（会白屏）：ct=%s", w.Header().Get("Content-Type"))
	}
	// 页面内相对资源（assets 之外的根文件）同样要能剥前缀命中。
	if w := get("/kc-deadbeef/index.html"); w.Code != http.StatusOK ||
		!strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("GET prefix+index.html: code=%d", w.Code)
	}
	// 带扩展名但不存在 → 404，绝不回 index.html（防 MIME 错配白屏）。
	if w := get("/kc-deadbeef/assets/nonexistent-xyz.js"); w.Code != http.StatusNotFound {
		t.Fatalf("missing asset must 404, got code=%d ct=%s",
			w.Code, w.Header().Get("Content-Type"))
	}
	if w := get("/assets/nonexistent-xyz.js"); w.Code != http.StatusNotFound {
		t.Fatalf("missing root asset must 404, got code=%d", w.Code)
	}
	// 不带斜杠的入口：301 规范化到带斜杠（目录语义，保证相对资源解析一致）。
	if w := get("/kc-deadbeef"); w.Code != http.StatusMovedPermanently ||
		w.Header().Get("Location") != "/kc-deadbeef/" {
		t.Fatalf("entry without trailing slash: code=%d loc=%s",
			w.Code, w.Header().Get("Location"))
	}
	// 带斜杠 → 正常 index。
	if w := get("/kc-deadbeef/"); w.Code != http.StatusOK ||
		!strings.Contains(w.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("GET /kc-deadbeef/: code=%d", w.Code)
	}
	// API 不受隐身影响。
	if w := get("/api/v1/definitely-not-a-route"); w.Code != http.StatusNotFound ||
		!strings.Contains(w.Body.String(), "error") {
		t.Fatalf("GET /api/...: code=%d body=%s", w.Code, w.Body.String())
	}
	// 非法前缀（含元字符）忽略 → 回到无隐身。
	s2 := testServer(t)
	s2.SetUIPrefix("/../etc")
	if w := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s2.Router().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		return w
	}(); w.Code != http.StatusOK {
		t.Fatalf("非法前缀应被忽略：GET / code=%d", w.Code)
	}
}

// webDistAssetName 从 dist/assets 取首个 js 产物名（hash 文件名，构建后变化）。
func webDistAssetName(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir("../../web/dist/assets")
	if err != nil {
		t.Skip("assets 目录不存在")
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".js") {
			return e.Name()
		}
	}
	t.Skip("assets 无 js 产物")
	return ""
}

// webDistProbe embed 产物探针（相对仓库根；测试 cwd = 包目录）。
func webDistProbe() string { return "../../web/dist/index.html" }
