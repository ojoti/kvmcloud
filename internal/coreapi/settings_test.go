package coreapi

// settings_test.go — settings/tls 鉴权链路回归。
// scripted driver 只接受事务内语句，而 settingGet 无事务 —— GET 的 DB 分支
// 用 sqlmock 风格不可行，这里聚焦鉴权矩阵（scope/tenant），DB 分支由线上验证。

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestGetTLSSettingsNoScope 缺 settings:read → 403（fail-closed）。
func TestGetTLSSettingsNoScope(t *testing.T) {
	a, _, _ := testAPI(t, nil, "vms:read")
	rec := requestAPI(a, "GET", "/api/v1/settings/tls", "", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestPutTLSSettingsAuthMatrix PUT 的 scope/tenant 判定先于 body 解析。
func TestPutTLSSettingsAuthMatrix(t *testing.T) {
	a, _, _ := testAPI(t, nil, "settings:read")
	rec := requestAPI(a, "PUT", "/api/v1/settings/tls", `{"domain":"a.b.com"}`, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("缺 settings:write 应 403，got %d", rec.Code)
	}
}

// TestIdentityNilTenantPrincipal scope 有但 TenantID 为 Nil → principal() 403。
// 线上 403 的候选根因之一：authenticate 返回了空 TenantID。
func TestIdentityNilTenantPrincipal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := sql.OpenDB(scriptConnector{&sqlScript{t: t}})
	defer db.Close()
	api, err := New(db, db, &memoryRedis{items: map[string]string{}},
		func(context.Context, *http.Request) (Principal, error) {
			return Principal{ID: testActor, Scopes: map[string]bool{"settings:read": true}}, nil
		}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	api.PrincipalStatusFn = nil // 测试桩：不做主体状态 DB 查询
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/settings/tls", nil)
	api.Router().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Nil tenant 应 403，got %d", rec.Code)
	}
}
