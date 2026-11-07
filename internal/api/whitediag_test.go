package api

// whitediag_test.go — 白屏根因的端到端诊断（v0.9.2）。
// 完整复现浏览器行为：请求 /kc-xxx/ 拿到 index.html，
// 解析其中的相对资源路径，再按浏览器规则拼接成绝对 URL 请求，
// 断言返回的是 JS/CSS 而不是 HTML（HTML → 模块脚本 MIME 不符 → 白屏）。

import (
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestWhiteScreenRelativeAssets(t *testing.T) {
	if _, err := os.Stat(webDistProbe()); err != nil {
		t.Skip("web/dist 未构建（make frontend 后再跑）")
	}
	s := testServer(t)
	s.SetUIPrefix("/kc-8cbc1611")
	r := s.Router()

	get := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		return w
	}

	// 1) 用户访问入口（带尾斜杠）→ index.html
	entry := "/kc-8cbc1611/"
	idx := get(entry)
	if idx.Code != http.StatusOK {
		t.Fatalf("entry %s: code=%d", entry, idx.Code)
	}
	if !strings.Contains(idx.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("entry content-type: %s", idx.Header().Get("Content-Type"))
	}

	// 2) 按浏览器规则解析 index.html 中的相对引用
	//    <script type="module" src="./assets/x.js"> → /kc-8cbc1611/assets/x.js
	re := regexp.MustCompile(`(?:src|href)="\./([^"]+)"`)
	refs := re.FindAllStringSubmatch(idx.Body.String(), -1)
	if len(refs) == 0 {
		t.Fatal("index.html 没有相对资源引用（base 配置变了？）")
	}
	for _, m := range refs {
		assetPath := entry + m[1] // 浏览器把 ./x 解析为 <当前目录>/x
		w := get(assetPath)
		ct := w.Header().Get("Content-Type")
		if w.Code != http.StatusOK {
			t.Errorf("资源 %s 返回 %d（应为 200）", assetPath, w.Code)
			continue
		}
		if strings.Contains(ct, "text/html") {
			t.Errorf("资源 %s 返回 HTML（ct=%s）→ 浏览器模块脚本被拒 → 白屏",
				assetPath, ct)
		}
		if strings.HasSuffix(m[1], ".js") && !strings.Contains(ct, "javascript") {
			t.Errorf("JS 资源 %s 的 Content-Type=%q（应为 javascript）", assetPath, ct)
		}
		if strings.HasSuffix(m[1], ".css") && !strings.Contains(ct, "css") {
			t.Errorf("CSS 资源 %s 的 Content-Type=%q（应为 css）", assetPath, ct)
		}
		t.Logf("OK %s → %d (ct=%s, %d bytes)", assetPath, w.Code, ct, w.Body.Len())
	}

	// 3) 不带尾斜杠也必须能用（301 到带斜杠，浏览器跟随）
	noSlash := get("/kc-8cbc1611")
	if noSlash.Code != http.StatusMovedPermanently {
		t.Fatalf("无尾斜杠入口应 301，got %d", noSlash.Code)
	}
	if loc := noSlash.Header().Get("Location"); loc != "/kc-8cbc1611/" {
		t.Fatalf("重定向目标错误: %q", loc)
	}

	// 4) 直接根路径资源（前端绝对路径引用场景）仍可用
	for _, m := range refs {
		w := get("/" + m[1])
		if w.Code != http.StatusOK {
			t.Errorf("根路径资源 /%s 返回 %d", m[1], w.Code)
		}
	}
}

// TestWhiteScreenNoPrefix 无隐身前缀时同样不能白屏。
func TestWhiteScreenNoPrefix(t *testing.T) {
	if _, err := os.Stat(webDistProbe()); err != nil {
		t.Skip("web/dist 未构建")
	}
	s := testServer(t)
	r := s.Router()
	get := func(p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		return w
	}
	idx := get("/")
	re := regexp.MustCompile(`(?:src|href)="\./([^"]+)"`)
	for _, m := range re.FindAllStringSubmatch(idx.Body.String(), -1) {
		w := get("/" + m[1])
		if w.Code != http.StatusOK || strings.Contains(w.Header().Get("Content-Type"), "text/html") {
			t.Errorf("资源 /%s: code=%d ct=%s", m[1], w.Code, w.Header().Get("Content-Type"))
		}
	}
}
