package coreapi

import (
	"runtime"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSensitiveDataEncryptionAuthenticatesAndRoundTrips(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	plaintext := []byte(`{"password":"secret"}`)
	sealed, err := encryptSensitiveValue(key, plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(sealed) {
		t.Fatalf("encrypted value is not valid JSON: %s", sealed)
	}
	if bytes.Contains(sealed, []byte("secret")) {
		t.Fatal("ciphertext contains plaintext")
	}
	opened, err := decryptSensitiveValue(key, sealed)
	if err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("decrypt = %q, %v", opened, err)
	}
	if _, err = decryptSensitiveValue(bytes.Repeat([]byte{0x24}, 32), sealed); err == nil {
		t.Fatal("ciphertext authenticated with wrong key")
	}
	sealed[len(sealed)-1] ^= 1
	if _, err = decryptSensitiveValue(key, sealed); err == nil {
		t.Fatal("tampered ciphertext was accepted")
	}
}

func TestLoadSensitiveDataKeyIsPersistentAndPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "sensitive-data.key")
	first, err := LoadSensitiveDataKey(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadSensitiveDataKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) || len(first) != 32 {
		t.Fatal("key was not persisted")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// NTFS 不保留 POSIX 权限位（Go 映射恒 0666），属主校验只在 Linux 有意义。
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("key permissions are too broad: %o", info.Mode().Perm())
	}
}

func TestDecryptSensitiveValueKeepsLegacyPlaintext(t *testing.T) {
	plain := []byte(`{"legacy":true}`)
	got, err := decryptSensitiveValue(nil, plain)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("legacy value = %q, %v", got, err)
	}
}
