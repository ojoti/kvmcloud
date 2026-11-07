package main

// 用量采集上报循环（v0.9.1）：周期性读取各运行中 VM 的出向累计字节，
// 计算增量后上报控制面（/api/v1/agent/usage），由控制面入账并 FIFO 抵扣流量包。
//
// 设计要点：
//   - 采集用 virsh domstats --interface 的 tx.bytes（VM 视角发出 = 出向），
//     多网卡求和；libvirt 未上报时按"无增量"处理（不误记 0 元账单）。
//   - 增量 = 本次累计 − 上次累计；累计回退（VM 重建/域重定义）时以 0 为基线
//     重新起算，并把 attachment_epoch 换成新值，避免负增量。
//   - sequence 单调递增（每 VM 独立），控制面按 (vm, epoch, sequence) 唯一去重，
//     重复上报只入账一次 —— 网络重试安全。
//   - 上报失败不丢数据：保留在待发队列，下次循环合并重试（上限兜底防 OOM）。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kvm-cloud/platform/internal/agentlib"
)

// usageReporter 单节点用量上报器。
type usageReporter struct {
	http     *http.Client
	baseURL  string
	hostname string
	creds    *nodeCredentials
	prov     *agentlib.Provisioner
	interval time.Duration

	mu       sync.Mutex
	state    map[string]*vmUsageState
	queue    []usageEntryOut
	inflight bool
}

// vmUsageState 单 VM 的采集状态。
type vmUsageState struct {
	epoch    string // attachment_epoch（累计回退时更换）
	sequence int64  // 已上报的最大序号
	last     int64  // 上次读到的累计字节
	started  time.Time
}

// usageEntryOut 与控制面 usageEntry 字段一致的线上格式。
type usageEntryOut struct {
	VMID        string `json:"vm_id"`
	Epoch       string `json:"attachment_epoch"`
	Sequence    int64  `json:"sequence"`
	EgressDelta int64  `json:"egress_delta_bytes"`
	PeriodStart string `json:"period_start"`
	PeriodEnd   string `json:"period_end"`
}

// usageInterval 采集周期（默认 5 分钟；过密会增加控制面写压力，过疏则
// 单次增量过大、包抵扣粒度粗）。
func usageInterval() time.Duration {
	return 5 * time.Minute
}

func newUsageReporter(baseURL, hostname string, creds *nodeCredentials, prov *agentlib.Provisioner) *usageReporter {
	return &usageReporter{
		http:     &http.Client{Timeout: 30 * time.Second},
		baseURL:  baseURL,
		hostname: hostname,
		creds:    creds,
		prov:     prov,
		interval: usageInterval(),
		state:    make(map[string]*vmUsageState),
	}
}

// runUsageLoop 主循环（阻塞，ctx 取消时退出）。
func (r *usageReporter) run(ctx context.Context, log *slog.Logger) {
	t := time.NewTicker(r.interval)
	defer t.Stop()
	// 启动后先等一个周期，避免与建机/心跳抢启动资源。
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.collect(ctx, log)
			r.flush(ctx, log)
		}
	}
}

// collect 采样本轮增量并入队。
func (r *usageReporter) collect(ctx context.Context, log *slog.Logger) {
	domains, err := r.prov.ListDomains()
	if err != nil {
		log.Warn("usage: list domains failed", "err", err)
		return
	}
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, vmID := range domains {
		total, cerr := r.prov.EgressBytes(vmID)
		if cerr != nil {
			log.Debug("usage: egress read failed", "vm_id", vmID, "err", cerr)
			continue
		}
		st := r.state[vmID]
		if st == nil {
			// 首次采样：只建立基线，不上报（否则会把 VM 全部历史流量一次性入账）。
			r.state[vmID] = &vmUsageState{
				epoch: uuid.NewString(), sequence: 0, last: total, started: now,
			}
			continue
		}
		delta := total - st.last
		if delta < 0 {
			// 累计回退（VM 重建/域重定义）：换 epoch 重新起算，负增量不上报。
			r.state[vmID] = &vmUsageState{
				epoch: uuid.NewString(), sequence: 0, last: total, started: now,
			}
			log.Info("usage: counter reset detected, epoch rotated", "vm_id", vmID)
			continue
		}
		if delta == 0 {
			continue
		}
		st.sequence++
		st.last = total
		r.queue = append(r.queue, usageEntryOut{
			VMID: vmID, Epoch: st.epoch, Sequence: st.sequence,
			EgressDelta: delta,
			PeriodStart: st.started.Format(time.RFC3339),
			PeriodEnd:   now.Format(time.RFC3339),
		})
		st.started = now
		// 队列兜底：控制面长时间不可达时不无限堆积（保留最新 2000 条）。
		if len(r.queue) > 2000 {
			r.queue = r.queue[len(r.queue)-2000:]
		}
	}
	// 清理已不在本节点的 VM 状态（回收/迁移走）。
	live := make(map[string]bool, len(domains))
	for _, d := range domains {
		live[d] = true
	}
	for vmID := range r.state {
		if !live[vmID] {
			delete(r.state, vmID)
		}
	}
	_ = ctx
}

// flush 批量上报队列（成功则清空；失败保留待下次重试）。
func (r *usageReporter) flush(ctx context.Context, log *slog.Logger) {
	r.mu.Lock()
	if len(r.queue) == 0 || r.inflight {
		r.mu.Unlock()
		return
	}
	batch := append([]usageEntryOut(nil), r.queue...)
	if len(batch) > 200 {
		batch = batch[:200] // 控制面单批上限 200
	}
	r.inflight = true
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		r.inflight = false
		r.mu.Unlock()
	}()

	body, err := json.Marshal(map[string]any{"entries": batch})
	if err != nil {
		log.Warn("usage: marshal failed", "err", err)
		return
	}
	endpoint := fmt.Sprintf("%s/api/v1/agent/usage?hostname=%s",
		r.baseURL, url.QueryEscape(r.hostname))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		log.Warn("usage: request build failed", "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	applyNodeCreds(req, r.creds)
	resp, err := r.http.Do(req)
	if err != nil {
		log.Warn("usage: report failed (will retry)", "entries", len(batch), "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Warn("usage: report rejected (will retry)", "status", resp.StatusCode)
		return
	}
	// 成功：移除已上报的前 N 条（按 sequence+vm 定位，避免误删新入队项）。
	r.mu.Lock()
	acked := make(map[string]int64, len(batch))
	for _, e := range batch {
		if e.Sequence > acked[e.VMID] {
			acked[e.VMID] = e.Sequence
		}
	}
	kept := r.queue[:0]
	for _, e := range r.queue {
		if max, ok := acked[e.VMID]; ok && e.Sequence <= max {
			continue
		}
		kept = append(kept, e)
	}
	r.queue = kept
	r.mu.Unlock()
	log.Info("usage reported", "entries", len(batch))
}

// usageStats 调试用：当前待发条数与已跟踪 VM 数。
func (r *usageReporter) stats() (queued, tracked int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queue), len(r.state)
}
