package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestConsoleTokenUsableExpiresAndFailsClosedOnBadState(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KVMCLOUD_DATA_DIR", dir)
	t.Setenv("KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS", "1")
	log := slog.Default()

	if !consoleTokenUsable(log, "break-glass") {
		t.Fatal("first use should persist an issue marker and accept the token")
	}
	issued := filepath.Join(dir, tokenIssuedFile)
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(issued, old, old); err != nil {
		t.Fatal(err)
	}
	if consoleTokenUsable(log, "break-glass") {
		t.Fatal("expired token should be rejected")
	}

	if err := os.Remove(issued); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(issued, 0o700); err != nil {
		t.Fatal(err)
	}
	if consoleTokenUsable(log, "break-glass") {
		t.Fatal("non-regular issue marker should fail closed")
	}
}

func TestConsoleTokenTTLRejectsOverflowAndNegativeValues(t *testing.T) {
	for _, value := range []string{"9223372036854775808", "-1"} {
		t.Setenv("KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS", value)
		if got := envInt64Default("KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS", 720); got != 720 {
			t.Errorf("TTL %q parsed as %d, want default 720", value, got)
		}
	}
	t.Setenv("KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS", "0")
	if got := envInt64Default("KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS", 720); got != 0 {
		t.Fatalf("explicit zero TTL = %d, want 0", got)
	}
}

func TestEnsureSessionHMACKeyPersistsAndValidatesPermissions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KVMCLOUD_DATA_DIR", dir)
	path := filepath.Join(dir, "session-hmac.key")

	first, err := ensureSessionHMACKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 32 {
		t.Fatalf("key length = %d, want 32", len(first))
	}
	second, err := ensureSessionHMACKey()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("session HMAC key changed between loads")
	}
	if runtime.GOOS == "linux" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("key file mode = %o, want 600", info.Mode().Perm())
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := ensureSessionHMACKey(); err == nil {
			t.Fatal("accepted key file readable by group/other")
		}
	}
}

func TestEnsureSessionHMACKeyRejectsMalformedFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KVMCLOUD_DATA_DIR", dir)
	path := filepath.Join(dir, "session-hmac.key")
	if err := os.WriteFile(path, []byte("too short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureSessionHMACKey(); err == nil {
		t.Fatal("accepted malformed key file")
	}
}

func TestEnsureSessionHMACKeyConcurrentCreation(t *testing.T) {
	t.Setenv("KVMCLOUD_DATA_DIR", t.TempDir())
	const workers = 12
	keys := make(chan []byte, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key, err := ensureSessionHMACKey()
			if err != nil {
				errs <- err
				return
			}
			keys <- key
		}()
	}
	wg.Wait()
	close(keys)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var first []byte
	for key := range keys {
		if first == nil {
			first = key
			continue
		}
		if !bytes.Equal(first, key) {
			t.Fatal("concurrent starts loaded different session HMAC keys")
		}
	}
	if len(first) != 32 {
		t.Fatalf("key length = %d, want 32", len(first))
	}
}
