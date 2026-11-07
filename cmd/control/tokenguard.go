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
	"os"
	"path/filepath"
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
	if _, err := os.Stat(filepath.Join(dir, tokenRevokeFile)); err == nil {
		return false
	}
	// ② 过期：以签发文件 mtime 为基准。
	ttlHours := envInt64Default("KVMCLOUD_CONSOLE_TOKEN_TTL_HOURS", 720)
	if ttlHours <= 0 {
		return true // 0/负 = 永久
	}
	issuedPath := filepath.Join(dir, tokenIssuedFile)
	st, err := os.Stat(issuedPath)
	if err != nil {
		// 首次：落一个签发标记（mtime=now）。失败不阻断（只影响过期功能）。
		if f, ferr := os.OpenFile(issuedPath, os.O_CREATE|os.O_WRONLY, 0o600); ferr == nil {
			_ = f.Close()
		}
		return true
	}
	return time.Since(st.ModTime()) < time.Duration(ttlHours)*time.Hour
}

// envInt64Default 读环境变量 int64（非法/缺失用默认值）。
func envInt64Default(key string, def int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	var n int64
	for _, ch := range v {
		if ch < '0' || ch > '9' {
			return def
		}
		n = n*10 + int64(ch-'0')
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
