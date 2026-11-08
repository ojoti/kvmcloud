package coreapi

// login_ratelimit_test.go — 登录限速与时序侧信道回归（v0.9.6）。
//
// 背景：
//   M-01 用户不存在时直接返回 sql.ErrNoRows，存在用户要跑 bcrypt cost 12
//        （~200-400ms），攻击者可按响应时间枚举账号。
//   M-02 失败计数在"密码校验前"自增且只按用户名 —— 匿名 6 次请求即可让
//        admin 锁定 15 分钟；连正确密码都会被先记一笔失败。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

// TestLoginFailKeysAreNamespaced 账号-IP 维度与 IP 维度必须是不同的键空间。
func TestLoginFailKeysAreNamespaced(t *testing.T) {
	u := loginFailAccountKey("admin", "203.0.113.9")
	i := loginFailIPKey("203.0.113.9")
	if u == i {
		t.Fatal("用户名键与 IP 键不能相同")
	}
	if !strings.HasPrefix(u, "kvmcloud:login-fail-account:v1:") {
		t.Fatalf("账号-IP 键前缀错误: %s", u)
	}
	if !strings.HasPrefix(i, "kvmcloud:login-fail-ip:v1:") {
		t.Fatalf("IP 键前缀错误: %s", i)
	}
	// 用户名键大小写不敏感（登录侧已统一小写）；来源 IP 必须参与键计算。
	if loginFailAccountKey("Admin", "203.0.113.9") != loginFailAccountKey("admin", "203.0.113.9") {
		t.Fatal("账号-IP 键应对用户名大小写不敏感")
	}
	if loginFailAccountKey("admin", "203.0.113.10") == u {
		t.Fatal("不同来源 IP 必须使用不同账号-IP 键")
	}
}

func TestClientIPIgnoresUntrustedForwardedHeaders(t *testing.T) {
	request := httptest.NewRequest("POST", "/api/v1/auth/login", nil)
	request.RemoteAddr = "192.0.2.10:45678"
	request.Header.Set("X-Forwarded-For", "198.51.100.99")
	if got := clientIP(&gin.Context{Request: request}); got != "192.0.2.10" {
		t.Fatalf("clientIP = %q, want TCP peer address", got)
	}
}

// TestDummyBcryptHashIsValid 等时用占位哈希必须是合法 bcrypt（否则会立刻返回，
// 达不到"消耗同等 CPU"的目的）。
func TestDummyBcryptHashIsValid(t *testing.T) {
	if _, err := bcrypt.Cost([]byte(dummyBcryptHash)); err != nil {
		t.Fatalf("占位哈希不是合法 bcrypt: %v", err)
	}
	cost, err := bcrypt.Cost([]byte(dummyBcryptHash))
	if err != nil {
		t.Fatal(err)
	}
	if cost != bcryptCost {
		t.Fatalf("占位哈希 cost=%d，应与真实哈希一致 (%d)", cost, bcryptCost)
	}
}

// TestLoginIPThresholdLooserThanAccount IP 维度阈值应比账号-IP 维度宽松，
// 避免同一 NAT 出口的多个合法用户互相误伤。
func TestLoginIPThresholdLooserThanAccount(t *testing.T) {
	if loginIPFailMax <= loginFailMax {
		t.Fatalf("IP 阈值(%d)应大于账号-IP 阈值(%d)", loginIPFailMax, loginFailMax)
	}
}

// TestLoginBlockedReadsBothDimensions 锁定期判定必须同时看两个维度。
func TestLoginBlockedReadsBothDimensions(t *testing.T) {
	api, _, cache := testAPI(t, nil)

	// 同一账号与来源 IP 的失败达阈值 → 拦截
	cache.items[loginFailAccountKey("admin", "203.0.113.9")] = "5"
	if blocked, err := api.loginBlocked(context.Background(), "admin", "203.0.113.9"); err != nil || !blocked {
		t.Fatal("账号-IP 维度达阈值应判定为锁定")
	}
	// 同一 IP 换用户名仍可用，直至 IP 总阈值达标
	if blocked, err := api.loginBlocked(context.Background(), "other", "203.0.113.9"); err != nil || blocked {
		t.Fatal("仅账号-IP 维度达阈值时，其他账号不应被锁")
	}
	// 攻击者换 IP 后，不能仅凭用户名让账号全局锁定。
	if blocked, err := api.loginBlocked(context.Background(), "admin", "203.0.113.10"); err != nil || blocked {
		t.Fatal("账号失败计数不应跨 IP 锁定")
	}
	// IP 维度达阈值 → 拦截任意用户名
	cache.items[loginFailIPKey("203.0.113.9")] = "30"
	if blocked, err := api.loginBlocked(context.Background(), "anyone", "203.0.113.9"); err != nil || !blocked {
		t.Fatal("IP 维度达阈值应拦截任意用户名")
	}
}

// TestLoginBlockedIsReadOnly 锁定检查绝不能自增计数——否则匿名请求
// 每次探活都会累积，最终把管理员锁死。
func TestLoginBlockedIsReadOnly(t *testing.T) {
	api, _, cache := testAPI(t, nil)
	cache.evals = 0
	for i := 0; i < 10; i++ {
		_, _ = api.loginBlocked(context.Background(), "admin", "203.0.113.9")
	}
	if cache.evals != 0 {
		t.Fatalf("loginBlocked 不应触发任何写操作，实际 evals=%d", cache.evals)
	}
}

// TestNoteLoginFailureIncrementsBoth 记失败必须两个维度都自增。
func TestNoteLoginFailureIncrementsBoth(t *testing.T) {
	api, _, cache := testAPI(t, nil)
	if err := api.noteLoginFailure(context.Background(), "admin", "203.0.113.9"); err != nil {
		t.Fatal(err)
	}
	if cache.evals < 2 {
		t.Fatalf("应有两个维度的计数写入，实际 evals=%d", cache.evals)
	}
	// 记一次失败后，账号-IP 维度应至少为 1。
	raw, err := cache.Get(context.Background(), loginFailAccountKey("admin", "203.0.113.9"))
	if err != nil || raw == "" || raw == "0" {
		t.Fatalf("账号-IP 维度未计数: raw=%q err=%v", raw, err)
	}
}

func TestLoginLimiterFailsClosedOnBackendOrStateErrors(t *testing.T) {
	api, script, cache := testAPI(t, nil)
	cache.err = errors.New("redis unavailable")
	blocked, err := api.loginBlocked(context.Background(), "admin", "203.0.113.9")
	if err == nil || blocked {
		t.Fatal("Redis failure must be returned, not treated as an unblocked login")
	}
	if err := api.noteLoginFailure(context.Background(), "admin", "203.0.113.9"); err == nil {
		t.Fatal("failure counter write error must be returned")
	}
	response := requestAPI(api, http.MethodPost, "/api/v1/auth/login", `{"username":"admin","password":"guess"}`, "")
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "login_limiter_unavailable") || script.begins != 0 {
		t.Fatalf("Redis outage should stop login before credential lookup: status=%d body=%s sql_begins=%d",
			response.Code, response.Body.String(), script.begins)
	}

	cache.err = nil
	cache.items[loginFailAccountKey("admin", "203.0.113.9")] = "not-a-counter"
	if _, err := api.loginBlocked(context.Background(), "admin", "203.0.113.9"); err == nil {
		t.Fatal("malformed limiter state must fail closed")
	}
}
