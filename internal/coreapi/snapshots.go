package coreapi

// 模块 10：云盘与快照。API 仅记录元数据并创建 volume.snapshot 任务；
// Agent 执行 qemu-img snapshot / RBD snap create（参数化，白名单命令）。
// 同一卷同时只允许一个活跃快照任务（tasks_volume_mutation 唯一索引）。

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

const (
	maxSnapshotsPerVolume = 16
	maxSnapshotsPerTenant = 128
)

type CreateSnapshotRequest struct {
	Name string `json:"name"` // 人类可读名称；物理 backend_ref 以快照 UUID 生成
}

type snapshotVolume struct {
	nodeID, backend string
	rootVM          sql.NullString
}

// 托管根盘的任务同时占用 tasks_vm_mutation 和 tasks_volume_mutation。
// 与电源操作共用 VM 行锁，避免核对停机状态后又排入开机或回收命令。
func lockSnapshotVolume(ctx context.Context, c *gin.Context, tx *sql.Tx, tenantID, volumeID string) (snapshotVolume, bool) {
	var v snapshotVolume
	// 清理流程先锁 VM。这里只锁关联的停机 VM，随后在卷锁下重新核对归属。
	var lockedVM, lockedNode string
	err := row(ctx, tx, query.Select("m.id", "m.node_id").
		From("kvmcloud_core.vms m").
		Join("kvmcloud_core.volumes d ON d.vm_id = m.id AND d.tenant_id = m.tenant_id AND d.node_id = m.node_id").
		Where(sq.Eq{"d.id": volumeID, "d.tenant_id": tenantID, "m.state": "stopped"}).
		Where("d.role = 'root' AND d.backend = 'qcow2' AND d.backend_ref = d.id::text").
		Suffix("FOR UPDATE OF m"), &lockedVM, &lockedNode)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		databaseError(c, err)
		return v, false
	}
	var state string
	err = row(ctx, tx, query.Select("node_id", "backend", "state",
		"CASE WHEN role = 'root' AND backend = 'qcow2' AND backend_ref = id::text THEN vm_id::text END").
		From("kvmcloud_core.volumes").
		Where(sq.Eq{"id": volumeID, "tenant_id": tenantID}).
		Suffix("FOR UPDATE"), &v.nodeID, &v.backend, &state, &v.rootVM)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(c, http.StatusNotFound, "volume_not_found")
	case err != nil:
		databaseError(c, err)
	case state != "available" && state != "attached":
		fail(c, http.StatusConflict, "volume_state_conflict")
	case v.rootVM.Valid && (v.rootVM.String != lockedVM || v.nodeID != lockedNode):
		fail(c, http.StatusConflict, "vm_not_stopped")
	default:
		return v, true
	}
	return v, false
}

// CreateSnapshot POST /api/v1/volumes/{id}/snapshots
func (a *API) CreateSnapshot(c *gin.Context) {
	p, ok := principal(c, "volumes:write", true)
	if !ok {
		return
	}
	volumeID, err := uuid.Parse(c.Param("id"))
	if err != nil || volumeID == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_volume_id")
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var request CreateSnapshotRequest
	if !strictJSON(c, &request) {
		return
	}
	if !vmName.MatchString(request.Name) {
		fail(c, http.StatusUnprocessableEntity, "invalid_snapshot_name")
		return
	}
	_, hash, err := digestJSON(request)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_snapshot_name")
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
	operation := fmt.Sprintf("POST /api/v1/volumes/%s/snapshots", volumeID)
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}
	// Serialize snapshot creation within a tenant before checking the limits.
	// Locking the tenant row prevents concurrent requests on different volumes
	// from observing the same remaining tenant quota.
	var lockedTenant string
	err = row(ctx, tx, query.Select("id").From("kvmcloud_core.tenants").
		Where(sq.Eq{"id": p.TenantID.String()}).Suffix("FOR NO KEY UPDATE"), &lockedTenant)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "tenant_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}

	volume, ok := lockSnapshotVolume(ctx, c, tx, p.TenantID.String(), volumeID.String())
	if !ok {
		return
	}
	var volumeSnapshotCount, tenantSnapshotCount int64
	err = row(ctx, tx, query.Select().
		Column(sq.Expr("COUNT(*) FILTER (WHERE volume_id = ?)", volumeID.String())).
		Column("COUNT(*)").
		From("kvmcloud_core.volume_snapshots").
		Where(sq.Eq{"tenant_id": p.TenantID.String()}).
		Where(sq.NotEq{"state": "deleted"}),
		&volumeSnapshotCount, &tenantSnapshotCount)
	if err != nil {
		databaseError(c, err)
		return
	}
	if volumeSnapshotCount >= maxSnapshotsPerVolume || tenantSnapshotCount >= maxSnapshotsPerTenant {
		fail(c, http.StatusConflict, "snapshot_quota_exceeded")
		return
	}

	snapshotID, taskID, eventID := uuid.New(), uuid.New(), uuid.New()
	// backend_ref 由 Agent 按 snapshot UUID 生成（受卷后端约束），API 不接收路径。
	body, _, err := digestJSON(struct {
		EventID    uuid.UUID `json:"event_id"`
		TaskID     uuid.UUID `json:"task_id"`
		VolumeID   uuid.UUID `json:"volume_id"`
		SnapshotID uuid.UUID `json:"snapshot_id"`
		Backend    string    `json:"backend"` // qcow2 | rbd
	}{eventID, taskID, volumeID, snapshotID, volume.backend})
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	writes := []sq.Sqlizer{
		query.Insert("kvmcloud_core.volume_snapshots").Columns(
			"id", "tenant_id", "volume_id", "name", "consistency", "state").
			Values(snapshotID.String(), p.TenantID.String(), volumeID.String(),
				request.Name, "crash", "creating"),
		query.Insert("kvmcloud_core.tasks").Columns("id", "tenant_id", "volume_id", "node_id", "kind", "vm_id").
			Values(taskID.String(), p.TenantID.String(), volumeID.String(), volume.nodeID, "volume.snapshot", volume.rootVM),
		query.Insert("kvmcloud_core.outbox_events").Columns(
			"id", "tenant_id", "task_id", "node_id", "subject", "payload").
			Values(eventID.String(), p.TenantID.String(), taskID.String(), volume.nodeID,
				"kvmcloud.commands."+volume.nodeID, string(body)),
	}
	for _, write := range writes {
		if _, err = exec(ctx, tx, write); err != nil {
			databaseError(c, err)
			return
		}
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "volumes.snapshot", "volume_snapshot", snapshotID); err != nil {
		databaseError(c, err)
		return
	}
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/tasks/"+taskID.String(), http.StatusAccepted,
		gin.H{"volume_id": volumeID, "snapshot_id": snapshotID, "task_id": taskID, "state": "creating"})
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
