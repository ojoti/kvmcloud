package coreapi

// CreateVM：四维超开调度（模块 2）+ 镜像按需拉取（第二部分）。
//
// 全流程在单个 PostgreSQL 事务内完成（脚本化测试 creationSteps 逐条断言顺序）：
//   set_config → active 租户校验 → 幂等键占用/重放 → 网络归属 → 镜像检查
//   （image_id 直选 / image_source_name 本地可用 / 本地无镜像则登记 pending
//    拉取并随 vm.create 任务链执行）→ 租户配额五维原子扣减 → [共享池保障余量]
//   → 节点四维 FOR UPDATE SKIP LOCKED → 节点预留 → VM/NIC/QoS/预留/根卷 元数据
//   → task + outbox + audit → 幂等响应缓存 → COMMIT。
//
// 锁顺序固定：tenant quota → shared pool → node（SKIP LOCKED）→ VM 元数据。
// COMMIT 回执丢失是歧义状态：返回 503，客户端必须用原幂等键重试，绝不补偿。

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const opCreateVM = "POST /api/v1/vms"

var (
	vmName               = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	idempotencyKey       = regexp.MustCompile(`^[\x21-\x7e]{16,128}$`)
	errIPv4PoolExhausted = errors.New("IPv4 address pool exhausted")
)

type BandwidthSpec struct {
	MinKbps      int64      `json:"min_kbps"`
	MaxKbps      int64      `json:"max_kbps"`
	SharedPoolID *uuid.UUID `json:"shared_pool_id"`
	Priority     int        `json:"priority"`
}

func (b BandwidthSpec) valid() bool {
	return b.validateDetails() == nil
}

// validateDetails 带宽规格字段级校验（422 details）。
func (b BandwidthSpec) validateDetails() map[string]any {
	const maxKbpsLimit = 1_000_000_000_000
	switch {
	case b.MinKbps < 0:
		return gin.H{"field": "bandwidth.min_kbps", "reason": "must_be_non_negative"}
	case b.MaxKbps < 1:
		return gin.H{"field": "bandwidth.max_kbps", "reason": "must_be_positive"}
	case b.MaxKbps > maxKbpsLimit:
		return gin.H{"field": "bandwidth.max_kbps", "reason": "exceeds_limit"}
	case b.MinKbps > b.MaxKbps:
		return gin.H{"field": "bandwidth.min_kbps", "reason": "must_be_lte_max_kbps"}
	case b.Priority < 0 || b.Priority > 100:
		return gin.H{"field": "bandwidth.priority", "reason": "out_of_range"}
	case b.SharedPoolID != nil && *b.SharedPoolID == uuid.Nil:
		return gin.H{"field": "bandwidth.shared_pool_id", "reason": "must_not_be_nil_uuid"}
	}
	return nil
}

type CreateVMRequest struct {
	Name string `json:"name"`
	// 三种镜像指定方式（互斥）：image_id 直选已就绪镜像；image_source_name 优先
	// 命中本地可用镜像，未命中则解析可见远端镜像并自动拉取（返回 202 + task_id，
	// Agent 先执行下载→校验→转换→注入，再建机）。
	ImageID         uuid.UUID `json:"image_id"`
	ImageSourceName string    `json:"image_source_name,omitempty"`
	ImageOSType     string    `json:"image_os_type,omitempty"` // linux | windows（注入路径分叉）
	// ssh_public_keys：公钥非机密（基线禁止的是私钥/密码），经 Cloud-Init seed
	// 注入，为租户提供"开通即可登录"通道；创建请求仍禁止 password/私钥字段。
	SSHPublicKeys []string      `json:"ssh_public_keys,omitempty"`
	NetworkID     uuid.UUID     `json:"network_id"`
	// NodeID 指定在哪个计算节点开这台机（v1.0.0）。
	// 省略 = 由调度器按水位自动选；指定 = 必须命中该节点（节点须在线可调度
	// 且四维水位满足，否则 409 capacity_unavailable）。
	NodeID uuid.UUID `json:"node_id,omitempty"`
	VCPUs         int64         `json:"vcpus"`
	MemoryMiB     int64         `json:"memory_mib"`
	RootDiskGiB   int64         `json:"root_disk_gib"`
	Bandwidth     BandwidthSpec `json:"bandwidth"`
}

func (r CreateVMRequest) valid() bool {
	return r.validateDetails() == nil
}

// validateDetails 声明式校验并返回字段级定位（422 details；仅入参校验面，无敏感信息）。
func (r CreateVMRequest) validateDetails() map[string]any {
	switch {
	case !vmName.MatchString(r.Name):
		return gin.H{"field": "name", "reason": "pattern_mismatch"}
	case r.NetworkID == uuid.Nil:
		return gin.H{"field": "network_id", "reason": "required"}
	case r.ImageID != uuid.Nil && r.ImageSourceName != "":
		return gin.H{"reason": "image_id 与 image_source_name 只能提供其一"}
	case r.ImageID == uuid.Nil && r.ImageSourceName == "":
		return gin.H{"reason": "image_id 与 image_source_name 必须提供其一"}
	case r.ImageSourceName != "" &&
		(len(r.ImageSourceName) > imageSourceNameMax || !imageRefName.MatchString(r.ImageSourceName)):
		return gin.H{"field": "image_source_name", "reason": "pattern_mismatch"}
	case r.ImageOSType != "" && r.ImageOSType != "linux" && r.ImageOSType != "windows":
		return gin.H{"field": "image_os_type", "reason": "must_be_linux_or_windows"}
	case r.VCPUs < 1 || r.VCPUs > 4096:
		return gin.H{"field": "vcpus", "reason": "out_of_range"}
	case r.MemoryMiB < 128 || r.MemoryMiB > 16_777_216:
		return gin.H{"field": "memory_mib", "reason": "out_of_range"}
	case r.RootDiskGiB < 1 || r.RootDiskGiB > 1_048_576:
		return gin.H{"field": "root_disk_gib", "reason": "out_of_range"}
	case len(r.SSHPublicKeys) > 20:
		return gin.H{"field": "ssh_public_keys", "reason": "max_20_items"}
	}
	for i, k := range r.SSHPublicKeys {
		if !validateSSHKey(k) {
			return gin.H{"field": "ssh_public_keys", "index": i,
				"reason": "must_be_valid_public_key (ssh-ed25519/rsa/ecdsa/sk)"}
		}
	}
	return r.Bandwidth.validateDetails()
}

// validateSSHKey 公钥格式校验（公钥非机密，经 cloud-init seed 注入，不进命令行）。
func validateSSHKey(k string) bool {
	if len(k) == 0 || len(k) > 512 || strings.ContainsAny(k, "\n\r\t") {
		return false
	}
	for _, prefix := range []string{"ssh-ed25519 ", "ssh-rsa ", "ecdsa-sha2-", "sk-ssh-ed25519@", "sk-ssh-rsa@"} {
		if strings.HasPrefix(k, prefix) {
			return true
		}
	}
	return false
}

type Accepted struct {
	VMID   uuid.UUID `json:"vm_id"`
	TaskID uuid.UUID `json:"task_id"`
	State  string    `json:"state"`
	// ImagePullRequired=true 表示本请求触发了镜像自动拉取（前端据此切换提示）。
	ImagePullRequired bool `json:"image_pull_required,omitempty"`
}

// CreateVM 提交配额、节点/池容量、VM 元数据、任务、outbox、幂等响应与审计于同一事务。
func (a *API) CreateVM(c *gin.Context) {
	p, ok := principal(c, "vms:write", true)
	if !ok {
		return
	}
	key := c.GetHeader("Idempotency-Key")
	if !idempotencyKey.MatchString(key) {
		fail(c, http.StatusBadRequest, "idempotency_key_required")
		return
	}
	var request CreateVMRequest
	if !strictJSON(c, &request) {
		return
	}
	if details := request.validateDetails(); details != nil {
		failWithDetails(c, http.StatusUnprocessableEntity, "invalid_vm_spec", details)
		return
	}
	// priority > 50 属抢占优待，需要独立授权。
	if request.Bandwidth.Priority > 50 && !p.Scopes["bandwidth:priority:high"] {
		fail(c, http.StatusForbidden, "priority_not_entitled")
		return
	}
	_, hash, err := digestJSON(request)
	if err != nil {
		fail(c, http.StatusBadRequest, "invalid_vm_spec")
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

	var tenantID string
	err = row(ctx, tx, query.Select("id").From("kvmcloud_core.tenants").
		Where(sq.Eq{"id": p.TenantID.String(), "state": "active"}).
		Suffix("FOR SHARE"), &tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusForbidden, "tenant_inactive")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	replayed, err := a.claimIdempotency(ctx, tx, c, p, opCreateVM, key, hash)
	if err != nil {
		databaseError(c, err)
		return
	}
	if replayed {
		return
	}

	var clusterID string
	err = row(ctx, tx, query.Select("cluster_id").From("kvmcloud_core.networks").
		Where(sq.Eq{"id": request.NetworkID.String(), "tenant_id": p.TenantID.String(), "state": "ready"}).
		Suffix("FOR SHARE"), &clusterID)
	if errors.Is(err, sql.ErrNoRows) {
		fail(c, http.StatusNotFound, "network_not_found")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}

	var imageID string
	var imageSourceName any
	var localImageID string
	var imageNodeID string
	var pendingImageSourceID, pendingRemoteImageID, pendingImageOSType string
	// localImageStorageRef 命中 local_images 时的本地 qcow2 路径（Agent 直接用）。
	var localImageStorageRef string
	if request.ImageSourceName != "" {
		imageSourceName = request.ImageSourceName
		// 规范名路径：优先命中本地镜像库可用项（available + 已知大小 + 对租户可见）。
		var storageRef, nodeID sql.NullString
		localQuery := query.Select("i.storage_ref", "i.node_id::text").From("kvmcloud_core.local_images i").
			Join("kvmcloud_core.nodes n ON n.id = i.node_id").
			Where(sq.Eq{"i.name": request.ImageSourceName, "i.pull_state": "available"}).
			Where(sq.Or{sq.Eq{"i.tenant_id": nil}, sq.Eq{"i.tenant_id": p.TenantID.String()}}).
			Where("i.size_bytes IS NOT NULL").
			Where(sq.Eq{"n.cluster_id": clusterID}).
			Where(sq.Eq{"n.state": "online", "n.schedulable": true}).
			Where("n.last_seen_at > now() - interval '90 seconds'").
			Where(nodeGuards(request)).
			OrderBy("n.used_vcpus::numeric / NULLIF(n.physical_vcpus::numeric * n.cpu_ratio, 0), i.id").
			Limit(1).Suffix("FOR SHARE OF i")
		if request.NodeID != uuid.Nil {
			localQuery = localQuery.Where(sq.Eq{"i.node_id": request.NodeID.String()})
		}
		err = row(ctx, tx, localQuery, &storageRef, &nodeID)
		switch {
		case err == nil:
			if !storageRef.Valid || storageRef.String == "" || !nodeID.Valid {
				fail(c, http.StatusConflict, "image_node_unavailable")
				return
			}
			// 本地已有可用镜像，直接建机；带上本地路径给 Agent。
			localImageStorageRef, imageNodeID = storageRef.String, nodeID.String
		case errors.Is(err, sql.ErrNoRows):
			// 本地无镜像：解析可见远端镜像（active 源 + 优先级序），登记 pending
			// 拉取任务并随 vm.create 链执行——Agent 先跑 ImagePipeline 再建机。
			// 全程返回 202 + task_id，前端轮询 GET /api/v1/tasks/{id}。
			var remoteID, sourceID string
			err = row(ctx, tx, query.Select("r.id", "r.source_id").
				From("kvmcloud_core.remote_images r").
				Join("kvmcloud_core.image_sources s ON s.id = r.source_id").
				Where(sq.Eq{"r.name": request.ImageSourceName, "s.state": "active"}).
				Where("(s.tenant_id IS NULL OR s.tenant_id = ?)", p.TenantID.String()).
				Where("r.sha256 IS NOT NULL").
				OrderBy("s.priority", "r.last_seen_at DESC").Limit(1), &remoteID, &sourceID)
			if errors.Is(err, sql.ErrNoRows) {
				fail(c, http.StatusNotFound, "image_source_unresolvable")
				return
			}
			if err != nil {
				databaseError(c, err)
				return
			}
			osType := request.ImageOSType
			if osType == "" {
				osType = "linux"
			}
			localImageID = uuid.NewString()
			pendingImageSourceID, pendingRemoteImageID, pendingImageOSType = sourceID, remoteID, osType
		default:
			databaseError(c, err)
			return
		}
	} else {
		// image_id 兼容两处来源（v0.9.0）：
		//  1) 镜像市场的本地镜像产物 local_images（前端"本地镜像"列表即此表）；
		//  2) 经典 images 表（state=ready）。
		// 优先 local_images（pull_state=available 且有 storage_ref），否则回退 images。
		var storageRef, nodeID sql.NullString
		err = row(ctx, tx, query.Select("storage_ref", "node_id::text").
			From("kvmcloud_core.local_images").
			Where(sq.Eq{"id": request.ImageID.String(), "pull_state": "available"}).
			Where(sq.Or{sq.Eq{"tenant_id": nil}, sq.Eq{"tenant_id": p.TenantID.String()}}),
			&storageRef, &nodeID)
		if err == nil && storageRef.Valid && storageRef.String != "" && nodeID.Valid {
			// 本地镜像可直接给 Agent 用（不需要下载/转换）。
			localImageStorageRef = storageRef.String
			imageNodeID = nodeID.String
			var localImageName string
			if err = row(ctx, tx, query.Select("name").From("kvmcloud_core.local_images").
				Where(sq.Eq{"id": request.ImageID.String()}), &localImageName); err != nil {
				databaseError(c, err)
				return
			}
			imageSourceName = localImageName
		} else if errors.Is(err, sql.ErrNoRows) || (err == nil && !storageRef.Valid) {
			// 回退经典 images 表
			err = row(ctx, tx, query.Select("id").From("kvmcloud_core.images").
				Where(sq.Eq{"id": request.ImageID.String(), "state": "ready"}).
				Where(sq.Or{sq.Eq{"tenant_id": nil}, sq.Eq{"tenant_id": p.TenantID.String()}}).
				Where(sq.LtOrEq{"min_disk_gib": request.RootDiskGiB}), &imageID)
			if errors.Is(err, sql.ErrNoRows) {
				fail(c, http.StatusNotFound, "image_not_found_or_too_large")
				return
			}
			if err != nil {
				databaseError(c, err)
				return
			}
		} else if err == nil {
			fail(c, http.StatusConflict, "image_node_unavailable")
			return
		} else if err != nil {
			databaseError(c, err)
			return
		}
	}

	// 租户配额五维原子扣减（任一维超限 → 0 行）。
	result, err := exec(ctx, tx, reserveQuota(p.TenantID, request))
	reserved, err := changed(result, err)
	if err != nil {
		databaseError(c, err)
		return
	}
	if !reserved {
		fail(c, http.StatusConflict, "quota_exceeded")
		return
	}
	if request.Bandwidth.SharedPoolID != nil {
		// 共享池保障余量扣减（乐观 version 递增，容量守卫在 WHERE 内）。
		result, err = exec(ctx, tx, query.Update("kvmcloud_core.shared_bandwidth_pools").
			Set("guaranteed_kbps", sq.Expr("guaranteed_kbps + ?", request.Bandwidth.MinKbps)).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"id": request.Bandwidth.SharedPoolID.String(), "tenant_id": p.TenantID.String()}).
			Where(sq.Expr("guaranteed_kbps::numeric + leased_kbps + ? <= capacity_kbps", request.Bandwidth.MinKbps)))
		reserved, err = changed(result, err)
		if err != nil {
			databaseError(c, err)
			return
		}
		if !reserved {
			fail(c, http.StatusConflict, "pool_unavailable")
			return
		}
	}

	// 节点选择：集群内四维水位最低者，SKIP LOCKED 避免并发争抢。
	var nodeID string
	nodeSelection := candidateNode(clusterID, request)
	// 指定节点（v1.0.0）：显式 node_id 优先于自动调度；与「镜像所在节点」
	// 冲突时以显式指定为准，但镜像就必须由该节点自行拉取（enrich 阶段会校验）。
	switch {
	case request.NodeID != uuid.Nil:
		nodeSelection = nodeSelection.Where(sq.Eq{"id": request.NodeID.String()})
	case imageNodeID != "":
		nodeSelection = nodeSelection.Where(sq.Eq{"id": imageNodeID})
	}
	err = row(ctx, tx, nodeSelection, &nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		c.Header("Retry-After", "1")
		fail(c, http.StatusConflict, "capacity_unavailable")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	result, err = exec(ctx, tx, reserveNode(nodeID, request))
	reserved, err = changed(result, err)
	if err != nil {
		databaseError(c, err)
		return
	}
	if !reserved {
		fail(c, http.StatusConflict, "capacity_unavailable")
		return
	}
	if localImageID != "" {
		if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.local_images").
			Columns("id", "tenant_id", "source_id", "remote_image_id", "name", "os_type", "node_id", "pull_state").
			Values(localImageID, p.TenantID.String(), pendingImageSourceID, pendingRemoteImageID,
				request.ImageSourceName, pendingImageOSType, nodeID, "pending")); err != nil {
			databaseError(c, err)
			return
		}
	}

	// 声明式 IPAM：主 NIC 私网地址在开通事务内分配（产品内页无需手工修正）。
	assignment, err := allocatePrivateIPv4(ctx, tx, p.TenantID, request.NetworkID)
	if errors.Is(err, errIPv4PoolExhausted) {
		fail(c, http.StatusConflict, "ipv4_pool_exhausted")
		return
	}
	if err != nil {
		databaseError(c, err)
		return
	}
	var privateIPv4, privateCIDR string
	if assignment.IsValid() {
		privateIPv4 = assignment.Addr().String()
		privateCIDR = assignment.Masked().String()
	}

	vmID, nicID, volumeID := uuid.New(), uuid.New(), uuid.New()
	taskID, eventID, reservationID := uuid.New(), uuid.New(), uuid.New()
	mac, err := randomMAC()
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "entropy_unavailable")
		return
	}
	// 节点网络配置：NAT 模式下 VM 仍桥到内部网桥（virbr0），公网出口由 nft
	// 端口转发承担；此处把预期的桥接网口下发给 Agent（install 期 AGENT_BRIDGE
	// 为准，core 节点表暂不存 bridge 列，故留空由 Agent 用本地配置）。
	nodeBridge := ""
	var poolID any
	if request.Bandwidth.SharedPoolID != nil {
		poolID = request.Bandwidth.SharedPoolID.String()
	}
	writes := []sq.Sqlizer{
		query.Insert("kvmcloud_core.vms").Columns(
			"id", "tenant_id", "node_id", "name", "image_id", "image_source_name",
			"domain_uuid", "network_id", "vcpus", "memory_mib", "root_disk_gib", "state").
			Values(vmID.String(), p.TenantID.String(), nodeID, request.Name,
				nullableText(imageID), imageSourceName, vmID.String(), request.NetworkID.String(),
				request.VCPUs, request.MemoryMiB, request.RootDiskGiB, "creating"),
		query.Insert("kvmcloud_core.vm_nics").Columns(
			"id", "tenant_id", "vm_id", "network_id", "mac", "private_ipv4").
			Values(nicID.String(), p.TenantID.String(), vmID.String(), request.NetworkID.String(), mac,
				nullableText(privateIPv4)),
		query.Insert("kvmcloud_core.bandwidth_policies").Columns(
			"id", "tenant_id", "nic_id", "min_kbps", "max_kbps", "shared_pool_id", "priority").
			Values(uuid.NewString(), p.TenantID.String(), nicID.String(),
				request.Bandwidth.MinKbps, request.Bandwidth.MaxKbps, poolID, request.Bandwidth.Priority),
		query.Insert("kvmcloud_core.resource_reservations").Columns(
			"id", "tenant_id", "vm_id", "node_id", "purpose", "vcpus", "memory_mib", "disk_gib", "min_kbps").
			Values(reservationID.String(), p.TenantID.String(), vmID.String(), nodeID, "create",
				request.VCPUs, request.MemoryMiB, request.RootDiskGiB, request.Bandwidth.MinKbps),
		query.Insert("kvmcloud_core.volumes").Columns(
			"id", "tenant_id", "node_id", "vm_id", "name", "backend", "backend_ref", "role", "size_gib", "state").
			Values(volumeID.String(), p.TenantID.String(), nodeID, vmID.String(), "root",
				"qcow2", volumeID.String(), "root", request.RootDiskGiB, "creating"),
		query.Insert("kvmcloud_core.tasks").Columns(
			"id", "tenant_id", "vm_id", "node_id", "kind").
			Values(taskID.String(), p.TenantID.String(), vmID.String(), nodeID, "vm.create"),
	}
	for _, write := range writes {
		if _, err = exec(ctx, tx, write); err != nil {
			databaseError(c, err)
			return
		}
	}
	// Outbox 负载只含声明式标识与规格：无 SSH 私钥、无密码、无 shell、无任意 URL。
	// v0.9.0 增补 Agent 建机必需字段：private_ipv4（cloud-init 静态地址）、
	// mac（DB 权威值，替代 Agent 侧按 VMID 推导）、local_image_storage_ref
	// （本地镜像路径）、bridge（节点网络配置）。
	payload, _, err := digestJSON(struct {
		EventID       uuid.UUID       `json:"event_id"`
		TaskID        uuid.UUID       `json:"task_id"`
		TenantID      uuid.UUID       `json:"tenant_id"`
		NodeID        string          `json:"node_id"`
		VMID          uuid.UUID       `json:"vm_id"`
		NICID         uuid.UUID       `json:"nic_id"`
		RootVolumeID  uuid.UUID       `json:"root_volume_id"`
		Generation    int64           `json:"generation"`
		Kind          string          `json:"kind"`
		MAC           string          `json:"mac"`
		PrivateIPv4   string          `json:"private_ipv4,omitempty"`
		PrivateCIDR   string          `json:"private_ipv4_cidr,omitempty"`
		LocalImageID  string          `json:"local_image_id,omitempty"`
		LocalImageRef string          `json:"local_image_storage_ref,omitempty"`
		Bridge        string          `json:"bridge,omitempty"`
		Spec          CreateVMRequest `json:"spec"`
	}{eventID, taskID, p.TenantID, nodeID, vmID, nicID, volumeID, 1, "vm.create",
		mac, privateIPv4, privateCIDR, localImageID, localImageStorageRef, nodeBridge, request})
	if err != nil {
		fail(c, http.StatusInternalServerError, "serialization_failed")
		return
	}
	if _, err = exec(ctx, tx, query.Insert("kvmcloud_core.outbox_events").
		Columns("id", "tenant_id", "task_id", "node_id", "subject", "payload").
		Values(eventID.String(), p.TenantID.String(), taskID.String(), nodeID,
			"kvmcloud.commands."+nodeID, string(payload))); err != nil {
		databaseError(c, err)
		return
	}
	if err = audit(ctx, tx, c, p, p.TenantID.String(), "vms.create", "vm", vmID); err != nil {
		databaseError(c, err)
		return
	}
	location := "/api/v1/tasks/" + taskID.String()
	response, err := a.cacheIdempotentResponse(ctx, tx, p, opCreateVM, key, location,
		http.StatusAccepted, Accepted{VMID: vmID, TaskID: taskID, State: "pending",
			ImagePullRequired: localImageID != ""})
	if err != nil {
		databaseError(c, err)
		return
	}
	if err = tx.Commit(); err != nil {
		// COMMIT 回执丢失是歧义状态：用同一幂等键重试，不做外部补偿。
		databaseError(c, err)
		return
	}
	c.Header("Location", location)
	c.Data(http.StatusAccepted, "application/json", response)
}

// allocatePrivateIPv4 返回带网络前缀长度的主机地址。只有未配置 CIDR 才回退 DHCP。
// 并发冲突由 vm_nics_ipv4 唯一索引兜底，客户端可用原幂等键重试。
func allocatePrivateIPv4(ctx context.Context, tx *sql.Tx, tenantID, networkID uuid.UUID) (netip.Prefix, error) {
	var cidr sql.NullString
	err := row(ctx, tx, query.Select("ipv4_cidr::text").From("kvmcloud_core.networks").
		Where(sq.Eq{"id": networkID.String(), "tenant_id": tenantID.String()}), &cidr)
	if err != nil {
		return netip.Prefix{}, err
	}
	if !cidr.Valid || cidr.String == "" {
		return netip.Prefix{}, nil
	}
	prefix, err := netip.ParsePrefix(cidr.String)
	if err != nil || !prefix.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("network cidr invalid: %q", cidr.String)
	}
	// 已占用地址 = 仍然存在于 vm_nics 的地址（唯一约束 vm_nics_ipv4 就是按
	// (network_id, private_ipv4) 判的）。这里必须与约束口径完全一致：
	// 曾经想"跳过已删除 VM 的地址"来复用 IP，但那会与唯一索引冲突
	// （索引不含 VM 状态）→ 建机 409 resource_conflict(vm_nics_ipv4)。
	// 回收站保留地址；物理清理成功后置空网卡地址，保留 NAT/租约历史关联。
	// host() 去掉 inet 的 /32，和候选地址使用相同的表示。
	usedSQL, usedArgs, err := query.Select("host(private_ipv4)").
		From("kvmcloud_core.vm_nics").
		Where(sq.Eq{"network_id": networkID.String()}).
		Where("private_ipv4 IS NOT NULL").ToSql()
	if err != nil {
		return netip.Prefix{}, err
	}
	rows, err := tx.QueryContext(ctx, usedSQL, usedArgs...)
	if err != nil {
		return netip.Prefix{}, err
	}
	defer rows.Close()
	used := make(map[string]bool, 64)
	for rows.Next() {
		var ip string
		if err = rows.Scan(&ip); err != nil {
			return netip.Prefix{}, err
		}
		used[ip] = true
	}
	if err = rows.Err(); err != nil {
		return netip.Prefix{}, err
	}
	return firstFreeIPv4(prefix, used)
}

func firstFreeIPv4(prefix netip.Prefix, used map[string]bool) (netip.Prefix, error) {
	// 大网段逐 /24 使用 .10 到 .249；小网段按子网起点偏移，跳过广播地址。
	// /29、/30 容不下前 10 个预留地址，仅保留网络地址和网关。
	base := prefix.Masked().Addr()
	first, last := 10, 249
	if prefix.Bits() > 24 {
		last = (1 << (32 - prefix.Bits())) - 2
		if last < first {
			first = 2
		}
	}
	for ip := base; prefix.Contains(ip); ip = ip.Next() {
		offset := int(ip.As4()[3]) - int(base.As4()[3])
		if offset >= first && offset <= last && !used[ip.String()] {
			return netip.PrefixFrom(ip, prefix.Bits()), nil
		}
	}
	return netip.Prefix{}, errIPv4PoolExhausted
}

// claimIdempotency 先 INSERT 占位（ON CONFLICT DO NOTHING）；命中已有键时锁定
// 原行比较摘要并重放已提交响应。返回 replayed=true 表示响应已写出。
func (a *API) claimIdempotency(ctx context.Context, tx *sql.Tx, c *gin.Context,
	p Principal, operation, key string, hash []byte) (bool, error) {
	result, err := exec(ctx, tx, query.Insert("kvmcloud_core.idempotency_keys").
		Columns("tenant_id", "principal_id", "operation", "key", "request_sha256").
		Values(p.TenantID.String(), p.ID.String(), operation, key, hash).
		Suffix("ON CONFLICT DO NOTHING"))
	inserted, err := changed(result, err)
	if err != nil || inserted {
		return false, err
	}
	// ON CONFLICT 会等待首个事务；READ COMMITTED 下本次 SELECT 能看到其已提交响应（含崩溃后）。
	var storedHash, response []byte
	var status sql.NullInt64
	var location sql.NullString
	var expiresAt time.Time
	err = row(ctx, tx, query.Select("request_sha256", "response_status", "response_body", "location", "expires_at").
		From("kvmcloud_core.idempotency_keys").Where(idempotencyWhere(p, operation, key)).Suffix("FOR UPDATE"),
		&storedHash, &status, &response, &location, &expiresAt)
	if err != nil {
		return false, err
	}
	if !bytes.Equal(hash, storedHash) {
		fail(c, http.StatusConflict, "idempotency_conflict")
		return true, nil
	}
	if !expiresAt.After(a.Now()) {
		fail(c, http.StatusConflict, "idempotency_key_expired")
		return true, nil
	}
	if !status.Valid || len(response) == 0 || !location.Valid {
		return false, errors.New("incomplete committed idempotency record")
	}
	if isResetPasswordOperation(operation) {
		response, err = decryptSensitiveValue(a.sensitiveDataKey, response)
		if err != nil {
			return false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	c.Header("Location", location.String)
	c.Header("Idempotency-Replayed", "true")
	c.Data(int(status.Int64), "application/json", response)
	return true, nil
}

// reserveQuota 租户配额五维守卫扣减。
func reserveQuota(tenantID uuid.UUID, r CreateVMRequest) sq.UpdateBuilder {
	return query.Update("kvmcloud_core.tenant_quotas").
		Set("used_vms", sq.Expr("used_vms + 1")).
		Set("used_vcpus", sq.Expr("used_vcpus + ?", r.VCPUs)).
		Set("used_memory_mib", sq.Expr("used_memory_mib + ?", r.MemoryMiB)).
		Set("used_disk_gib", sq.Expr("used_disk_gib + ?", r.RootDiskGiB)).
		Set("used_min_kbps", sq.Expr("used_min_kbps + ?", r.Bandwidth.MinKbps)).
		Where(sq.Eq{"tenant_id": tenantID.String()}).
		Where("used_vms < max_vms").
		Where(sq.Expr("used_vcpus::numeric + ? <= max_vcpus", r.VCPUs)).
		Where(sq.Expr("used_memory_mib::numeric + ? <= max_memory_mib", r.MemoryMiB)).
		Where(sq.Expr("used_disk_gib::numeric + ? <= max_disk_gib", r.RootDiskGiB)).
		Where(sq.Expr("used_min_kbps::numeric + ? <= max_min_kbps", r.Bandwidth.MinKbps))
}

// nodeGuards 四维超开 + 在线心跳约束（SELECT 与 UPDATE 复用，预留与校验同语句）。
func nodeGuards(r CreateVMRequest) sq.And {
	return sq.And{
		sq.Eq{"state": "online", "schedulable": true},
		sq.Expr("last_seen_at > now() - interval '90 seconds'"),
		sq.Expr("used_vcpus::numeric + ? <= floor(physical_vcpus::numeric * cpu_ratio)", r.VCPUs),
		sq.Expr("used_memory_mib::numeric + ? <= floor(physical_memory_mib::numeric * memory_ratio)", r.MemoryMiB),
		sq.Expr("used_disk_gib::numeric + ? <= floor(physical_disk_gib::numeric * disk_ratio)", r.RootDiskGiB),
		sq.Expr("used_min_kbps::numeric + ? <= floor(physical_nic_kbps::numeric * bandwidth_ratio)", r.Bandwidth.MinKbps),
		sq.GtOrEq{"physical_nic_kbps": r.Bandwidth.MaxKbps},
	}
}

// candidateNode 集群内四维水位（CPU 占比）最低节点。
func candidateNode(clusterID string, r CreateVMRequest) sq.SelectBuilder {
	return query.Select("id").From("kvmcloud_core.nodes").
		Where(sq.Eq{"cluster_id": clusterID}).Where(nodeGuards(r)).
		OrderBy("used_vcpus::numeric / (physical_vcpus::numeric * cpu_ratio), id").
		Limit(1).Suffix("FOR UPDATE SKIP LOCKED")
}

func reserveNode(nodeID string, r CreateVMRequest) sq.UpdateBuilder {
	return query.Update("kvmcloud_core.nodes").
		Set("used_vcpus", sq.Expr("used_vcpus + ?", r.VCPUs)).
		Set("used_memory_mib", sq.Expr("used_memory_mib + ?", r.MemoryMiB)).
		Set("used_disk_gib", sq.Expr("used_disk_gib + ?", r.RootDiskGiB)).
		Set("used_min_kbps", sq.Expr("used_min_kbps + ?", r.Bandwidth.MinKbps)).
		Where(sq.Eq{"id": nodeID}).Where(nodeGuards(r))
}

// randomMAC 本地管理单播 MAC（52 前缀习惯位清除组播位）。
func randomMAC() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[0] = b[0]&0xfc | 0x02
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5]), nil
}
