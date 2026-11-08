package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNodeCredentialsRoundTripAndPrivateFileMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-data")
	want := &nodeCredentials{CoreNodeID: "00000000-0000-0000-0000-000000000001", Secret: strings.Repeat("ab", nodeSecretBytes)}
	if err := saveNodeCredentials(dir, want); err != nil {
		t.Fatal(err)
	}
	got := loadNodeCredentials(dir)
	if got == nil || got.CoreNodeID != want.CoreNodeID || got.Secret != want.Secret {
		t.Fatalf("loaded credentials = %#v, want %#v", got, want)
	}
	if !got.persisted {
		t.Fatal("loaded credentials should be marked persisted")
	}
	if runtime.GOOS == "linux" {
		info, err := os.Stat(nodeCredentialsPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("credential file mode = %o, want 600", info.Mode().Perm())
		}
		if err := os.Chmod(nodeCredentialsPath(dir), 0o644); err != nil {
			t.Fatal(err)
		}
		if loadNodeCredentials(dir) != nil {
			t.Fatal("loaded credentials with group/other permissions")
		}
	}
}

func TestRemoveJoinTokenFromEnvFilePreservesOtherSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.env")
	if err := os.WriteFile(path, []byte("CONTROL_ADDR=control:9443\nJOIN_TOKEN=secret\nNODE_NAME=node-01\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeJoinTokenFromEnvFile(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "CONTROL_ADDR=control:9443\nNODE_NAME=node-01\n" {
		t.Fatalf("environment file after token removal = %q", raw)
	}
	if runtime.GOOS == "linux" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("environment file mode = %o, want 600", info.Mode().Perm())
		}
	}
}

func TestLoadNodeCredentialsRejectsSymlinkAndMalformedSecret(t *testing.T) {
	dir := t.TempDir()
	path := nodeCredentialsPath(dir)
	body, err := json.Marshal(nodeCredentials{CoreNodeID: "00000000-0000-0000-0000-000000000001", Secret: "not-a-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if loadNodeCredentials(dir) != nil {
		t.Fatal("loaded malformed node secret")
	}

	if runtime.GOOS != "windows" {
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		if loadNodeCredentials(dir) != nil {
			t.Fatal("loaded credentials through a symlink")
		}
	}
}

func TestSaveNodeCredentialsRejectsSymlinkDataDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory symlink privilege varies on Windows")
	}
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := saveNodeCredentials(link, &nodeCredentials{CoreNodeID: "00000000-0000-0000-0000-000000000001", Secret: strings.Repeat("cd", nodeSecretBytes)}); err == nil {
		t.Fatal("accepted symlink data directory")
	}
	if _, err := os.Stat(nodeCredentialsPath(realDir)); !os.IsNotExist(err) {
		t.Fatalf("credentials appeared in symlink target, stat error = %v", err)
	}
}
