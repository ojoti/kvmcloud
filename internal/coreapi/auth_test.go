package coreapi

// auth_test.go — 登录体系包级逻辑回归（不触真库；Redis 用 fakeCache 模拟）。
// Login/verifyPassword 的 DB 路径由实机端到端覆盖（scripted driver 不支持
// BEGIN 内 set_config 的多步会话语义）。

import (
	"context"
	"encoding/json"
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
func TestRoleScopes(t *testing.T) {
	owner := roleScopes("owner")
	if !containsStr(owner, "settings:write") || !containsStr(owner, "vms:write") {
		t.Fatalf("owner missing write scopes: %v", owner)
	}
	viewer := roleScopes("viewer")
	for _, s := range viewer {
		if strings.HasSuffix(s, ":write") || s == "settings:write" {
			t.Fatalf("viewer must be read-only, got %v", viewer)
		}
	}
	if roleScopes("unknown") != nil {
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
