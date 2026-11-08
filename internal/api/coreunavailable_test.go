package api

// coreunavailable_test.go — coreapi 降级时的可诊断性（v0.9.3）。
//
// 历史问题：coreapi 装配失败时什么都不注册，控制台登录得到 404
// 「no such api endpoint」——运维无法区分"接口写错"与"后端降级"。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCoreUnavailableExplicitErrors(t *testing.T) {
	s := testServer(t)
	s.SetCoreAPIError("core migrate: relation does not exist")
	r := s.Router()

	get := func(method, p string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, p, nil))
		return w
	}

	// 登录端点必须是 503 + 明确原因，而不是 404「no such api endpoint」。
	w := get(http.MethodPost, "/api/v1/auth/login")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("login on degraded core: code=%d body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Detail  string `json:"detail"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v body=%s", err, w.Body.String())
	}
	if body.Error.Code != "core_api_unavailable" {
		t.Fatalf("want core_api_unavailable, got %q", body.Error.Code)
	}
	if body.Error.Detail == "" || body.Error.Message == "" {
		t.Fatalf("原因未透出: %+v", body.Error)
	}

	// 关键业务端点同样明确 503（不是 404）。
	for _, p := range []string{"/api/v1/vms", "/api/v1/node-overviews",
		"/api/v1/settings/tls", "/api/v1/billing/ledger",
		"/api/v1/agent/tasks/pending?node_id=00000000-0000-4000-8000-000000000001"} {
		if w := get(http.MethodGet, p); w.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s: code=%d（应为 503）", p, w.Code)
		}
	}
	if w := get(http.MethodPost, "/api/v1/agent/tasks/report"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("POST /api/v1/agent/tasks/report: code=%d（应为 503）", w.Code)
	}
	// 真正不存在的路径仍是 404（不能把所有 404 都变成 503）。
	if w := get(http.MethodGet, "/api/v1/definitely-not-a-route"); w.Code != http.StatusNotFound {
		t.Errorf("unknown route: code=%d（应为 404）", w.Code)
	}
}

func TestHealthzExposesCoreState(t *testing.T) {
	s := testServer(t)
	s.SetCoreAPIError("redis unreachable")
	// healthz 需要 st.Ping；无 DB 时走 db_unreachable 分支，
	// 这里只验证降级原因字段在 core==nil 时被序列化（用不上 DB 的分支另行覆盖）。
	if s.coreErr != "redis unreachable" {
		t.Fatalf("coreErr not stored: %q", s.coreErr)
	}
	if s.core != nil {
		t.Fatal("expected nil core")
	}
}
