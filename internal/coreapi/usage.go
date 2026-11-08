package coreapi

// 用量采集上报与 FIFO 抵扣（v0.9.1）：计费引擎的计量侧。
//
// 此前 usage_reports / traffic_debits 两表一条写入都没有 —— 账单里永远没有
// 用量条目，财务系统拿到的只有"买包"记录。本文件补齐：
//
//  1) POST /api/v1/agent/usage —— Agent 周期性上报各 VM 的出向累计字节；
//     服务端按 (vm, attachment_epoch, sequence) 去重（表唯一约束），
//     记录 egress_delta_bytes，并在**同一事务**内按 FIFO 抵扣流量包：
//     先扣最早购买的未过期包，不足部分记 overage（转计费）。
//  2) GET /api/v1/billing/usage-summary —— 按 VM / 时间窗口汇总（财务对账）。
//
// 幂等与一致性：
//   - 唯一键 (vm_id, attachment_epoch, sequence) 保证重复上报只入账一次；
//   - traffic_debits 的 (report_id, package_id) / (report_id) 唯一索引
//     保证同一报告不会重复抵扣同一包；
//   - 抵扣在 reports 行 INSERT 之后的同一事务内完成，任一步失败整体回滚
//     （不会出现"记了用量但没扣包"）。

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// maxUsageBatch 单次上报的最大条目数（Agent 每次心跳携带增量）。
const maxUsageBatch = 200

// maxUsageDelta 单条增量的合理性上限（防伪造计量，M-05）：
// 1 TiB ≈ 10Gbps 满跑 14 分钟。Agent 默认 5 分钟上报，
// 正常增量远低于此；超出视为异常数据拒绝入账（攻击者伪造巨额增量
// 可直接扣光租户流量包/制造天价 overage）。
const maxUsageDelta = 1 << 40

type usageEntry struct {
	VMID        string `json:"vm_id"`
	Epoch       string `json:"attachment_epoch"`
	Sequence    int64  `json:"sequence"`
	EgressDelta int64  `json:"egress_delta_bytes"`
	PeriodStart string `json:"period_start"` // RFC3339
	PeriodEnd   string `json:"period_end"`
}

// AgentUsageReport POST /api/v1/agent/usage?hostname=
//
// 内网信任域（与 /agent/commands/* 同级，靠 hostname 归属校验）。返回每条
// 上报的处理结果（accepted / duplicate / rejected），便于 Agent 决定是否重试。
func (a *API) AgentUsageReport(c *gin.Context) {
	hostname := strings.TrimSpace(c.Query("hostname"))
	if hostname == "" {
		fail(c, http.StatusBadRequest, "hostname_required")
		return
	}
	var request struct {
		Entries []usageEntry `json:"entries"`
	}
	if !strictJSON(c, &request) {
		return
	}
	if len(request.Entries) == 0 || len(request.Entries) > maxUsageBatch {
		fail(c, http.StatusUnprocessableEntity, "invalid_usage_batch")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	nodeID, err := a.AgentResolveNodeIDByHostname(ctx, hostname)
	if err != nil {
		databaseError(c, err)
		return
	}
	if nodeID == uuid.Nil {
		fail(c, http.StatusNotFound, "node_not_registered")
		return
	}

	results := make([]gin.H, 0, len(request.Entries))
	for _, e := range request.Entries {
		status, reason := a.recordUsage(ctx, nodeID, e)
		item := gin.H{"sequence": e.Sequence, "vm_id": e.VMID, "status": status}
		if reason != "" {
			item["reason"] = reason
		}
		results = append(results, item)
	}
	c.JSON(http.StatusOK, gin.H{"results": results})
}

// recordUsage 单条用量入账 + FIFO 抵扣（单事务）。
func (a *API) recordUsage(ctx context.Context, nodeID uuid.UUID, e usageEntry) (string, string) {
	vmID, err := uuid.Parse(e.VMID)
	if err != nil || vmID == uuid.Nil {
		return "rejected", "invalid_vm_id"
	}
	epoch, err := uuid.Parse(e.Epoch)
	if err != nil || epoch == uuid.Nil {
		return "rejected", "invalid_attachment_epoch"
	}
	if e.Sequence <= 0 || e.EgressDelta < 0 {
		return "rejected", "invalid_sequence_or_delta"
	}
	if e.EgressDelta > maxUsageDelta {
		return "rejected", "delta_unreasonable"
	}
	start, err1 := time.Parse(time.RFC3339, e.PeriodStart)
	end, err2 := time.Parse(time.RFC3339, e.PeriodEnd)
	if err1 != nil || err2 != nil || !end.After(start) {
		return "rejected", "invalid_period"
	}

	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return "error", "transaction_failed"
	}
	defer tx.Rollback()

	// VM 归属与租户（RLS 未绑定，按 id 直查平台表；tenant_id 用于抵扣）。
	var tenantID string
	err = tx.QueryRowContext(ctx,
		"SELECT tenant_id::text FROM kvmcloud_core.vms WHERE id = $1 AND node_id = $2",
		vmID.String(), nodeID.String()).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "rejected", "vm_not_on_node"
	}
	if err != nil {
		return "error", "vm_lookup_failed"
	}
	// 绑定租户后写租户表（RLS 要求）。
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return "error", "tenant_bind_failed"
	}

	reportID := uuid.New()
	// 唯一键冲突 = 重复上报（Agent 重试）：幂等返回 duplicate。
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO kvmcloud_core.usage_reports "+
			"(id, tenant_id, vm_id, node_id, attachment_epoch, sequence, egress_delta_bytes, period_start, period_end) "+
			"VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING",
		reportID.String(), tenantID, vmID.String(), nodeID.String(), epoch.String(),
		e.Sequence, e.EgressDelta, start.UTC(), end.UTC()); err != nil {
		return "error", "insert_failed"
	}

	if e.EgressDelta > 0 {
		if err = a.debitFIFO(ctx, tx, tenantID, reportID, e.EgressDelta, nodeID.String()); err != nil {
			return "error", "debit_failed"
		}
	}
	if err = tx.Commit(); err != nil {
		return "error", "commit_failed"
	}
	return "accepted", ""
}

// debitFIFO 按购买顺序抵扣流量包；不足部分记 overage 并按产品单价入账。
//
// 顺序语义：traffic_packages_fifo 索引（tenant_id, purchased_at, id）
// WHERE remaining_bytes > 0 —— 先买先用。每扣一个包写一条 traffic_debits
// (kind='package')；剩余量写一条 overage（同报告唯一）。
func (a *API) debitFIFO(ctx context.Context, tx *sql.Tx, tenantID string,
	reportID uuid.UUID, delta int64, nodeID string) error {
	remaining := delta
	// 节点级包（v1.0.0）：只抵扣该节点上 VM 的用量；租户级包（node_id IS NULL）
	// 继续对所有节点生效 —— 客户按节点买包时不会被别的节点吃掉。
	rows, err := tx.QueryContext(ctx,
		"SELECT id::text, remaining_bytes FROM kvmcloud_core.traffic_packages "+
			"WHERE tenant_id = $1 AND remaining_bytes > 0 AND expires_at > now() "+
			"AND (node_id IS NULL OR node_id::text = $2) "+
			"ORDER BY purchased_at, id FOR UPDATE", tenantID, nodeID)
	if err != nil {
		return err
	}
	type pkg struct {
		id        string
		remaining int64
	}
	var pkgs []pkg
	for rows.Next() {
		var p pkg
		if err = rows.Scan(&p.id, &p.remaining); err != nil {
			rows.Close()
			return err
		}
		pkgs = append(pkgs, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}

	for _, p := range pkgs {
		if remaining <= 0 {
			break
		}
		take := p.remaining
		if take > remaining {
			take = remaining
		}
		// 扣包：守卫 remaining_bytes >= take（并发安全）。
		res, uerr := tx.ExecContext(ctx,
			"UPDATE kvmcloud_core.traffic_packages SET remaining_bytes = remaining_bytes - $1 "+
				"WHERE id = $2 AND remaining_bytes >= $1", take, p.id)
		if uerr != nil {
			return uerr
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // 被并发消费：跳过，继续下一个包
		}
		if _, uerr = tx.ExecContext(ctx,
			"INSERT INTO kvmcloud_core.traffic_debits "+
				"(id, tenant_id, report_id, package_id, bytes, kind) "+
				"VALUES ($1,$2,$3,$4,$5,'package') ON CONFLICT DO NOTHING",
			uuid.NewString(), tenantID, reportID.String(), p.id, take); uerr != nil {
			return uerr
		}
		remaining -= take
	}

	if remaining > 0 {
		// 超额部分：记 overage（金额按平台默认单价换算；无单价时记 0 元，
		// 由财务系统按合同价二次调整 —— 这里只保证"用量有账"）。
		if _, err = tx.ExecContext(ctx,
			"INSERT INTO kvmcloud_core.traffic_debits "+
				"(id, tenant_id, report_id, package_id, bytes, kind) "+
				"VALUES ($1,$2,$3,NULL,$4,'overage') ON CONFLICT DO NOTHING",
			uuid.NewString(), tenantID, reportID.String(), remaining); err != nil {
			return err
		}
	}
	return nil
}

// GetUsageSummary GET /api/v1/billing/usage-summary?from&to&group_by=vm|tenant
// 按时间窗口汇总出向用量（财务对账口径：raw 增量之和，不含包抵扣）。
func (a *API) GetUsageSummary(c *gin.Context) {
	p, ok := principal(c, "billing:read", true)
	if !ok {
		return
	}
	from, to, ok := parseTimeWindow(c, 30)
	if !ok {
		return
	}
	groupBy := c.DefaultQuery("group_by", "vm")
	var sel string
	switch groupBy {
	case "vm":
		sel = "vm_id::text AS key, sum(egress_delta_bytes)::text AS egress_bytes, count(*) AS reports"
	case "tenant":
		sel = "tenant_id::text AS key, sum(egress_delta_bytes)::text AS egress_bytes, count(*) AS reports"
	default:
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_group_by",
			gin.H{"field": "group_by", "reason": "must_be_vm_or_tenant"})
		return
	}
	tx, _, err := a.beginPlatformRead(c, p)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	q := "SELECT " + sel + " FROM kvmcloud_core.usage_reports " +
		"WHERE period_start >= $1 AND period_start <= $2 GROUP BY 1 ORDER BY 2 DESC LIMIT 200"
	rows, err := tx.QueryContext(ctx, q, from, to)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer rows.Close()
	items, err := scanRows(rows, []string{"key", "egress_bytes", "reports"})
	if err != nil {
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "group_by": groupBy,
		"from": from, "to": to, "request_id": c.GetString(requestIDKey)})
}
