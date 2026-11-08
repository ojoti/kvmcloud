package coreapi

// billing_test.go — 财务对接 API 的参数解析与游标逻辑（v0.9.0，不触真库）。

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func newQueryCtx(query string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/api/v1/billing/ledger?"+query, nil)
	return c
}

func TestTopupWalletRequiresDedicatedScope(t *testing.T) {
	api, _, _ := testAPI(t, nil, "billing:write")
	w := requestAPI(api, "POST", "/api/v1/billing/wallets/USD/topups",
		`{"amount_minor":100,"external_ref":"offline-receipt-1"}`,
		"11111111-2222-4333-8444-555555555555")
	if w.Code != 403 || !strings.Contains(w.Body.String(), `"code":"forbidden"`) {
		t.Fatalf("billing:write alone must be rejected by scope authorization, got %d: %s", w.Code, w.Body.String())
	}
}

// TestParseTimeWindow 默认窗口 / 显式窗口 / 非法格式 / 跨度上限 / 顺序校验。
func TestParseTimeWindow(t *testing.T) {
	// 默认近 30 天
	from, to, ok := parseTimeWindow(newQueryCtx(""), 30)
	if !ok || !to.After(from) {
		t.Fatalf("default window invalid: %v %v", from, to)
	}
	if d := to.Sub(from); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("default span unexpected: %v", d)
	}
	// 显式窗口
	from, to, ok = parseTimeWindow(newQueryCtx(
		"from=2026-01-01T00:00:00Z&to=2026-01-31T23:59:59Z"), 30)
	if !ok || from.Year() != 2026 || from.Month() != 1 || to.Day() != 31 {
		t.Fatalf("explicit window wrong: %v %v", from, to)
	}
	// 非法格式
	if _, _, ok := parseTimeWindow(newQueryCtx("from=2026-01-01"), 30); ok {
		t.Fatal("non-RFC3339 must fail")
	}
	// from > to
	if _, _, ok := parseTimeWindow(newQueryCtx(
		"from=2026-02-01T00:00:00Z&to=2026-01-01T00:00:00Z"), 30); ok {
		t.Fatal("from>to must fail")
	}
	// 跨度超 366 天
	if _, _, ok := parseTimeWindow(newQueryCtx(
		"from=2020-01-01T00:00:00Z&to=2026-01-01T00:00:00Z"), 30); ok {
		t.Fatal("span > 366d must fail")
	}
}

// TestParseCursor 游标编解码往返。
func TestParseCursor(t *testing.T) {
	// 空游标合法（首页）
	if _, _, ok := parseCursor(""); !ok {
		t.Fatal("empty cursor must be valid")
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	id := "11111111-1111-4111-8111-111111111111"
	cur := cursorOf(now, id)
	gotT, gotID, ok := parseCursor(cur)
	if !ok || gotID != id || !gotT.Equal(now) {
		t.Fatalf("roundtrip failed: %v %q ok=%v", gotT, gotID, ok)
	}
	// 非法：缺分隔符 / 时间坏 / id 非 uuid
	for _, bad := range []string{"nonsense", "badtime|" + id, cur + "|extra", now.Format(time.RFC3339) + "|not-uuid"} {
		if _, _, ok := parseCursor(bad); ok {
			t.Errorf("should reject cursor %q", bad)
		}
	}
}

// TestListLimit limit 解析与上限。
func TestListLimit(t *testing.T) {
	if n, ok := listLimit(newQueryCtx(""), 50); !ok || n != 50 {
		t.Fatalf("default limit wrong: %d ok=%v", n, ok)
	}
	if n, ok := listLimit(newQueryCtx("limit=200"), 50); !ok || n != 200 {
		t.Fatalf("explicit limit wrong: %d", n)
	}
	// 超上限 / 非法 / 零
	for _, bad := range []string{"limit=201", "limit=0", "limit=abc", "limit=-5"} {
		if _, ok := listLimit(newQueryCtx(bad), 50); ok {
			t.Errorf("should reject %q", bad)
		}
	}
}

// TestBoolStr 平台标志序列化（RLS 策略按字符串 'true' 判定）。
func TestBoolStr(t *testing.T) {
	if boolStr(true) != "true" || boolStr(false) != "false" {
		t.Fatal("platform_read flag serialization wrong")
	}
}

// TestNormalizeValue 驱动 []byte → string（JSON 可序列化）。
func TestNormalizeValue(t *testing.T) {
	if got := normalizeValue([]byte("abc")); got != "abc" {
		t.Fatalf("[]byte not normalized: %v", got)
	}
	if got := normalizeValue(int64(7)); got != int64(7) {
		t.Fatalf("non-byte value changed: %v", got)
	}
}
