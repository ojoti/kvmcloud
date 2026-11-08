// 建机任务循环：Agent 周期拉取本节点 pending 任务 → qemu-img/virsh 建机 → 回报结果。
// 控制面状态机：creating → running（成功）| error（失败，含原因，容量已回滚）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/kvm-cloud/platform/internal/agentlib"
)

// deriveHTTPAddr 从 CONTROL_ADDR（gRPC host:port）推导 API 地址：loopback 保留
// 同机 HTTP，远程目标使用默认 HTTPS 端口。
func deriveHTTPAddr(grpcAddr, httpPort string) string {
	host, _, err := net.SplitHostPort(grpcAddr)
	if err != nil || host == "" {
		return ""
	}
	host = strings.Trim(host, "[]")
	if isLoopbackControlTarget(grpcAddr) {
		return "http://" + net.JoinHostPort(host, httpPort)
	}
	return "https://" + net.JoinHostPort(host, "443")
}

// resolveControlHTTP 解析控制面 API 基址：带 scheme 的地址必须满足远端 HTTPS
// 约束；未配置时 loopback 使用本地 HTTP，远程使用 https://host:443。
func resolveControlHTTP(envAddr, grpcAddr, httpPort string) (string, error) {
	if v := strings.TrimSpace(envAddr); v != "" {
		if strings.Contains(v, "://") {
			v = strings.TrimRight(v, "/")
			if err := validateControlHTTPURL(v); err != nil {
				return "", err
			}
			return v, nil
		}
		if isLoopbackControlTarget(v) {
			return "http://" + v, nil
		}
		return "", errors.New("remote CONTROL_HTTP_ADDR must include https://")
	}
	derived := deriveHTTPAddr(grpcAddr, httpPort)
	if derived == "" {
		return "", errors.New("cannot derive control API address; set CONTROL_HTTP_ADDR")
	}
	if err := validateControlHTTPURL(derived); err != nil {
		return "", err
	}
	return derived, nil
}

// provisionTask 对应控制面 GET /api/v1/agent/tasks/pending 的任务条目。
type provisionTask struct {
	VMID    string `json:"vm_id"`
	Name    string `json:"name"`
	VCPUs   int32  `json:"vcpus"`
	MemMB   int64  `json:"mem_mb"`
	DiskGB  int64  `json:"disk_gb"`
	MinKbps int64  `json:"min_kbps"`
	MaxKbps int64  `json:"max_kbps"`
}

type provisionClient struct {
	http    *http.Client
	baseURL string
	nodeID  string
	creds   *nodeCredentials
}

// runProvisionLoop 建机主循环；任务串行执行，避免并发 qemu-img/virsh 争用。
func runProvisionLoop(ctx context.Context, log *slog.Logger, pc *provisionClient, prov *agentlib.Provisioner, interval time.Duration) {
	// 镜像池自动清理（v1.0.0）：在这里拉起，避免 main 再多一处 goroutine。
	// 302 到 http 的错误页、中断的 .partial、转换失败残留都会以正常文件名
	// 留在池里，既不可用又占磁盘。
	go runImagePruneLoop(ctx, log, filepath.Join(prov.DataDir, "images"), imagePruneInterval())

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tasks, err := pc.fetchPending(ctx)
			if err != nil {
				log.Warn("fetch pending tasks", "err", err)
				continue
			}
			for _, tk := range tasks {
				pc.handleTask(ctx, log, prov, tk)
			}
		}
	}
}

func (pc *provisionClient) fetchPending(ctx context.Context) ([]provisionTask, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		pc.baseURL+"/api/v1/agent/tasks/pending?node_id="+url.QueryEscape(pc.nodeID), nil)
	if err != nil {
		return nil, err
	}
	return pc.doTasks(req)
}

func (pc *provisionClient) doTasks(req *http.Request) ([]provisionTask, error) {
	applyNodeCreds(req, pc.creds)
	resp, err := pc.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	var out struct {
		Tasks []provisionTask `json:"tasks"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode pending tasks: %w", err)
	}
	return out.Tasks, nil
}

// handleTask 执行单个建机任务并回报。QoS 应用失败不改变 VM 状态（只记日志），
// 带宽契约由后续对账补偿；建机失败才回报 error。
// agentMu 与命令循环共享：qemu-img/virsh 操作全局串行，防并发争用。
func (pc *provisionClient) handleTask(ctx context.Context, log *slog.Logger, prov *agentlib.Provisioner, tk provisionTask) {
	spec := agentlib.ProvisionSpec{
		VMID: tk.VMID, Name: tk.Name,
		VCPUs: tk.VCPUs, MemMB: tk.MemMB, DiskGB: tk.DiskGB,
		MinKbps: tk.MinKbps, MaxKbps: tk.MaxKbps,
	}
	agentMu.Lock()
	perr := prov.Provision(spec)
	if perr == nil {
		if qerr := prov.ApplyQoS(spec); qerr != nil {
			log.Warn("apply qos (vm stays running)", "vm_id", tk.VMID, "name", tk.Name, "err", qerr)
		}
		log.Info("vm provisioned", "vm_id", tk.VMID, "name", tk.Name,
			"vcpus", tk.VCPUs, "mem_mb", tk.MemMB, "disk_gb", tk.DiskGB,
			"min_kbps", tk.MinKbps, "max_kbps", tk.MaxKbps)
	} else {
		log.Warn("vm provision failed", "vm_id", tk.VMID, "name", tk.Name, "err", perr)
	}
	agentMu.Unlock()

	payload, _ := json.Marshal(map[string]any{
		"node_id": pc.nodeID,
		"vm_id":   tk.VMID,
		"ok":      perr == nil,
		"error":   errStr(perr),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		pc.baseURL+"/api/v1/agent/tasks/report", bytes.NewReader(payload))
	if err != nil {
		log.Error("build report request", "vm_id", tk.VMID, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	applyNodeCreds(req, pc.creds)
	resp, err := pc.http.Do(req)
	if err != nil {
		log.Error("report task result", "vm_id", tk.VMID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		if nodeCredError(resp.StatusCode, b) {
			log.Error("report task result rejected (credential)", "vm_id", tk.VMID,
				"status", resp.StatusCode, "hint", fmtCredHint())
			return
		}
		log.Error("report task result rejected", "vm_id", tk.VMID, "status", resp.StatusCode, "body", string(b))
	}
}

func errStr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
