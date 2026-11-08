package auth

import (
	"errors"
	"testing"
	"time"
)

func TestSingleUseJoinTokenBindsRegistrationAndEnrollment(t *testing.T) {
	v := NewValidator(&JoinTokenConfig{Token: "secret", SingleUse: true})
	if err := v.ValidateRegistration("secret", "node-01"); err != nil {
		t.Fatal(err)
	}
	if err := v.ValidateEnrollment("secret", "node-01"); err != nil {
		t.Fatalf("registered node should enroll: %v", err)
	}
	if err := v.ValidateRegistration("secret", "node-01"); err != nil {
		t.Fatalf("same node restart should remain valid: %v", err)
	}
	if err := v.ValidateEnrollment("secret", "node-02"); !errors.Is(err, ErrSingleUse) {
		t.Fatalf("another node enrollment should fail with ErrSingleUse, got %v", err)
	}
	if err := v.ValidateRegistration("secret", "node-02"); !errors.Is(err, ErrSingleUse) {
		t.Fatalf("another node registration should fail with ErrSingleUse, got %v", err)
	}
}

func TestJoinTokenExpirationAppliesToEnrollment(t *testing.T) {
	expired := time.Now().Add(-time.Minute)
	v := NewValidator(&JoinTokenConfig{Token: "secret", ExpiresAt: &expired})
	if err := v.ValidateRegistration("secret", "node-01"); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired registration should fail, got %v", err)
	}
	if err := v.ValidateEnrollment("secret", "node-01"); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired enrollment should fail, got %v", err)
	}
}

func TestLoadFromEnvRejectsInvalidJoinTokenTTL(t *testing.T) {
	t.Setenv("CONTROL_JOIN_TOKEN", "secret")
	for _, value := range []string{"invalid", "0", "-1", "9223372036854775807"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("CONTROL_JOIN_TOKEN_TTL_HOURS", value)
			if _, err := LoadFromEnv(); err == nil {
				t.Fatalf("TTL %q must be rejected", value)
			}
		})
	}
	t.Run("valid positive", func(t *testing.T) {
		t.Setenv("CONTROL_JOIN_TOKEN_TTL_HOURS", "24")
		cfg, err := LoadFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ExpiresAt == nil || cfg.ExpiresAt.Before(time.Now().Add(23*time.Hour)) ||
			cfg.ExpiresAt.After(time.Now().Add(25*time.Hour)) {
			t.Fatalf("unexpected expiry for valid TTL: %v", cfg.ExpiresAt)
		}
	})
}
