package coreapi

// VM 动作端点（对接模块契约）：电源控制、重置密码、重装。
//
// 电源语义（与 Create/Resize/Snapshot 同级的类型化枚举指令，不违反
// "禁止 shell/凭据"基线）：202 受理时 VM 状态不变，完成条件 = Agent 侧
// qemu 状态回报收敛（回报通道落地前 desired_version 标记意图），而非命令
// 退出码。stop/reboot 默认 ACPI，?hard=true 由 Agent 侧执行超时硬断电策略。
//
// 重置密码：运行时随机生成新口令，响应体一次性返回（幂等重放返回同一值）；
// outbox 负载携带口令供 Agent 经 qemu-ga 注入。生产强化路径：改为 Agent 侧
// 生成 + 独立密钥通道交付，本响应不再携带明文。
//
// 重装：仅 stopped 态；镜像双模式与 CreateVM 同口径（image_id 直选或
// image_source_name 命中本地 available；远端自动拉取暂不支持，404）。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// powerActions 动作 → 状态迁移守卫（from 态才允许；to 由 qemu 回报收敛）。
var powerActions = map[string]struct{ from string }{
	"start":  {from: "stopped"},
	"stop":   {from: "running"},
	"reboot": {from: "running"},
}

// PowerVM POST /api/v1/vms/{id}/actions/{start|stop|reboot}?hard=true
func (a *API) PowerVM(c *gin.Context) {
	p, ok := principal(c, "vms:write", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	action := c.Param("action")
	spec, known := powerActions[action]
	if !known {
		fail(c, http.StatusNotFound, "action_not_found")
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var request struct{}
	if !strictJSON(c, &request) {
		return
	}
	_, hash, err := digestJSON(request)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_power_request")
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
	operation := fmt.Sprintf("POST /api/v1/vms/%s/actions/%s", vmID, action)
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}
	var vmState, nodeID string
	err = row(ctx, tx, query.Select("state", "node_id").From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID.String(), "tenant_id": p.TenantID.String()}).Suffix("FOR UPDATE"),
		&vmState, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "vm_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if vmState != spec.from {
		fail(c, http.StatusConflict, "vm_state_conflict")
		return
	}
	hard := (action == "stop" || action == "reboot") && c.Query("hard") == "true"
	taskID, eventID := uuid.New(), uuid.New()
	body, _, err := digestJSON(struct {
		EventID uuid.UUID `json:"event_id"`
		TaskID  uuid.UUID `json:"task_id"`
		VMID    uuid.UUID `json:"vm_id"`
		Action  string    `json:"action"`
		Hard    bool      `json:"hard"`
	}{eventID, taskID, vmID, action, hard})
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	writes := []sq.Sqlizer{
		// 状态由 qemu 回报收敛；desired_version 仅标记待执行意图。
		query.Update("kvmcloud_core.vms").Set("desired_version", sq.Expr("desired_version + 1")).
			Where(sq.Eq{"id": vmID.String()}),
		query.Insert("kvmcloud_core.tasks").Columns("id", "tenant_id", "vm_id", "node_id", "kind").
			Values(taskID.String(), p.TenantID.String(), vmID.String(), nodeID, "vm.power"),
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
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "vms.power", "vm", vmID); err != nil {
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

// pwAlphabet 去除易混淆字符的口令字母表（运行时生成，不落源码/日志/审计）。
const pwAlphabet = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKMNPQRSTUVWXYZ23456789"

func generatePassword(n int) (string, error) {
	out := make([]byte, n)
	for i := range out {
		v, err := rand.Int(rand.Reader, big.NewInt(int64(len(pwAlphabet))))
		if err != nil {
			return "", err
		}
		out[i] = pwAlphabet[v.Int64()]
	}
	return string(out), nil
}

// ResetVMPassword POST /api/v1/vms/{id}/reset-password
// 仅 running（注入依赖 qemu-ga）；新口令响应一次性返回，审计不含凭据。
func (a *API) ResetVMPassword(c *gin.Context) {
	p, ok := principal(c, "vms:write", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var request struct{}
	if !strictJSON(c, &request) {
		return
	}
	_, hash, err := digestJSON(request)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_reset_password_request")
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
	operation := fmt.Sprintf("POST /api/v1/vms/%s/reset-password", vmID)
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}
	var vmState, nodeID string
	err = row(ctx, tx, query.Select("state", "node_id").From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID.String(), "tenant_id": p.TenantID.String()}).Suffix("FOR UPDATE"),
		&vmState, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "vm_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if vmState != "running" {
		fail(c, http.StatusConflict, "vm_state_conflict")
		return
	}
	password, err := generatePassword(16)
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "entropy_unavailable")
		return
	}
	taskID, eventID := uuid.New(), uuid.New()
	body, _, err := digestJSON(struct {
		EventID  uuid.UUID `json:"event_id"`
		TaskID   uuid.UUID `json:"task_id"`
		VMID     uuid.UUID `json:"vm_id"`
		Username string    `json:"username"`
		Password string    `json:"password"`
	}{eventID, taskID, vmID, "root", password})
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	encryptedBody, err := encryptSensitiveValue(a.sensitiveDataKey, body)
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "credential_encryption_unavailable")
		return
	}
	writes := []sq.Sqlizer{
		query.Update("kvmcloud_core.vms").Set("desired_version", sq.Expr("desired_version + 1")).
			Where(sq.Eq{"id": vmID.String()}),
		query.Insert("kvmcloud_core.tasks").Columns("id", "tenant_id", "vm_id", "node_id", "kind").
			Values(taskID.String(), p.TenantID.String(), vmID.String(), nodeID, "vm.reset_password"),
		query.Insert("kvmcloud_core.outbox_events").Columns(
			"id", "tenant_id", "task_id", "node_id", "subject", "payload").
			Values(eventID.String(), p.TenantID.String(), taskID.String(), nodeID,
				"kvmcloud.commands."+nodeID, string(encryptedBody)),
	}
	for _, write := range writes {
		if _, err = exec(ctx, tx, write); err != nil {
			databaseError(c, err)
			return
		}
	}
	// 审计仅记动作，safe_metadata 不含口令。
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "vms.reset_password", "vm", vmID); err != nil {
		databaseError(c, err)
		return
	}
	// 幂等重放返回同一口令（同键同请求体语义）；明文仅此响应可见。
	response, err := a.cacheIdempotentResponse(ctx, tx, p, operation, key,
		"/api/v1/tasks/"+taskID.String(), http.StatusAccepted,
		gin.H{"vm_id": vmID, "task_id": taskID, "password": password,
			"notice": "仅本次响应展示，请立即保存"})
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

type reinstallCommand struct {
	EventID         uuid.UUID `json:"event_id"`
	TaskID          uuid.UUID `json:"task_id"`
	VMID            uuid.UUID `json:"vm_id"`
	ImageID         string    `json:"image_id,omitempty"`
	LocalImageID    string    `json:"local_image_id,omitempty"`
	ImageSourceName string    `json:"image_source_name,omitempty"`
}

// ReinstallVM POST /api/v1/vms/{id}/reinstall：重装系统盘（保留 IP 与账本）。
// 仅 stopped；镜像双模式（远端自动拉取暂不支持：未命中本地 available → 404）。
func (a *API) ReinstallVM(c *gin.Context) {
	p, ok := principal(c, "vms:write", true)
	if !ok {
		return
	}
	vmID, ok := parseUUIDParam(c, "id")
	if !ok {
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var request struct {
		ImageID         uuid.UUID `json:"image_id"`
		ImageSourceName string    `json:"image_source_name"`
		ImageOSType     string    `json:"image_os_type"`
	}
	if !strictJSON(c, &request) {
		return
	}
	if (request.ImageID != uuid.Nil) == (request.ImageSourceName != "") {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_reinstall_request",
			gin.H{"reason": "image_id 与 image_source_name 恰好提供其一"})
		return
	}
	_, hash, err := digestJSON(request)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_reinstall_request")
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
	operation := fmt.Sprintf("POST /api/v1/vms/%s/reinstall", vmID)
	replayed, err := a.claimIdempotency(ctx, tx, c, p, operation, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}
	var vmState, nodeID string
	var rootDiskGiB int64
	err = row(ctx, tx, query.Select("state", "node_id", "root_disk_gib").From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID.String(), "tenant_id": p.TenantID.String()}).Suffix("FOR UPDATE"),
		&vmState, &nodeID, &rootDiskGiB)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "vm_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	if vmState != "stopped" {
		fail(c, http.StatusConflict, "vm_state_conflict")
		return
	}
	// 重装会替换整个 qcow2 文件，不能隐式丢弃快照。快照请求也必须先锁此 VM。
	var snapshotID string
	err = row(ctx, tx, query.Select("s.id").From("kvmcloud_core.volume_snapshots s").
		Join("kvmcloud_core.volumes d ON d.tenant_id = s.tenant_id AND d.id = s.volume_id").
		Where(sq.Eq{"d.tenant_id": p.TenantID.String(), "d.vm_id": vmID.String(), "d.role": "root", "d.backend": "qcow2"}).
		Where("d.backend_ref = d.id::text").
		Where(sq.NotEq{"d.state": "deleted", "s.state": "deleted"}).Limit(1), &snapshotID)
	if err == nil {
		fail(c, http.StatusConflict, "root_snapshots_exist")
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		databaseError(c, err)
		return
	}

	taskID, eventID := uuid.New(), uuid.New()
	command := reinstallCommand{EventID: eventID, TaskID: taskID, VMID: vmID}
	// 已就绪的节点镜像用独立 ID 固定，不能将 local_images.id 写入 images 外键。
	local := query.Select("i.id", "i.name").From("kvmcloud_core.local_images i").
		Where(sq.Eq{"i.node_id": nodeID, "i.pull_state": "available"}).
		Where(sq.Or{sq.Eq{"i.tenant_id": nil}, sq.Eq{"i.tenant_id": p.TenantID.String()}}).
		Where("i.size_bytes IS NOT NULL AND i.storage_ref IS NOT NULL")
	if request.ImageSourceName != "" {
		local = local.Where(sq.Eq{"i.name": request.ImageSourceName}).OrderBy("i.tenant_id NULLS LAST")
	} else {
		local = local.Where(sq.Eq{"i.id": request.ImageID.String()})
	}
	err = row(ctx, tx, local.Limit(1), &command.LocalImageID, &command.ImageSourceName)
	if errors.Is(err, sql.ErrNoRows) {
		if request.ImageSourceName != "" {
			fail(c, http.StatusNotFound, "image_not_found_or_not_ready")
			return
		}
		err = row(ctx, tx, query.Select("id").From("kvmcloud_core.images").
			Where(sq.Eq{"id": request.ImageID.String(), "state": "ready"}).
			Where(sq.Or{sq.Eq{"tenant_id": nil}, sq.Eq{"tenant_id": p.TenantID.String()}}).
			Where(sq.LtOrEq{"min_disk_gib": rootDiskGiB}), &command.ImageID)
		if errors.Is(err, sql.ErrNoRows) {
			fail(c, http.StatusNotFound, "image_not_found_or_too_large")
			return
		}
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	body, _, err := digestJSON(command)
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	writes := []sq.Sqlizer{
		query.Update("kvmcloud_core.vms").
			Set("desired_version", sq.Expr("desired_version + 1")).
			Where(sq.Eq{"id": vmID.String(), "tenant_id": p.TenantID.String(), "state": "stopped"}),
		query.Insert("kvmcloud_core.tasks").Columns("id", "tenant_id", "vm_id", "node_id", "kind").
			Values(taskID.String(), p.TenantID.String(), vmID.String(), nodeID, "vm.reinstall"),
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
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "vms.reinstall", "vm", vmID); err != nil {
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
