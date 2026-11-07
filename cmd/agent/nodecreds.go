package main

// nodecreds.go — Agent 侧节点凭据（v0.9.6，审计 C-02）。
//
// 启动注册成功后，用 JOIN_TOKEN 向控制面换取每节点唯一的 node secret，
// 缓存在 DataDir/node-credentials.json（0600）。此后所有 Agent→控制面的
// HTTP 请求带 X-Node-ID / X-Node-Secret 头。
//
// 兼容性：控制面旧版本没有 enroll 端点（404）→ 以无凭据运行（WARN）；
// 新版控制面对未 enroll 节点也放行——两端任一先升级都不会打断另一端。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
)

// nodeCredentials enroll 签发的节点凭据（落盘 0600）。
type nodeCredentials struct {
	// CoreNodeID kvmcloud_core.nodes 的 ID（服务端 enroll 响应字段 node_id）。
	CoreNodeID string `json:"node_id"`
	Secret     string `json:"secret"`
}

// nodeCredentialsPath 凭据缓存文件（DataDir 下）。
func nodeCredentialsPath(dataDir string) string {
	return filepath.Join(dataDir, "node-credentials.json")
}

// loadNodeCredentials 读取本地缓存；不存在/损坏返回 nil（重新 enroll）。
func loadNodeCredentials(dataDir string) *nodeCredentials {
	raw, err := os.ReadFile(nodeCredentialsPath(dataDir))
	if err != nil || len(raw) == 0 {
		return nil
	}
	var nc nodeCredentials
	if json.Unmarshal(raw, &nc) != nil || nc.CoreNodeID == "" || nc.Secret == "" {
		return nil
	}
	return &nc
}

// saveNodeCredentials 原子落盘（0600；先写临时文件再 rename）。
func saveNodeCredentials(dataDir string, nc *nodeCredentials) error {
	body, err := json.Marshal(nc)
	if err != nil {
		return err
	}
	path := nodeCredentialsPath(dataDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// enrollNodeCredentials 确保 Agent 持有节点凭据：
// 本地缓存命中直接用；否则调 POST /api/v1/agent/enroll 签发。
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
	req.Header.Set("Authorization", "Bearer "+url.QueryEscape(joinToken))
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
	if err := json.Unmarshal(raw, &nc); err != nil || nc.Secret == "" || nc.CoreNodeID == "" {
		log.Warn("enroll: unexpected response", "err", err)
		return nil
	}
	if err := saveNodeCredentials(dataDir, &nc); err != nil {
		log.Warn("enroll: persist failed (memory only)", "err", err)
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
