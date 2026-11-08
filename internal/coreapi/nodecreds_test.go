package coreapi

// nodecreds_test.go — 节点凭据（v0.9.6，C-02）回归。
//
// enroll：JOIN_TOKEN 换 per-node secret（明文仅签发时返回，库中只存哈希）。
// 校验：未 enroll 与无效凭据均拒绝；enroll 令牌沿用注册侧策略。

import (
	"database/sql/driver"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// TestEnrollRequiresJoinToken 无 token / 错 token 必须 401（token 校验在 SQL 之前）。
func TestEnrollRequiresJoinToken(t *testing.T) {
	api, _, _ := testAPI(t, nil)
	api.JoinTokenValidator = enrollmentValidatorFunc(func(token, hostname string) error {
		if token != "correct-token" || hostname != "node-01" {
			t.Fatalf("unexpected enrollment validation args: %q %q", token, hostname)
		}
		return nil
	})

	// 无 Authorization 头 → 401，且不触发任何 SQL（steps 为空即全部消费）。
	w := requestAPI(api, http.MethodPost, "/api/v1/agent/enroll",
		`{"hostname":"node-01"}`, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401，得到 %d: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "node_id") {
		t.Fatal("拒绝时不应返回凭据")
	}
}

// TestEnrollRejectsUnconfiguredToken 控制面未配置 join token 时 enroll 禁用。
func TestEnrollRejectsUnconfiguredToken(t *testing.T) {
	api, _, _ := testAPI(t, nil)
	w := requestAPI(api, http.MethodPost, "/api/v1/agent/enroll",
		`{"hostname":"node-01"}`, "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("未配置 join token 应 503，得到 %d", w.Code)
	}
}

type enrollmentValidatorFunc func(token, hostname string) error

func (enrollmentValidatorFunc) Configured() bool { return true }

func (f enrollmentValidatorFunc) ValidateEnrollment(token, hostname string) error {
	return f(token, hostname)
}

func TestEnrollUsesSharedValidatorAndRejectsReenrollment(t *testing.T) {
	api, _, _ := testAPI(t, []sqlStep{
		{query: true, contains: "kvmcloud_core.nodes", rows: [][]driver.Value{{testCoreNode.String()}}},
		{contains: "node_secret_hash", affected: 0},
	})
	api.JoinTokenValidator = enrollmentValidatorFunc(func(token, hostname string) error {
		if token != "enroll-token" || hostname != "node-01" {
			t.Fatalf("unexpected args token=%q hostname=%q", token, hostname)
		}
		return nil
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/enroll", strings.NewReader(`{"hostname":"node-01"}`))
	req.Header.Set("Authorization", "Bearer enroll-token")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	api.Router().ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("already-enrolled node must not rotate its credential: status=%d body=%s", w.Code, w.Body.String())
	}
}

// TestVerifyNodeSecretMatrix 哈希比对的判定矩阵。
func TestVerifyNodeSecretMatrix(t *testing.T) {
	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	hash := nodeSecretHash(secret)
	if !verifyNodeSecret(hash, secret) {
		t.Fatal("正确凭据应通过")
	}
	if verifyNodeSecret(hash, secret+"x") {
		t.Fatal("篡改凭据应拒绝")
	}
	if verifyNodeSecret(hash, "") {
		t.Fatal("空凭据应拒绝")
	}
	if verifyNodeSecret("", secret) {
		t.Fatal("空哈希应拒绝")
	}
}

// TestNodeSecretHashShape 摘要必须是 64 位小写 hex（与 enroll 落库形态一致）。
func TestNodeSecretHashShape(t *testing.T) {
	h := nodeSecretHash("anything")
	if len(h) != 64 {
		t.Fatalf("哈希长度 %d，应为 64", len(h))
	}
	for _, ch := range h {
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			t.Fatalf("哈希含非 hex 字符: %q", h)
		}
	}
	if nodeSecretHash("a") == nodeSecretHash("b") {
		t.Fatal("不同输入不应产生相同哈希")
	}
}

// TestConstantTimeBearer Bearer 解析与常数比较的边界。
func TestConstantTimeBearer(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newCtx := func(header string) *gin.Context {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/x", nil)
		if header != "" {
			c.Request.Header.Set("Authorization", header)
		}
		return c
	}
	if !constantTimeBearer(newCtx("Bearer good-token"), "good-token") {
		t.Fatal("正确 token 应通过")
	}
	if constantTimeBearer(newCtx("Bearer bad-token"), "good-token") {
		t.Fatal("错误 token 应拒绝")
	}
	if constantTimeBearer(newCtx("good-token"), "good-token") {
		t.Fatal("缺 Bearer 前缀应拒绝")
	}
	if constantTimeBearer(newCtx(""), "good-token") {
		t.Fatal("空头应拒绝")
	}
}
