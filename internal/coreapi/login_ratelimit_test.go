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
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestLoginFailKeysAreNamespaced 用户名维度与 IP 维度必须是不同的键空间。
func TestLoginFailKeysAreNamespaced(t *testing.T) {
	u := loginFailKey("admin")
	i := loginFailIPKey("203.0.113.9")
	if u == i {
		t.Fatal("用户名键与 IP 键不能相同")
	}
	if !strings.HasPrefix(u, "kvmcloud:login-fail:v1:") {
		t.Fatalf("用户名键前缀错误: %s", u)
	}
	if !strings.HasPrefix(i, "kvmcloud:login-fail-ip:v1:") {
		t.Fatalf("IP 键前缀错误: %s", i)
	}
	// 用户名键大小写不敏感（登录侧已统一小写）
	if loginFailKey("Admin") != loginFailKey("admin") {
		t.Fatal("用户名键应大小写不敏感")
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

// TestLoginIPThresholdLooserThanUser IP 维度阈值应比用户名维度宽松，
// 避免同一 NAT 出口的多个合法用户互相误伤。
func TestLoginIPThresholdLooserThanUser(t *testing.T) {
	if loginIPFailMax <= loginFailMax {
		t.Fatalf("IP 阈值(%d)应大于用户名阈值(%d)", loginIPFailMax, loginFailMax)
	}
}

// TestLoginBlockedReadsBothDimensions 锁定期判定必须同时看两个维度。
func TestLoginBlockedReadsBothDimensions(t *testing.T) {
	api, _, cache := testAPI(t, nil)

	// 用户名维度达阈值 → 拦截
	cache.items[loginFailKey("admin")] = "5"
	if !api.loginBlocked(context.Background(), "admin", "203.0.113.9") {
		t.Fatal("用户名维度达阈值应判定为锁定")
	}
	// 换用户名后不拦截（IP 维度未达阈值）
	if api.loginBlocked(context.Background(), "other", "203.0.113.9") {
		t.Fatal("仅用户名维度达阈值时，其他账号不应被锁")
	}
	// IP 维度达阈值 → 拦截任意用户名
	cache.items[loginFailIPKey("203.0.113.9")] = "30"
	if !api.loginBlocked(context.Background(), "anyone", "203.0.113.9") {
		t.Fatal("IP 维度达阈值应拦截任意用户名")
	}
}

// TestLoginBlockedIsReadOnly 锁定检查绝不能自增计数——否则匿名请求
// 每次探活都会累积，最终把管理员锁死。
func TestLoginBlockedIsReadOnly(t *testing.T) {
	api, _, cache := testAPI(t, nil)
	cache.evals = 0
	for i := 0; i < 10; i++ {
		_ = api.loginBlocked(context.Background(), "admin", "203.0.113.9")
	}
	if cache.evals != 0 {
		t.Fatalf("loginBlocked 不应触发任何写操作，实际 evals=%d", cache.evals)
	}
}

// TestNoteLoginFailureIncrementsBoth 记失败必须两个维度都自增。
func TestNoteLoginFailureIncrementsBoth(t *testing.T) {
	api, _, cache := testAPI(t, nil)
	api.noteLoginFailure(context.Background(), "admin", "203.0.113.9")
	if cache.evals < 2 {
		t.Fatalf("应有两个维度的计数写入，实际 evals=%d", cache.evals)
	}
	// 记一次失败后，读数应至少为 1（用户名维度）
	raw, err := cache.Get(context.Background(), loginFailKey("admin"))
	if err != nil || raw == "" || raw == "0" {
		t.Fatalf("用户名维度未计数: raw=%q err=%v", raw, err)
	}
}
