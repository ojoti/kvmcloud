package main

// nodecreds.go — Agent 侧节点凭据（v0.9.6，审计 C-02）。
//
// 首次接入时用 JOIN_TOKEN 向控制面换取每节点唯一的 node secret，
// 缓存在 DataDir/node-credentials.json（0600）。后续注册、心跳和 HTTP
// 请求使用该 secret；成功持久化后清除 Agent 环境文件中的共享 JOIN_TOKEN。
//
// 兼容性：旧控制面没有 enroll 端点时 Agent 仍以无凭据运行；新控制面
// 对未 enroll 的节点拒绝 Agent 通道请求，升级时必须完成 enroll。

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/google/uuid"
)

// nodeCredentials enroll 签发的节点凭据（落盘 0600）。
type nodeCredentials struct {
	// CoreNodeID kvmcloud_core.nodes 的 ID（服务端 enroll 响应字段 node_id）。
	CoreNodeID string `json:"node_id"`
	Secret     string `json:"secret"`
	persisted  bool   `json:"-"`
}

const nodeSecretBytes = 32

func validNodeCredentials(nc *nodeCredentials) bool {
	if nc == nil {
		return false
	}
	id, err := uuid.Parse(nc.CoreNodeID)
	if err != nil || id == uuid.Nil {
		return false
	}
	secret, err := hex.DecodeString(nc.Secret)
	return err == nil && len(secret) == nodeSecretBytes && hex.EncodeToString(secret) == nc.Secret
}

// nodeCredentialsPath 凭据缓存文件（DataDir 下）。
func nodeCredentialsPath(dataDir string) string {
	return filepath.Join(dataDir, "node-credentials.json")
}

// loadNodeCredentials 读取本地缓存；不存在/损坏返回 nil（重新 enroll）。
func loadNodeCredentials(dataDir string) *nodeCredentials {
	path := nodeCredentialsPath(dataDir)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	if runtime.GOOS == "linux" && info.Mode().Perm()&0o077 != 0 {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var nc nodeCredentials
	if json.Unmarshal(raw, &nc) != nil || !validNodeCredentials(&nc) {
		return nil
	}
	nc.persisted = true
	return &nc
}

// saveNodeCredentials 原子落盘到私有目录，避免固定临时文件名的符号链接攻击。
func saveNodeCredentials(dataDir string, nc *nodeCredentials) error {
	if !validNodeCredentials(nc) {
		return errors.New("invalid node credentials")
	}
	if err := ensureCredentialsDir(dataDir); err != nil {
		return err
	}
	body, err := json.Marshal(nc)
	if err != nil {
		return err
	}
	path := nodeCredentialsPath(dataDir)
	f, err := os.CreateTemp(dataDir, ".node-credentials-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(body); err == nil {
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
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		d, err := os.Open(dataDir)
		if err != nil {
			return err
		}
		err = d.Sync()
		closeErr := d.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func ensureCredentialsDir(dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dataDir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("agent data directory must be a real directory")
	}
	if runtime.GOOS == "linux" {
		if err := os.Chmod(dataDir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func removeJoinTokenFromEnvFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("agent environment file must be a regular file")
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var kept strings.Builder
	for _, line := range strings.SplitAfter(string(content), "\n") {
		key := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if !strings.HasPrefix(key, "JOIN_TOKEN=") {
			kept.WriteString(line)
		}
	}
	if kept.Len() == len(content) {
		return nil
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".agent-env-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.WriteString(kept.String()); err == nil {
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
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		err = d.Sync()
		closeErr := d.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// enrollNodeCredentials 确保 Agent 持有节点凭据：
// 本地缓存命中直接用；否则用 bootstrap token 调 POST /api/v1/agent/enroll。
// 控制面不支持 enroll（旧版本）时返回 nil 凭据 + nil 错误（兼容运行）。
func enrollNodeCredentials(ctx context.Context, log *slog.Logger, httpClient *http.Client,
	baseURL, joinToken, hostname, dataDir string) *nodeCredentials {
	if nc := loadNodeCredentials(dataDir); nc != nil {
		log.Info("node credentials loaded from cache", "core_node_id", nc.CoreNodeID)
		return nc
	}
	endpoint := baseURL + "/api/v1/agent/enroll"
	body, err := json.Marshal(map[string]string{"hostname": hostname})
	if err != nil {
		log.Warn("enroll: marshal failed", "err", err)
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		log.Warn("enroll: request build failed", "err", err)
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+joinToken)
	resp, err := httpClient.Do(req)
	if err != nil {
		log.Warn("enroll: control plane unreachable (will run without node credential)", "err", err)
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		// 404 = 旧控制面无此端点；401 = join token 不匹配（配置漂移）。
		log.Warn("enroll rejected (will run without node credential)",
			"status", resp.StatusCode, "body", truncate(string(raw), 200))
		return nil
	}
	var nc nodeCredentials
	if err := json.Unmarshal(raw, &nc); err != nil || !validNodeCredentials(&nc) {
		log.Warn("enroll: unexpected response", "err", err)
		return nil
	}
	if err := saveNodeCredentials(dataDir, &nc); err != nil {
		log.Warn("enroll: persist failed (memory only)", "err", err)
	} else {
		nc.persisted = true
	}
	log.Info("node credentials enrolled", "core_node_id", nc.CoreNodeID)
	return &nc
}

// applyNodeCreds 给请求附加节点凭据头（nil 凭据 = 不加，兼容旧控制面）。
func applyNodeCreds(req *http.Request, nc *nodeCredentials) {
	if nc == nil {
		return
	}
	req.Header.Set("X-Node-ID", nc.CoreNodeID)
	req.Header.Set("X-Node-Secret", nc.Secret)
}

// heartbeatToken 心跳凭据选择：节点 secret 优先，回退 JOIN_TOKEN。
func heartbeatToken(nc *nodeCredentials, joinToken string) string {
	if nc != nil && nc.Secret != "" {
		return nc.Secret
	}
	return joinToken
}

// errNodeCredRequired 服务端 401 node_credential_required 的快速识别（日志用）。
var errNodeCredRequired = errors.New("node credential required")

// nodeCredError 判断响应是否为凭据缺失被拒（用于给出可操作的日志提示）。
func nodeCredError(status int, body []byte) bool {
	return status == http.StatusUnauthorized &&
		len(body) > 0 && bytes.Contains(body, []byte("node credential"))
}

// fmtCredHint 401 时的运维提示（重新安装/升级 Agent 以重新 enroll）。
func fmtCredHint() string {
	return fmt.Sprintf("若控制面已升级到 v0.9.6+，请升级本节点 Agent（%s 会重新签发凭据）",
		"install.sh all-in-one")
}
