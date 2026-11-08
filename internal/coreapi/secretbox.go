package coreapi

import (
	"runtime"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const secretEnvelopePrefix = "KVC1:"
const secretEnvelopeField = "_kvmcloud_encrypted_v1"

// LoadSensitiveDataKey loads or atomically creates the local key used to protect
// one-time credentials stored in PostgreSQL. The key must not be stored there.
func LoadSensitiveDataKey(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("sensitive data key path is empty")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if key, err := readSensitiveDataKey(path); err == nil {
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(dir, ".sensitive-data-key-*")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(key)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if err = os.Link(tmpPath, path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		return readSensitiveDataKey(path)
	}
	return key, nil
}

func readSensitiveDataKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	// NTFS 不保留 POSIX 权限位（Go 映射恒 0666），属主校验仅在 Linux 强制。
	if !info.Mode().IsRegular() ||
		(runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return nil, errors.New("sensitive data key must be a regular file with mode 0600 or stricter")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("sensitive data key must contain exactly 32 bytes")
	}
	return key, nil
}

func encryptSensitiveValue(key, plaintext []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("sensitive data encryption key unavailable")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, []byte(secretEnvelopePrefix))
	encoded := secretEnvelopePrefix + base64.RawURLEncoding.EncodeToString(sealed)
	return json.Marshal(map[string]string{secretEnvelopeField: encoded})
}

func decryptSensitiveValue(key, value []byte) ([]byte, error) {
	marker := []byte(`{"` + secretEnvelopeField + `"`)
	if !bytes.HasPrefix(bytes.TrimSpace(value), marker) {
		return append([]byte(nil), value...), nil
	}
	var envelope map[string]string
	if err := json.Unmarshal(value, &envelope); err != nil || len(envelope) != 1 {
		return nil, errors.New("invalid sensitive data envelope")
	}
	encoded, ok := envelope[secretEnvelopeField]
	if !ok || len(encoded) < len(secretEnvelopePrefix) || encoded[:len(secretEnvelopePrefix)] != secretEnvelopePrefix {
		return nil, errors.New("invalid sensitive data envelope")
	}
	if len(key) != 32 {
		return nil, errors.New("sensitive data encryption key unavailable")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(encoded[len(secretEnvelopePrefix):])
	if err != nil {
		return nil, errors.New("invalid sensitive data envelope")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(sealed) < gcm.NonceSize() {
		return nil, errors.New("invalid sensitive data envelope")
	}
	plaintext, err := gcm.Open(nil, sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():], []byte(secretEnvelopePrefix))
	if err != nil {
		return nil, errors.New("sensitive data authentication failed")
	}
	return plaintext, nil
}
