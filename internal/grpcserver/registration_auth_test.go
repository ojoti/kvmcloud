package grpcserver

import (
	"context"
	"errors"
	"testing"

	"github.com/kvm-cloud/platform/internal/auth"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type nodeCredValidatorFunc func(context.Context, string, string, string) error

func (f nodeCredValidatorFunc) ValidateNodeCredentialByHostname(ctx context.Context,
	hostname, idHeader, secret string) error {
	return f(ctx, hostname, idHeader, secret)
}

func TestAuthorizeRegistrationRequiresPerNodeSecretForExistingNode(t *testing.T) {
	shared := auth.NewValidator(&auth.JoinTokenConfig{Token: "shared-token"})
	s := &Server{joinAuth: shared}
	if err := s.authorizeRegistration(context.Background(), "node-01", "shared-token", true); status.Code(err) != codes.Unavailable {
		t.Fatalf("existing node without credential validator: code = %v, want Unavailable", status.Code(err))
	}

	var gotHost, gotToken string
	s.credAuth = nodeCredValidatorFunc(func(_ context.Context, hostname, idHeader, secret string) error {
		gotHost, gotToken = hostname, secret
		if idHeader != "" {
			t.Fatalf("registration unexpectedly supplied node ID header %q", idHeader)
		}
		if secret != "node-secret" {
			return errors.New("bad node secret")
		}
		return nil
	})
	if err := s.authorizeRegistration(context.Background(), "node-01", "shared-token", true); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("shared token for existing node: code = %v, want PermissionDenied", status.Code(err))
	}
	if err := s.authorizeRegistration(context.Background(), "node-01", "node-secret", true); err != nil {
		t.Fatalf("per-node secret for existing node: %v", err)
	}
	if gotHost != "node-01" || gotToken != "node-secret" {
		t.Fatalf("credential validator received host=%q token=%q", gotHost, gotToken)
	}
}

func TestAuthorizeRegistrationAllowsSharedTokenOnlyForNewNode(t *testing.T) {
	s := &Server{joinAuth: auth.NewValidator(&auth.JoinTokenConfig{Token: "shared-token"})}
	if err := s.authorizeRegistration(context.Background(), "node-01", "shared-token", false); err != nil {
		t.Fatalf("new node bootstrap rejected: %v", err)
	}
	if err := s.authorizeRegistration(context.Background(), "node-01", "bad-token", false); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("invalid bootstrap token: code = %v, want PermissionDenied", status.Code(err))
	}
}
