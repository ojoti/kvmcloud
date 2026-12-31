package coreapi

// 模块 1：端口级带宽调度。API 仅接收声明式配置（min_kbps/max_kbps/shared_pool_id/priority）。
//
// 职责链：参数校验 → scope/幂等 → 池余量账本变更（守卫 UPDATE）→ 策略落库
// → vm.bandwidth 任务 + outbox 事件 → 202。TC 规则由 Agent 内部安全执行
//（internal/agentlib.QoSApplier）；借用授予/抢占压回由任务执行器调用
// internal/bandwidth.Decide 纯函数仲裁。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// SetBandwidthRequest 复用 CreateVM 的带宽规格（字段与校验一致）。
type SetBandwidthRequest struct {
	BandwidthSpec
}

// SetVMBandwidth PUT /api/v1/vms/{id}/bandwidth
func (a *API) SetVMBandwidth(c *gin.Context) {
	p, ok := principal(c, "vms:write", true)
	if !ok {
		return
	}
	vmID, err := uuid.Parse(c.Param("id"))
	if err != nil || vmID == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_vm_id")
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var request SetBandwidthRequest
	if !strictJSON(c, &request) {
		return
	}
	if !request.BandwidthSpec.valid() {
		fail(c, http.StatusUnprocessableEntity, "invalid_bandwidth_spec")
		return
	}
	// priority > 50 属抢占优待，需独立授权（与 CreateVM 同门槛）。
	if request.Priority > 50 && !p.Scopes["bandwidth:priority:high"] {
		fail(c, http.StatusForbidden, "priority_not_entitled")
		return
	}
	_, hash, err := digestJSON(request)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_bandwidth_spec")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	operation := fmt.Sprintf("PUT /api/v1/vms/%s/bandwidth", vmID)
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}

	// Lock the VM before reading the current policy so concurrent bandwidth
	// changes serialize and compute their delta from the last committed value.
	var vmState, nodeID string
	err = row(ctx, tx, query.Select("state", "node_id").
		From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID.String(), "tenant_id": p.TenantID.String()}).
		Suffix("FOR UPDATE"), &vmState, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "vm_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	// adopted VM 可能还没有 bandwidth policy；此查询发生在锁住 VM 之后，
	// 因此并发请求会看到前一个事务已提交的新策略。
	var nicID string
	var policyID, oldMin sql.NullString
	var oldPool sql.NullString
	err = row(ctx, tx, query.Select("n.id AS nic", "bp.id AS policy",
		"bp.min_kbps::text AS min", "bp.shared_pool_id::text AS pool").
		From("kvmcloud_core.vm_nics n").
		LeftJoin("kvmcloud_core.bandwidth_policies bp ON bp.nic_id = n.id AND bp.direction = 'egress'").
		Where(sq.Eq{"n.vm_id": vmID.String(), "n.tenant_id": p.TenantID.String(), "n.primary_nic": true}),
		&nicID, &policyID, &oldMin, &oldPool)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "vm_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if !vmStateMutable(vmState) {
		fail(c, http.StatusConflict, "vm_state_conflict")
		return
	}
	oldMinKbps := int64(0)
	if oldMin.Valid {
		if _, err = fmt.Sscan(oldMin.String, &oldMinKbps); err != nil {
			databaseError(c, err)
			return
		}
	}
	// 池账本：同池净额变更 / 异池一还一借 / 池与裸端口互转（容量守卫在 WHERE 内）。
	if !a.reconcilePool(c, tx, p, request.SharedPoolID, oldPool, request.MinKbps, oldMinKbps) {
		return
	}
	if policyID.Valid {
		result, err := exec(ctx, tx, query.Update("kvmcloud_core.bandwidth_policies").
			Set("min_kbps", request.MinKbps).Set("max_kbps", request.MaxKbps).
			Set("shared_pool_id", nullableText(poolIDText(request.SharedPoolID))).
			Set("priority", request.Priority).
			Set("desired_version", sq.Expr("desired_version + 1")).
			Where(sq.Eq{"id": policyID.String}))
		updated, err := changed(result, err)
		if err != nil {
			databaseError(c, err)
			return
		}
		if !updated {
			fail(c, http.StatusConflict, "bandwidth_policy_conflict")
			return
		}
	} else {
		// 纳管（adopt）VM 首次声明带宽策略。
		if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.bandwidth_policies").Columns(
			"id", "tenant_id", "nic_id", "min_kbps", "max_kbps", "shared_pool_id", "priority").
			Values(uuid.NewString(), p.TenantID.String(), nicID, request.MinKbps, request.MaxKbps,
				nullableText(poolIDText(request.SharedPoolID)), request.Priority)); err != nil {
			databaseError(c, err)
			return
		}
	}

	// 保障带宽账本同步（v0.9.6）：min_kbps 决定节点/租户的"保障"占用量，
	// 改带宽不更新账本会让节点 used_min_kbps 与租户配额长期偏离真实值，
	// 从而绕过四维超开里的带宽维度（CreateVM 只扣一次，后续调整不计）。
	if dMin := request.MinKbps - oldMinKbps; dMin != 0 {
		// 节点侧：带守卫，超额即回滚整个事务。
		result, err := exec(ctx, tx, query.Update("kvmcloud_core.nodes").
			Set("used_min_kbps", sq.Expr("used_min_kbps + ?", dMin)).
			Where(sq.Eq{"id": nodeID}).
			Where(sq.Expr("used_min_kbps + ? >= 0", dMin)).
			Where(sq.Expr("used_min_kbps::numeric + ? <= floor(physical_nic_kbps::numeric * bandwidth_ratio)", dMin)))
		if err != nil {
			databaseError(c, err)
			return
		}
		if ok, err := changed(result, err); err != nil {
			databaseError(c, err)
			return
		} else if !ok {
			fail(c, http.StatusConflict, "capacity_unavailable")
			return
		}
		// 租户侧配额：同样带守卫（缩容时允许减）。
		result, err = exec(ctx, tx, query.Update("kvmcloud_core.tenant_quotas").
			Set("used_min_kbps", sq.Expr("used_min_kbps + ?", dMin)).
			Where(sq.Eq{"tenant_id": p.TenantID.String()}).
			Where(sq.Expr("used_min_kbps::numeric + ? >= 0", dMin)).
			Where(sq.Expr("used_min_kbps::numeric + ? <= max_min_kbps", dMin)))
		if err != nil {
			databaseError(c, err)
			return
		}
		if ok, err := changed(result, err); err != nil {
			databaseError(c, err)
			return
		} else if !ok {
			fail(c, http.StatusConflict, "quota_exceeded")
			return
		}
	}

	taskID, eventID := uuid.New(), uuid.New()
	body, _, err := digestJSON(struct {
		EventID      uuid.UUID  `json:"event_id"`
		TaskID       uuid.UUID  `json:"task_id"`
		VMID         uuid.UUID  `json:"vm_id"`
		NICID        string     `json:"nic_id"`
		MinKbps      int64      `json:"min_kbps"`
		MaxKbps      int64      `json:"max_kbps"`
		SharedPoolID *uuid.UUID `json:"shared_pool_id,omitempty"`
		Priority     int        `json:"priority"`
	}{eventID, taskID, vmID, nicID, request.MinKbps, request.MaxKbps, request.SharedPoolID, request.Priority})
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	writes := []sq.Sqlizer{
		query.Insert("kvmcloud_core.tasks").Columns("id", "tenant_id", "vm_id", "node_id", "kind").
			Values(taskID.String(), p.TenantID.String(), vmID.String(), nodeID, "vm.bandwidth"),
		query.Insert("kvmcloud_core.outbox_events").Columns(
			"id", "tenant_id", "task_id", "node_id", "subject", "payload").
			Values(eventID.String(), p.TenantID.String(), taskID.String(), nodeID,
				"kvmcloud.commands."+nodeID, string(body)),
	}
	for _, write := range writes {
		if _, err = exec(ctx, tx, write); err != nil {
			databaseError(c, err)
			return
		}
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "vms.bandwidth", "vm", vmID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/tasks/"+taskID.String(), http.StatusAccepted,
		Accepted{VMID: vmID, TaskID: taskID, State: "pending"})
	if err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	c.Header("Location", "/api/v1/tasks/"+taskID.String())
	c.Data(http.StatusAccepted, "application/json", response)
}

// reconcilePool 池余量账本对账：容量守卫失败（0 行）→ 409 pool_unavailable。
// 返回 false 表示响应已写出，调用方直接 return（defer Rollback 撤销已完成扣减）。
func (a *API) reconcilePool(c *gin.Context, tx *sql.Tx, p Principal,
	newPool *uuid.UUID, oldPool sql.NullString, newMin, oldMin int64) bool {
	newPoolText := poolIDText(newPool)
	samePool := oldPool.String == newPoolText && (oldPool.Valid == (newPool != nil))
	ctx := c.Request.Context()
	switch {
	case samePool && newPool != nil && newMin != oldMin:
		return a.guardedPoolDelta(c, tx, p, newPool.String(), newMin-oldMin)
	case samePool:
		return true
	case oldPool.Valid:
		// 归还旧池保障额度（不变量守卫：不得减为负值）。
		result, err := exec(ctx, tx, query.Update("kvmcloud_core.shared_bandwidth_pools").
			Set("guaranteed_kbps", sq.Expr("guaranteed_kbps - ?", oldMin)).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"id": oldPool.String, "tenant_id": p.TenantID.String()}).
			Where(sq.Expr("guaranteed_kbps >= ?", oldMin)))
		released, err := changed(result, err)
		if err != nil {
			databaseError(c, err)
			return false
		}
		if !released {
			databaseError(c, errPoolLedgerCorrupt)
			return false
		}
	}
	if newPool != nil {
		// 新池保障额度预留（与 CreateVM 同守卫）。
		result, err := exec(ctx, tx, query.Update("kvmcloud_core.shared_bandwidth_pools").
			Set("guaranteed_kbps", sq.Expr("guaranteed_kbps + ?", newMin)).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"id": newPool.String(), "tenant_id": p.TenantID.String()}).
			Where(sq.Expr("guaranteed_kbps::numeric + leased_kbps + ? <= capacity_kbps", newMin)))
		reserved, err := changed(result, err)
		if err != nil {
			databaseError(c, err)
			return false
		}
		if !reserved {
			fail(c, http.StatusConflict, "pool_unavailable")
			return false
		}
	}
	return true
}

// guardedPoolDelta 同池净额变更（delta 可为负，容量守卫覆盖双向）。
func (a *API) guardedPoolDelta(c *gin.Context, tx *sql.Tx, p Principal, poolID string, delta int64) bool {
	result, err := exec(c.Request.Context(), tx, query.Update("kvmcloud_core.shared_bandwidth_pools").
		Set("guaranteed_kbps", sq.Expr("guaranteed_kbps + ?", delta)).
		Set("version", sq.Expr("version + 1")).
		Where(sq.Eq{"id": poolID, "tenant_id": p.TenantID.String()}).
		Where(sq.Expr("guaranteed_kbps + ? >= 0", delta)).
		Where(sq.Expr("guaranteed_kbps::numeric + leased_kbps + ? <= capacity_kbps", delta)))
	updated, err := changed(result, err)
	if err != nil {
		databaseError(c, err)
		return false
	}
	if !updated {
		fail(c, http.StatusConflict, "pool_unavailable")
		return false
	}
	return true
}

// GetVMBandwidth GET /api/v1/vms/{id}/bandwidth：期望（账本）vs 已应用（Agent 回报）。
// applied_at 仅为历史最近一次成功时间，不能据此认定最新策略已生效。
func (a *API) GetVMBandwidth(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
	defer cancel()
	tx, err := beginTenant(ctx, a.DB, p.TenantID)
	if err != nil {
		databaseError(c, err)
		return
	}
	defer tx.Rollback()
	var minKbps, maxKbps int64
	var priority int
	var poolID, latestState sql.NullString
	var appliedAt sql.NullTime
	var desiredVersion int64
	// 同一语句快照读取主网卡期望值及任务结果，避免策略与回报分属两次变更。
	tasks := sq.Select().From("kvmcloud_core.tasks t").
		Where("t.tenant_id = bp.tenant_id AND t.vm_id = n.vm_id").
		Where(sq.Eq{"t.kind": "vm.bandwidth"}).
		OrderBy("t.created_at DESC", "t.id DESC").Limit(1)
	err = row(ctx, tx, query.Select("bp.min_kbps", "bp.max_kbps", "bp.priority",
		"bp.shared_pool_id::text", "bp.desired_version").
		Column(sq.Alias(tasks.Column("t.state"), "latest_state")).
		Column(sq.Alias(tasks.Column("t.updated_at").Where(sq.Eq{"t.state": "succeeded"}), "applied_at")).
		From("kvmcloud_core.bandwidth_policies bp").
		Join("kvmcloud_core.vm_nics n ON n.id = bp.nic_id AND n.tenant_id = bp.tenant_id AND n.primary_nic").
		Where(sq.Eq{"n.vm_id": vmID.String(), "bp.tenant_id": p.TenantID.String(),
			"bp.direction": "egress"}), &minKbps, &maxKbps, &priority, &poolID, &desiredVersion, &latestState, &appliedAt)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "bandwidth_policy_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		databaseError(c, err)
		return
	}
	item := gin.H{
		"desired": gin.H{
			"min_kbps": minKbps, "max_kbps": maxKbps, "priority": priority,
			"shared_pool_id": poolID.String, // nullable
		},
		"desired_version": desiredVersion,
		"applied":         nil, // Agent 回报通道落地后填充
		"applied_at":      nil,
		"stale":           !appliedAt.Valid || latestState.String != "succeeded",
	}
	if appliedAt.Valid {
		item["applied_at"] = appliedAt.Time // 过渡近似：最近一次成功任务时间
	}
	c.JSON(http.StatusOK, item)
}

func poolIDText(pool *uuid.UUID) string {
	if pool == nil {
		return ""
	}
	return pool.String()
}

var errPoolLedgerCorrupt = errors.New("bandwidth pool ledger invariant violated")
