package coreapi

// 补齐前端在用但后端缺失的三个端点（v0.6.1）：
//   - GET    /api/v1/public-ips                          NAT 页公网 IP 下拉
//   - DELETE /api/v1/vms/{id}/port-forwardings/{fid}      NAT 页删除规则
//   - DELETE /api/v1/snapshots/{id}                      云盘页删除快照
// 三者与既有 handler 同模式：scope 校验 → 归属校验 → 状态机 → 任务 + outbox
//  → 审计 → 单事务提交（删除走 state='deleting' + Agent 收敛，不做物理删除）。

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

// ListPublicIPs GET /api/v1/public-ips?state=
// 租户可用的公网 IP（NAT 创建下拉源）；地址与网关节点一并返回。
func (a *API) ListPublicIPs(c *gin.Context) {
	p, ok := principal(c, "vms:read", true)
	if !ok {
		return
	}
	// host(address) 去掉 inet 的网络掩码：address::text 会给出 "1.2.3.4/32"，
	// 直接展示到界面/拼进 nft 规则都容易出错。
	b := query.Select("id", "host(address) AS address", "state", "gateway_node_id").
		From("kvmcloud_core.public_ips").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		OrderBy("address").Limit(readLimit)
	if s := c.Query("state"); s != "" {
		b = b.Where(sq.Eq{"state": s})
	} else {
		b = b.Where(sq.Eq{"state": "active"})
	}
	rowsJSONList(c, a, p, b, []string{"id", "address", "state", "gateway_node_id"})
}

// DeletePortForwarding DELETE /api/v1/vms/{id}/port-forwardings/{fid}
// 状态置 deleting + 下发 vm.nat 任务（Agent 全量收敛 nftables），幂等键保护。
func (a *API) DeletePortForwarding(c *gin.Context) {
	p, ok := principal(c, "vms:write", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	forwardingID, ok := parseUUIDParam(c, "fid")
	if !ok {
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var body struct {
		ForwardingID uuid.UUID `json:"forwarding_id"`
	}
	_, hash, err := digestJSON(body)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_request")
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
	operation := fmt.Sprintf("DELETE /api/v1/vms/%s/port-forwardings/%s", vmID, forwardingID)
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}

	// 归属校验：规则必须属于本租户，且其 NIC 属于路径里的 VM。
	var state, nodeID string
	err = row(ctx, tx, query.Select("pf.state", "v.node_id").
		From("kvmcloud_core.port_forwardings pf").
		Join("kvmcloud_core.vm_nics n ON n.id = pf.nic_id").
		Join("kvmcloud_core.vms v ON v.id = n.vm_id").
		Where(sq.Eq{"pf.id": forwardingID.String(), "pf.tenant_id": p.TenantID.String(),
			"n.vm_id": vmID.String(), "v.tenant_id": p.TenantID.String()}),
		&state, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "port_forwarding_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if state == "deleted" || state == "deleting" {
		fail(c, http.StatusConflict, "port_forwarding_state_conflict")
		return
	}

	taskID, eventID := uuid.New(), uuid.New()
	payload, _, err := digestJSON(struct {
		EventID      uuid.UUID `json:"event_id"`
		TaskID       uuid.UUID `json:"task_id"`
		VMID         uuid.UUID `json:"vm_id"`
		ForwardingID uuid.UUID `json:"forwarding_id"`
		Action       string    `json:"action"`
	}{eventID, taskID, vmID, forwardingID, "delete"})
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	writes := []sq.Sqlizer{
		query.Update("kvmcloud_core.port_forwardings").
			Set("state", "deleting").
			Set("desired_version", sq.Expr("desired_version + 1")).
			Where(sq.Eq{"id": forwardingID.String(), "tenant_id": p.TenantID.String()}),
		query.Insert("kvmcloud_core.tasks").Columns("id", "tenant_id", "vm_id", "node_id", "kind").
			Values(taskID.String(), p.TenantID.String(), vmID.String(), nodeID, "vm.nat"),
		query.Insert("kvmcloud_core.outbox_events").Columns(
			"id", "tenant_id", "task_id", "node_id", "subject", "payload").
			Values(eventID.String(), p.TenantID.String(), taskID.String(), nodeID,
				"kvmcloud.commands."+nodeID, string(payload)),
	}
	for _, write := range writes {
		if _, err = exec(ctx, tx, write); err != nil {
			databaseError(c, err)
			return
		}
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "vms.nat.delete", "port_forwarding", forwardingID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/tasks/"+taskID.String(), http.StatusAccepted,
		gin.H{"vm_id": vmID, "forwarding_id": forwardingID, "task_id": taskID, "state": "deleting"})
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

// DeleteSnapshot DELETE /api/v1/snapshots/{id}
// 状态置 deleting + volume.snapshot 任务（Agent 删除后端快照并释放空间）。
func (a *API) DeleteSnapshot(c *gin.Context) {
	p, ok := principal(c, "volumes:write", true)
	if !ok {
		return
	}
	snapshotID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var body struct {
		SnapshotID uuid.UUID `json:"snapshot_id"`
	}
	_, hash, err := digestJSON(body)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_request")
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
	operation := "DELETE /api/v1/snapshots/" + snapshotID.String()
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}

	var state, volumeID string
	err = row(ctx, tx, query.Select("state", "volume_id").
		From("kvmcloud_core.volume_snapshots").
		Where(sq.Eq{"id": snapshotID.String(), "tenant_id": p.TenantID.String()}), &state, &volumeID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "snapshot_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if state != "available" && state != "error" {
		fail(c, http.StatusConflict, "snapshot_state_conflict")
		return
	}
	volume, ok := lockSnapshotVolume(ctx, c, tx, p.TenantID.String(), volumeID)
	if !ok {
		return
	}
	// 按 VM、卷、快照的顺序加锁；等待期间快照可能已经被清理或被另一请求删除。
	updated, err := changed(exec(ctx, tx, query.Update("kvmcloud_core.volume_snapshots").
		Set("state", "deleting").
		Where(sq.Eq{"id": snapshotID.String(), "tenant_id": p.TenantID.String(), "volume_id": volumeID, "state": state})))
	if err != nil {
		databaseError(c, err)
		return
	}
	if !updated {
		fail(c, http.StatusConflict, "snapshot_state_conflict")
		return
	}

	taskID, eventID := uuid.New(), uuid.New()
	volUUID, err := uuid.Parse(volumeID)
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	payload, _, err := digestJSON(struct {
		EventID    uuid.UUID `json:"event_id"`
		TaskID     uuid.UUID `json:"task_id"`
		VolumeID   uuid.UUID `json:"volume_id"`
		SnapshotID uuid.UUID `json:"snapshot_id"`
		Backend    string    `json:"backend"`
		Action     string    `json:"action"`
	}{eventID, taskID, volUUID, snapshotID, volume.backend, "delete"})
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	writes := []sq.Sqlizer{
		query.Insert("kvmcloud_core.tasks").Columns("id", "tenant_id", "volume_id", "node_id", "kind", "vm_id").
			Values(taskID.String(), p.TenantID.String(), volumeID, volume.nodeID, "volume.snapshot", volume.rootVM),
		query.Insert("kvmcloud_core.outbox_events").Columns(
			"id", "tenant_id", "task_id", "node_id", "subject", "payload").
			Values(eventID.String(), p.TenantID.String(), taskID.String(), volume.nodeID,
				"kvmcloud.commands."+volume.nodeID, string(payload)),
	}
	for _, write := range writes {
		if _, err = exec(ctx, tx, write); err != nil {
			databaseError(c, err)
			return
		}
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "volumes.snapshot.delete", "volume_snapshot", snapshotID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/tasks/"+taskID.String(), http.StatusAccepted,
		gin.H{"volume_id": volUUID, "snapshot_id": snapshotID, "task_id": taskID, "state": "deleting"})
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
