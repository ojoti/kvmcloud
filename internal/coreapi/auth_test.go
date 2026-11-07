package coreapi

// auth_test.go — 登录体系包级逻辑回归（不触真库；Redis 用 fakeCache 模拟）。
// Login/verifyPassword 的 DB 路径由实机端到端覆盖（scripted driver 不支持
// BEGIN 内 set_config 的多步会话语义）。

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/kvm-cloud/platform/internal/coredb"
)

// fakeCache 最小 Redis 语义：Get/SetNX + 四个 Lua 脚本的确定性模拟。
type fakeCache struct {
	items  map[string]string
	touch  map[string]int // touch 次数（滑动续期断言）
	fails  map[string]int // 登录失败计数
	epochs map[string]int64
}

func newFakeCache() *fakeCache {
	return &fakeCache{items: map[string]string{}, touch: map[string]int{},
		fails: map[string]int{}, epochs: map[string]int64{}}
}

func (f *fakeCache) Get(_ context.Context, key string) (string, error) {
	if v, ok := f.items[key]; ok {
		return v, nil
	}
	if v, ok := f.epochs[key]; ok {
		return itoa64(v), nil
	}
	if v, ok := f.fails[key]; ok {
		return itoa64(int64(v)), nil
	}
	return "", ErrCacheMiss
}

func (f *fakeCache) SetNX(_ context.Context, key, value string, _ time.Duration) (bool, error) {
	if _, exists := f.items[key]; exists {
		return false, nil
	}
	f.items[key] = value
	return true, nil
}

func (f *fakeCache) Eval(_ context.Context, script string, keys []string, args ...any) (any, error) {
	switch {
	case script == luaSessionTouch:
		f.touch[keys[0]]++
	case script == luaSessionDel:
		delete(f.items, keys[0])
	case strings.Contains(script, "INCR") && strings.Contains(script, "EXPIRE") &&
		len(args) == 1 && args[0].(int) == int(loginLockWindow.Seconds()):
		// 登录失败计数（luaLoginFail）。
		f.fails[keys[0]]++
		return int64(f.fails[keys[0]]), nil
	case strings.Contains(script, "INCR"):
		// 纪元自增（bumpEpochLua）。
		f.epochs[keys[0]]++
		return f.epochs[keys[0]], nil
	}
	return nil, nil
}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestHashPassword bcrypt 往返 + 错误密码拒绝 + cost 生效。
func TestHashPassword(t *testing.T) {
	h, err := hashPassword("s3cret-pass")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$2a$12$") {
		t.Fatalf("want bcrypt cost 12 prefix, got %q", h[:10])
	}
	if err := bcryptCompare(h, "s3cret-pass"); err != nil {
		t.Fatalf("correct password rejected: %v", err)
	}
	if bcryptCompare(h, "wrong") == nil {
		t.Fatal("wrong password accepted")
	}
}

// TestResolveSessionLifecycle 签发 → 还原 → 续期 → 纪元踢出。
func TestResolveSessionLifecycle(t *testing.T) {
	cache := newFakeCache()
	ctx := context.Background()
	p := Principal{ID: uuid.New(), TenantID: uuid.MustParse(coredb.PlatformTenantID),
		Username: "admin", Role: "owner", Scopes: map[string]bool{"vms:read": true, "settings:write": true}}

	// 签发（复用 issueSession 的存储形状；直接构造以绕开 DB）。
	token := strings.Repeat("a", 64)
	if ok, err := cache.SetNX(ctx, sessionKey(token), mustJSON(sessionClaims{
		PrincipalID: p.ID.String(), TenantID: p.TenantID.String(),
		Username: p.Username, Role: p.Role,
		Scopes: sortedScopes(p.Scopes), Epoch: 0,
		ScopesVersion: roleScopesVersion,
	}), sessionTTL); !ok || err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// 还原 + scope 保持。
	got, ok := ResolveSession(ctx, cache, token)
	if !ok || got.Username != "admin" || got.Role != "owner" || !got.Scopes["settings:write"] {
		t.Fatalf("resolve failed: %+v ok=%v", got, ok)
	}
	// 滑动续期发生过。
	if cache.touch[sessionKey(token)] == 0 {
		t.Fatal("session touch (sliding renewal) not executed")
	}

	// 纪元推进（模拟改密）→ 会话失效并被清理。
	cache.epochs[epochKey(p.ID.String())] = 1
	if _, ok := ResolveSession(ctx, cache, token); ok {
		t.Fatal("session survived epoch bump")
	}
	if _, exists := cache.items[sessionKey(token)]; exists {
		t.Fatal("stale session not cleaned")
	}
}

// TestResolveSessionGarbage 损坏 JSON → 失效。
func TestResolveSessionGarbage(t *testing.T) {
	cache := newFakeCache()
	token := strings.Repeat("b", 64)
	cache.items[sessionKey(token)] = "{not-json"
	if _, ok := ResolveSession(context.Background(), cache, token); ok {
		t.Fatal("garbage session accepted")
	}
}

// TestRoleScopes 角色 → scope 映射：owner 全量含 settings:write，viewer 只读。
// v0.9.6（H-09）：平台级 scope 只授予平台租户主体。
func TestRoleScopes(t *testing.T) {
	platformTenant := coredb.PlatformTenantID
	owner := roleScopes("owner", platformTenant)
	if !containsStr(owner, "settings:write") || !containsStr(owner, "vms:write") {
		t.Fatalf("owner missing write scopes: %v", owner)
	}
	// 平台租户 owner：附加平台级 scope
	for _, s := range platformOnlyScopes {
		if !containsStr(owner, s) {
			t.Fatalf("平台租户 owner 缺平台级 scope %s: %v", s, owner)
		}
	}
	// 非平台租户 owner：不得持有平台级 scope（租户管理员≠平台管理员）
	tenantOwner := roleScopes("owner", "99999999-9999-4999-8999-999999999999")
	for _, s := range platformOnlyScopes {
		if containsStr(tenantOwner, s) {
			t.Fatalf("非平台租户 owner 不应持有 %s: %v", s, tenantOwner)
		}
	}
	viewer := roleScopes("viewer", platformTenant)
	for _, s := range viewer {
		if strings.HasSuffix(s, ":write") || s == "settings:write" {
			t.Fatalf("viewer must be read-only, got %v", viewer)
		}
	}
	if roleScopes("unknown", platformTenant) != nil {
		t.Fatal("unknown role must map to no scopes")
	}
}

// TestSortedScopes 稳定排序。
func TestSortedScopes(t *testing.T) {
	got := sortedScopes(map[string]bool{"b": true, "a": true, "c": false, "aa": true})
	want := []string{"a", "aa", "b"}
	if len(got) != len(want) {
		t.Fatalf("len mismatch: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order mismatch: got %v want %v", got, want)
		}
	}
}

// TestLoginFailKeyShape 失败键与用户名大小写无关（登录侧已统一小写，此处锁形状）。
func TestLoginFailKeyShape(t *testing.T) {
	k1, k2 := loginFailKey("Admin"), loginFailKey("admin")
	if k1 != k2 {
		t.Fatal("fail key must be case-insensitive")
	}
	if !strings.HasPrefix(k1, "kvmcloud:login-fail:v1:") {
		t.Fatalf("unexpected key shape: %s", k1)
	}
}

// TestLoginAcceptsIdempotencyKeyHeader 登录必须容忍客户端带的 Idempotency-Key。
//
// 回归背景：前端 api.js 对所有写请求统一附加幂等键，而 Login 曾对该头直接
// 返回 400 secret_replay_not_supported —— 浏览器登录被自家客户端打死，
// 且这个错误码对用户完全不可读（用户只看到"登录失败：secret_replay_not_supported"）。
// 登录不参与幂等缓存（会话 token 每次现签），忽略该头即可满足安全意图。
func TestLoginAcceptsIdempotencyKeyHeader(t *testing.T) {
	// 用户名/密码为空 → 走到 422 invalid_credentials。
	// 若幂等键仍被拒绝，会先返回 400 secret_replay_not_supported。
	api, _, _ := testAPI(t, nil)

	w := requestAPI(api, http.MethodPost, "/api/v1/auth/login",
		`{"username":"","password":""}`, "11111111-2222-4333-8444-555555555555")
	if w.Code == http.StatusBadRequest && strings.Contains(w.Body.String(), "secret_replay_not_supported") {
		t.Fatalf("登录仍拒绝 Idempotency-Key（前端登录会被打死）: %s", w.Body.String())
	}
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("空凭据应返回 422 invalid_credentials，得到 %d: %s", w.Code, w.Body.String())
	}
}

// TestGenerateInstallTokenAcceptsIdempotencyKeyHeader 签发安装令牌同样容忍幂等键。
func TestGenerateInstallTokenAcceptsIdempotencyKeyHeader(t *testing.T) {
	api, _, _ := testAPI(t, nil, "nodes:enroll")

	w := requestAPI(api, http.MethodPost, "/api/v1/nodes/install-token",
		`{"cluster_id":"00000000-0000-0000-0000-000000000000"}`, "11111111-2222-4333-8444-555555555555")
	if w.Code == http.StatusBadRequest && strings.Contains(w.Body.String(), "secret_replay_not_supported") {
		t.Fatalf("签发安装令牌仍拒绝 Idempotency-Key: %s", w.Body.String())
	}
	// ClusterID 为 Nil → 422 invalid_enrollment（证明已越过幂等键检查）。
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("空 cluster_id 应返回 422 invalid_enrollment，得到 %d: %s", w.Code, w.Body.String())
	}
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// bcryptCompare 包装（测试内避免直接 import bcrypt 两处）。
func bcryptCompare(hash, plain string) error {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain))
}
