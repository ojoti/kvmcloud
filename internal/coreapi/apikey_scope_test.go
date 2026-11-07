package coreapi

// apikey_scope_test.go — 对接密钥的 scope 不能超过调用者（v0.9.6，M-03）。
//
// 背景：CreateAPIKey 原先只对照全局白名单 apiKeyScopesAllowed，
// 不检查请求 scope 是否属于调用者自身。于是任何持 settings:write 的主体
// （包括不含 platform:read 的静态 console token）都能铸造更高权限的密钥。

import (
	"net/http"
	"strings"
	"testing"
)

func apiKeyBody(scopes string) string {
	if scopes == "" {
		return `{"name":"ci-probe"}`
	}
	return `{"name":"ci-probe","scopes":` + scopes + `}`
}

// TestCreateAPIKeyRejectsScopeExceedingCaller 请求的 scope 超出调用者权限必须 403。
func TestCreateAPIKeyRejectsScopeExceedingCaller(t *testing.T) {
	// 调用者只有 settings:write，却申请 platform:read
	api, _, _ := testAPI(t, nil, "settings:write")

	w := requestAPI(api, http.MethodPost, "/api/v1/api-keys",
		apiKeyBody(`["platform:read"]`), "aaaaaaaa-1111-4111-8111-111111111111")
	if w.Code != http.StatusForbidden {
		t.Fatalf("越权 scope 应 403，得到 %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "scope_exceeds_caller") {
		t.Fatalf("应给出 scope_exceeds_caller: %s", w.Body.String())
	}
}

// TestCreateAPIKeyAcceptsScopeWithinCaller 调用者自身拥有的 scope 可以签发。
func TestCreateAPIKeyAcceptsScopeWithinCaller(t *testing.T) {
	// 该用例不走到写库即返回（scope 校验在签发之前），只需 2xx 之前的校验通过。
	// 用非法 TTL 触发 422，证明已越过 scope 检查。
	api, _, _ := testAPI(t, nil, "settings:write", "vms:read")

	w := requestAPI(api, http.MethodPost, "/api/v1/api-keys",
		`{"name":"ci-probe","scopes":["vms:read"],"ttl_hours":999999}`,
		"aaaaaaaa-2222-4222-8222-222222222222")
	if w.Code == http.StatusForbidden {
		t.Fatalf("调用者拥有的 scope 不应被拒: %s", w.Body.String())
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("应以 TTL 上限触发 422（证明已越过 scope 校验），得到 %d: %s",
			w.Code, w.Body.String())
	}
}

// TestCreateAPIKeyDefaultScopesFilteredByCaller 默认 scope 集合必须收敛到调用者权限内。
func TestCreateAPIKeyDefaultScopesFilteredByCaller(t *testing.T) {
	// 调用者只有 settings:write；默认集合里的其他 scope 应被过滤掉，
	// 若过滤后为空则 403（此处调用者有 apiKeyScopesDefault 中的某项时可以继续）。
	api, _, _ := testAPI(t, nil, "settings:write")

	w := requestAPI(api, http.MethodPost, "/api/v1/api-keys", apiKeyBody(""),
		"aaaaaaaa-3333-4333-8333-333333333333")
	// 关键：不能因为"默认集合"绕过子集校验而拿到超出调用者的权限。
	if w.Code == http.StatusOK {
		t.Fatalf("调用者缺默认 scope 时不应成功签发: %s", w.Body.String())
	}
}
