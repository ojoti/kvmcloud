package coreapi

// apikeys_test.go — 对接密钥纯逻辑回归（不触真库）。

import (
	"context"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

// base64RawURLDecode base64url（无 padding）解码。
func base64RawURLDecode(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(s)
}

// TestGenerateAPIKeyShape 256 bit 密钥：前缀、长度、解码后 32 字节、摘要 32 字节。
func TestGenerateAPIKeyShape(t *testing.T) {
	plain, digest, err := generateAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plain, apiKeyPrefix) {
		t.Fatalf("missing prefix: %s", plain)
	}
	if !IsAPIKey(plain) {
		t.Fatalf("IsAPIKey rejected generated key (len=%d)", len(plain))
	}
	body := strings.TrimPrefix(plain, apiKeyPrefix)
	raw, err := base64RawURLDecode(body)
	if err != nil {
		t.Fatalf("key body not base64url: %v", err)
	}
	if len(raw) != apiKeyBytes {
		t.Fatalf("want %d bytes (256 bit), got %d", apiKeyBytes, len(raw))
	}
	if len(digest) != 32 {
		t.Fatalf("want 32-byte sha256 digest, got %d", len(digest))
	}
	if got := hex.EncodeToString(apiKeyDigest(plain)); got != hex.EncodeToString(digest) {
		t.Fatal("digest mismatch")
	}
}

// TestIsAPIKeyDiscriminates 与其他 token 形状区分（会话 64 hex / 静态令牌 48 字符）。
func TestIsAPIKeyDiscriminates(t *testing.T) {
	plain, _, _ := generateAPIKey()
	if !IsAPIKey(plain) {
		t.Fatal("valid key rejected")
	}
	cases := []string{
		strings.Repeat("a", 64),         // 会话 token（hex）
		strings.Repeat("Z", 48),         // 静态令牌（安装器生成 48 字符）
		"kc_" + strings.Repeat("a", 42), // 长度差一
		"kc_" + strings.Repeat("a", 44), // 长度多一
		"bc_" + strings.Repeat("a", 43), // 前缀不对
		"",                              // 空
	}
	for _, c := range cases {
		if IsAPIKey(c) {
			t.Fatalf("should reject: %q", c)
		}
	}
}

// TestAPIKeyScopesWhitelist 管理类 scope 不允许签发给对接密钥。
func TestAPIKeyScopesWhitelist(t *testing.T) {
	for _, forbidden := range []string{"settings:write", "settings:read",
		"nodes:enroll", "bandwidth:priority:high", "billing:topup", "vms:delete"} {
		if apiKeyScopesAllowed[forbidden] {
			t.Fatalf("scope %q must not be grantable to API keys", forbidden)
		}
	}
	// 默认集合必须全部在白名单内。
	for _, s := range apiKeyScopesDefault {
		if !apiKeyScopesAllowed[s] {
			t.Fatalf("default scope %q not in whitelist", s)
		}
		if strings.HasSuffix(s, ":write") && s != "billing:write" {
			t.Fatalf("default set must be read-only, got %q", s)
		}
	}
}

// TestGenerateAPIKeyUniqueness 两次生成不重复。
func TestGenerateAPIKeyUniqueness(t *testing.T) {
	a, _, _ := generateAPIKey()
	b, _, _ := generateAPIKey()
	if a == b {
		t.Fatal("key collision")
	}
}

func TestResolveAPIKeyRequiresTenantMembership(t *testing.T) {
	plain, _, err := generateAPIKey()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		membership bool
		wantAuth   bool
	}{
		{name: "active membership", membership: true, wantAuth: true},
		{name: "membership removed", membership: false, wantAuth: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := []sqlStep{
				{query: true, contains: "FROM kvmcloud_core.api_keys k", rows: [][]driver.Value{{
					testTenant.String(), testActor.String(), []byte("{vms:read}"), "admin", nil,
				}}},
				{query: false, contains: "set_config('app.principal_id'"},
				{query: true, contains: "FROM kvmcloud_core.tenant_memberships"},
			}
			if tc.membership {
				steps[2].rows = [][]driver.Value{{int64(1)}}
				steps = append(steps, sqlStep{contains: "UPDATE kvmcloud_core.api_keys SET last_used_at"})
			}
			api, _, _ := testAPI(t, steps)
			got, ok := ResolveAPIKey(context.Background(), api.DB, plain)
			if ok != tc.wantAuth {
				t.Fatalf("ResolveAPIKey ok = %v, want %v", ok, tc.wantAuth)
			}
			if ok && (got.TenantID != testTenant || !got.Scopes["vms:read"]) {
				t.Fatalf("unexpected authenticated principal: %+v", got)
			}
		})
	}
}
