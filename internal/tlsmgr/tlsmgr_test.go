package tlsmgr

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// selfSigned 生成自签证书 PEM（SAN 指定域名），返回 certPEM/keyPEM。
func selfSigned(t *testing.T, domain string) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pemEncode("CERTIFICATE", der)
	keyPEM := pemEncode("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key))
	return certPEM, keyPEM
}

func TestMatchesDomain(t *testing.T) {
	cases := []struct {
		cert, want string
		ok         bool
	}{
		{"example.com", "example.com", true},
		{"Example.COM", "example.com", false}, // 大小写不归一（调用方 tolower）
		{"*.example.com", "foo.example.com", true},
		{"*.example.com", "a.b.example.com", false}, // 不跨多级
		{"*.example.com", "example.com", false},
		{"other.com", "example.com", false},
	}
	for _, c := range cases {
		if got := matchesDomain(c.cert, c.want); got != c.ok {
			t.Errorf("matchesDomain(%q,%q)=%v want %v", c.cert, c.want, got, c.ok)
		}
	}
}

func TestUploadValidation(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	m := New(log, dir, ":443")

	// 域名与证书 SAN 不匹配 → 报错且不落任何内存态。
	certPEM, keyPEM := selfSigned(t, "a.example.com")
	if _, err := m.Upload("b.example.com", certPEM, keyPEM); err == nil {
		t.Fatal("expected domain mismatch error")
	}
	if m.Enabled() {
		t.Fatal("cert must not be loaded after failed upload")
	}

	// 匹配 → 热生效 + 持久化。
	st, err := m.Upload("a.example.com", certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != ModeUpload || st.Domain != "a.example.com" || st.DaysLeft <= 0 {
		t.Fatalf("unexpected status: %+v", st)
	}
	if !m.Enabled() {
		t.Fatal("cert must be hot-loaded after upload")
	}
	if _, err := os.Stat(filepath.Join(dir, "tls", "key.pem")); err != nil {
		t.Fatalf("key.pem not persisted: %v", err)
	}

	// 新实例（模拟重启）LoadPersisted 恢复。
	m2 := New(log, dir, ":443")
	m2.LoadPersisted()
	if !m2.Enabled() || m2.Status().Domain != "a.example.com" {
		t.Fatalf("persisted state not restored: %+v", m2.Status())
	}

	// 坏 PEM（key 与 cert 不配对）→ 报错。
	_, otherKey := selfSigned(t, "x.example.com")
	if _, err := m.Upload("a.example.com", certPEM, otherKey); err == nil {
		t.Fatal("expected keypair mismatch error")
	}
}

func TestFromEnvAndUploadConflict(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "c.pem")
	keyPath := filepath.Join(dir, "k.pem")
	certPEM, keyPEM := selfSigned(t, "env.example.com")
	if err := os.WriteFile(certPath, []byte(certPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte(keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CONTROL_TLS_CERT", certPath)
	t.Setenv("CONTROL_TLS_KEY", keyPath)

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	m, err := FromEnv(log, dir, ":443")
	if err != nil {
		t.Fatal(err)
	}
	if m.Status().Mode != ModeEnv || m.Status().Domain != "env.example.com" {
		t.Fatalf("unexpected env status: %+v", m.Status())
	}

	// env 模式下 UI 上传必须被拒（api 层转 409）。
	upCert, upKey := selfSigned(t, "ui.example.com")
	if _, err := m.Upload("ui.example.com", upCert, upKey); err != ErrEnvMode {
		t.Fatalf("want ErrEnvMode, got %v", err)
	}

	// Reload（模拟 acme 续期后文件被替换）。
	cert2, key2 := selfSigned(t, "env.example.com")
	if err := os.WriteFile(certPath, []byte(cert2), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte(key2), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(); err != nil {
		t.Fatal(err)
	}
	got, err := m.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := tls.X509KeyPair([]byte(cert2), []byte(key2))
	if !sameKey(got, &want) {
		t.Fatal("Reload did not swap the certificate")
	}
}

func TestFromEnvRelativeRejected(t *testing.T) {
	t.Setenv("CONTROL_TLS_CERT", "cert.pem")
	t.Setenv("CONTROL_TLS_KEY", "key.pem")
	if _, err := FromEnv(slog.New(slog.NewTextHandler(os.Stderr, nil)), t.TempDir(), ":443"); err == nil ||
		!strings.Contains(err.Error(), "绝对路径") {
		t.Fatalf("want relative-path rejection, got %v", err)
	}
}

func TestFromEnvRejectsPartialKeypair(t *testing.T) {
	t.Setenv("CONTROL_TLS_CERT", "/etc/cloud/tls/cert.pem")
	t.Setenv("CONTROL_TLS_KEY", "")
	if _, err := FromEnv(slog.New(slog.NewTextHandler(os.Stderr, nil)), t.TempDir(), ":443"); err == nil {
		t.Fatal("partial TLS keypair was silently ignored")
	}
}

func sameKey(a, b *tls.Certificate) bool {
	if a == nil || b == nil || len(a.Certificate) == 0 || len(b.Certificate) == 0 {
		return false
	}
	x1, _ := x509.ParseCertificate(a.Certificate[0])
	x2, _ := x509.ParseCertificate(b.Certificate[0])
	if x1 == nil || x2 == nil {
		return false
	}
	return x1.Equal(x2) || pubEqual(x1, x2)
}

func pubEqual(a, b *x509.Certificate) bool {
	k1, ok1 := a.PublicKey.(*rsa.PublicKey)
	k2, ok2 := b.PublicKey.(*rsa.PublicKey)
	return ok1 && ok2 && k1.N.Cmp(k2.N) == 0 && net.ParseIP("127.0.0.1") != nil
}
