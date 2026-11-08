package main

// tokenguard.go — 静态 break-glass 令牌的撤销与过期（v0.9.6，审计 H-08）。
//
// KVMCLOUD_CONSOLE_TOKEN 是全权长期凭据，此前一旦泄露（日志/备份/env 读取）
// 无法吊销、永不过期，改密码/禁用 admin 都不能使它失效。
// 现在引入两个运维控制点（都是文件，重启不复活撤销状态）：
//
//	/var/lib/kvmcloud/console-token-revoked   存在即吊销（touch 生效，rm 恢复）
//	/var/lib/kvmcloud/console-token-issued    mtime = 签发时刻（首次启动写入）
//
// 过期时长 KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS（默认 720 = 30 天；0 = 永久）。
// 过期后只影响静态令牌：账号密码会话与 API Key 不受影响。

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	tokenRevokeFile = "console-token-revoked"
	tokenIssuedFile = "console-token-issued"
)

// tokenStateDir 状态目录（可用 KVMCLOUD_DATA_DIR 覆盖，默认 /var/lib/kvmcloud）。
func tokenStateDir() string {
	if v := os.Getenv("KVMCLOUD_DATA_DIR"); v != "" {
		return v
	}
	return "/var/lib/kvmcloud"
}

// consoleTokenUsable 判断静态令牌当前是否可用（撤销/过期检查）。
// 全部检查基于文件系统状态，函数无副作用（热路径每请求调用）。
func consoleTokenUsable(log interface{ Warn(string, ...any) }, token string) bool {
	if token == "" {
		return false
	}
	dir := tokenStateDir()
	// ① 撤销标记。
	if _, err := os.Lstat(filepath.Join(dir, tokenRevokeFile)); err == nil {
		return false
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Warn("cannot check console token revocation state", "err", err)
		return false
	}
	// ② 过期：以签发文件 mtime 为基准。
	ttlHours := envInt64Default("KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS", 720)
	if ttlHours <= 0 {
		return true // 0/负 = 永久
	}
	issuedPath := filepath.Join(dir, tokenIssuedFile)
	st, err := os.Lstat(issuedPath)
	if errors.Is(err, os.ErrNotExist) {
		// 首次启动创建签发标记。状态不可持久化时拒绝静态令牌，避免 TTL 被绕过。
		f, createErr := os.OpenFile(issuedPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if createErr == nil {
			createErr = f.Close()
		}
		if createErr != nil && !errors.Is(createErr, os.ErrExist) {
			log.Warn("cannot initialize console token issue state", "err", createErr)
			return false
		}
		st, err = os.Lstat(issuedPath)
	}
	if err != nil {
		log.Warn("cannot read console token issue state", "err", err)
		return false
	}
	if !st.Mode().IsRegular() {
		log.Warn("console token issue state is not a regular file", "path", issuedPath)
		return false
	}
	return time.Since(st.ModTime()) < time.Duration(ttlHours)*time.Hour
}

// envInt64Default 读环境变量 int64（非法/缺失用默认值）。
func envInt64Default(key string, def int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	const maxDurationHours = int64((1<<63 - 1) / int64(time.Hour))
	if err != nil || n < 0 || n > maxDurationHours {
		return def
	}
	return n
}

// ensureGeneratedAdminPassword ADMIN_PASSWORD 缺失时生成 16 位随机密码：
// 幂等（文件已存在直接复用），落盘 /var/lib/kvmcloud/admin-password（0600）。
func ensureGeneratedAdminPassword() (string, error) {
	path := filepath.Join(tokenStateDir(), "admin-password")
	if raw, err := os.ReadFile(path); err == nil && len(raw) >= 8 {
		return strings.TrimSpace(string(raw)), nil
	}
	if err := os.MkdirAll(tokenStateDir(), 0o700); err != nil {
		return "", err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	const alphabet = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, 0, 16)
	for _, b := range raw {
		out = append(out, alphabet[int(b)%len(alphabet)])
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return "", err
	}
	return string(out), nil
}

// ensureSessionHMACKey loads or creates the persistent key used to authenticate
// Redis session claims. Existing malformed or overly-permissive files fail closed.
func ensureSessionHMACKey() ([]byte, error) {
	dir := tokenStateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "session-hmac.key")
	if key, err := readSessionHMACKey(path); err == nil {
		return key, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, ".session-hmac-*")
	if err != nil {
		return nil, err
	}
	tempPath := f.Name()
	defer os.Remove(tempPath)
	if n, writeErr := f.Write(key); writeErr != nil {
		err = writeErr
	} else if n != len(key) {
		err = errors.New("short write creating session HMAC key")
	}
	if err == nil {
		err = f.Chmod(0o600)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}

	// Link publishes the complete inode atomically and fails if another process
	// already created the destination; unlike rename, it cannot replace that key.
	if err := os.Link(tempPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readSessionHMACKey(path)
		}
		return nil, err
	}
	if err := os.Remove(tempPath); err != nil {
		return nil, err
	}
	if runtime.GOOS == "linux" {
		d, err := os.Open(dir)
		if err != nil {
			return nil, err
		}
		err = d.Sync()
		closeErr := d.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
	}
	return readSessionHMACKey(path)
}

func readSessionHMACKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("session HMAC key must be a regular file")
	}
	if runtime.GOOS == "linux" && info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("session HMAC key permissions must not allow group or other access")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("session HMAC key must be exactly 32 bytes (got %d)", len(key))
	}
	return key, nil
}
