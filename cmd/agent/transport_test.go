package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestResolveControlHTTPUsesTLSForRemote(t *testing.T) {
	tests := []struct {
		name, envAddr, grpcAddr, want string
		wantErr                       bool
	}{
		{name: "local default", grpcAddr: "127.0.0.1:9443", want: "http://127.0.0.1:8080"},
		{name: "remote default", grpcAddr: "control.example.com:9443", want: "https://control.example.com:443"},
		{name: "remote explicit TLS", envAddr: "https://control.example.com", grpcAddr: "control.example.com:9443", want: "https://control.example.com"},
		{name: "remote explicit HTTP rejected", envAddr: "http://control.example.com:8080", grpcAddr: "control.example.com:9443", wantErr: true},
		{name: "local explicit HTTP", envAddr: "http://localhost:8080", grpcAddr: "127.0.0.1:9443", want: "http://localhost:8080"},
		{name: "ambiguous remote rejected", envAddr: "control.example.com:8080", grpcAddr: "control.example.com:9443", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveControlHTTP(tt.envAddr, tt.grpcAddr, "8080")
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Fatalf("address = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRemoteGRPCUsesVerifiedTLS(t *testing.T) {
	creds, err := grpcTransportCredentials("control.example.com:9443", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if creds.Info().SecurityProtocol != "tls" {
		t.Fatalf("remote security protocol = %q", creds.Info().SecurityProtocol)
	}
	loopback, err := grpcTransportCredentials("[::1]:9443", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if loopback.Info().SecurityProtocol != "insecure" {
		t.Fatalf("loopback security protocol = %q", loopback.Info().SecurityProtocol)
	}
}

func TestControlTLSConfigRequiresValidCAFile(t *testing.T) {
	if _, err := controlTLSConfig("relative-ca.pem", ""); err == nil {
		t.Fatal("relative CA path accepted")
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := controlTLSConfig(path, ""); err == nil {
		t.Fatal("invalid CA PEM accepted")
	}
}

func TestControlTLSConfigAppendsCA(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test root"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err = os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := controlTLSConfig(path, "control.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RootCAs == nil || cfg.ServerName != "control.example.com" {
		t.Fatal("custom CA or server name was not applied")
	}
}
