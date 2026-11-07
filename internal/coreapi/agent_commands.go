package coreapi

// Agent 命令投递通道（outbox → Agent HTTP 拉取）：
//
//	AgentResolveNodeIDByHostname legacy 节点身份 → core 节点 id（两表无双写桥）；
//	AgentClaimCommands           按 node 领取未发布事件（SKIP LOCKED + 租约）并富化 payload；
//	AgentCommandReport           回报执行结果 → outbox 置 published + tasks 状态推进。
//
// 与租户写路径的关系：ReinstallVM/PowerVM 等端点只负责「事务落 tasks+outbox +
// 幂等 202」，绝不直接触达 Agent；本文件是唯一的投递出口（设计文档 §3 的
// JetStream relay 的最小进程内等价物——HTTP 拉取，无新消息库依赖）。
//
// 数据库连接：领取/回报需要 004_worker_grants.sql 的列级 UPDATE 与 worker 角色
// RLS 策略，走 CommandDB（部署可选注入 KVMCLOUD_CORE_WORKER_DSN）；缺省回退
// a.DB（迁移属主连接，开发环境即具备权限；加固部署应显式配置 worker DSN）。
//
// 幂等/重投语义（与 core-design.md §3 对齐）：
//   - 领取：租约 30 分钟；Agent 未回报则租约过期后可被重新领取（attempts 递增）；
//   - 回报：无论成败事件一律置 published（失败任务有终态，不自动重跑破坏性操作）；
//     已终态任务重复回报幂等 200（ack 丢失后 Agent 重试路径）。
//   - 重装等执行器自身幂等（重跑 = 重建盘），重复投递安全。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// commandLease 单次领取的执行租约：覆盖镜像下载（上限 2h）之外的最长常规执行；
// 超过租约未回报的事件可被重新领取（执行器幂等，重跑安全）。
const commandLease = 30 * time.Minute

// commandClaimLimit 单次领取上限（Agent 侧串行执行，批小轮询勤）。
const commandClaimLimit = 8

// AgentCommandError 带期望 HTTP 状态的命令通道错误（legacy 层 handler 透传）。
type AgentCommandError struct {
	Status int
	Code   string
}

func (e *AgentCommandError) Error() string { return e.Code }

// commandDB worker 连接：显式注入优先，缺省回退主连接（当前部署单一 DSN）。
func (a *API) commandDB() *sql.DB {
	if a.CommandDB != nil {
		return a.CommandDB
	}
	return a.DB
}

// AgentCommand 下发给 Agent 的一条命令（payload 已按 kind 富化）。
type AgentCommand struct {
	EventID  uuid.UUID       `json:"event_id"`
	TaskID   uuid.UUID       `json:"task_id"`
	VMID     uuid.UUID       `json:"vm_id"`
	TenantID uuid.UUID       `json:"tenant_id"`
	Kind     string          `json:"kind"`
	Payload  json.RawMessage `json:"payload"`
}

// imageRef 重装镜像的下载信息（服务端解析，Agent 不接收租户输入 URL）。
type imageRef struct {
	URL          string   `json:"url,omitempty"`      // 本地名路径（local_images → remote_images）
	PoolRef      string   `json:"pool_ref,omitempty"` // 目录镜像路径（images.storage_ref，节点共享镜像池时可用）
	SHA256       string   `json:"sha256,omitempty"`
	Format       string   `json:"format,omitempty"`
	SizeBytes    int64    `json:"size_bytes,omitempty"`
	SizeLimit    int64    `json:"size_limit,omitempty"`
	AllowDomains []string `json:"allow_domains,omitempty"`
	OSType       string   `json:"os_type,omitempty"`
}

// AgentResolveNodeIDByHostname legacy node_id → kvmcloud_core.nodes.id。
// Agent 注册/心跳持有 legacy 节点身份；coreapi 的 VM/任务挂在 core 节点表上，
// 两表目前无双写桥接，以 hostname（两表各自 UNIQUE(cluster_id, hostname)）为解析键。
// 未纳管（core 表无该 hostname）返回 uuid.Nil，调用方按空队列处理。
// nodes 为平台级表（无租户 RLS），主连接即可读（002_roles.sql 的 SELECT 授权）；
// 单行读也走短事务，维持「语句必须在事务内」的连接级不变量。
func (a *API) AgentResolveNodeIDByHostname(ctx context.Context, hostname string) (uuid.UUID, error) {
	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback()
	sqlText, args, err := query.Select("id").From("kvmcloud_core.nodes").
		Where(sq.Eq{"hostname": hostname}).
		OrderBy("created_at").Limit(1).ToSql()
	if err != nil {
		return uuid.Nil, err
	}
	var id uuid.UUID
	if err = tx.QueryRowContext(ctx, sqlText, args...).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, nil
		}
		return uuid.Nil, err
	}
	return id, tx.Commit()
}

// AgentClaimCommands 领取（SKIP LOCKED + 租约）并富化 payload；同时把对应任务
// 推进到 running（仅 pending 态，不覆盖终态）。
func (a *API) AgentClaimCommands(ctx context.Context, nodeID uuid.UUID, limit int) ([]AgentCommand, error) {
	if limit <= 0 || limit > commandClaimLimit {
		limit = commandClaimLimit
	}
	tx, err := a.commandDB().BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	// 领取：行级 SKIP LOCKED 防多控制面副本重复投递；租约列 004 已授权 UPDATE。
	claimSQL, args, err := query.Update("kvmcloud_core.outbox_events").
		Set("lease_owner", nodeID.String()).
		Set("lease_until", sq.Expr("now() + (? * interval '1 second')", int(commandLease.Seconds()))).
		Set("attempts", sq.Expr("attempts + 1")).
		Where("id IN (SELECT id FROM kvmcloud_core.outbox_events WHERE node_id = ? "+
			"AND published_at IS NULL AND next_attempt_at <= now() "+
			"AND (lease_until IS NULL OR lease_until < now()) "+
			"ORDER BY created_at LIMIT ? FOR UPDATE SKIP LOCKED)",
			nodeID.String(), limit).
		Suffix("RETURNING id, tenant_id, task_id, payload").
		ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, claimSQL, args...)
	if err != nil {
		return nil, err
	}
	type claimed struct {
		id, tenantID, taskID uuid.UUID
		payload              []byte
	}
	claimedEvents := make([]claimed, 0, limit)
	for rows.Next() {
		var c claimed
		if err = rows.Scan(&c.id, &c.tenantID, &c.taskID, &c.payload); err != nil {
			rows.Close()
			return nil, err
		}
		claimedEvents = append(claimedEvents, c)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}

	out := make([]AgentCommand, 0, len(claimedEvents))
	for _, ev := range claimedEvents {
		var kind, vmID string
		var rootDiskGib sql.NullInt64
		// kind/vm_id 在 tasks 行上；worker 角色对 tasks 有 SELECT（004）。
		err = row(ctx, tx, query.Select("kind", "vm_id").
			From("kvmcloud_core.tasks").
			Where(sq.Eq{"id": ev.taskID.String(), "tenant_id": ev.tenantID.String()}).
			Where("state IN ('pending','running')"), &kind, &vmID)
		if errors.Is(err, sql.ErrNoRows) {
			// 任务已终态（回报先行于重投）：直接发布事件并跳过。
			if _, err = exec(ctx, tx, query.Update("kvmcloud_core.outbox_events").
				Set("published_at", sq.Expr("now()")).
				Where(sq.Eq{"id": ev.id.String()})); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		vmUUID := uuid.Nil
		if vmID != "" {
			vmUUID, _ = uuid.Parse(vmID)
		}
		if kind == "vm.reinstall" && vmUUID != uuid.Nil {
			if err = row(ctx, tx, query.Select("root_disk_gib").From("kvmcloud_core.vms").
				Where(sq.Eq{"id": vmUUID.String()}), &rootDiskGib); err != nil &&
				!errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}

		payload := ev.payload
		if kind == "vm.reinstall" {
			payload, err = a.enrichReinstallPayload(ctx, tx, ev.payload, rootDiskGib)
			if err != nil {
				return nil, err
			}
		}
		// vm.nat：单条事件替换为节点级全量快照（nft 表声明式重建，必须全量）。
		if kind == "vm.nat" {
			snapshot, nerr := a.enrichNATPayload(ctx, tx, nodeID)
			if nerr != nil {
				return nil, nerr
			}
			if snapshot != nil {
				payload = snapshot
			}
		}

		// 任务推进 running（仅 pending；终态不覆盖，回报侧幂等收敛）。
		if _, err = exec(ctx, tx, query.Update("kvmcloud_core.tasks").
			Set("state", "running").Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": ev.taskID.String(), "tenant_id": ev.tenantID.String()}).
			Where(sq.Eq{"state": "pending"})); err != nil {
			return nil, err
		}
		out = append(out, AgentCommand{
			EventID: ev.id, TaskID: ev.taskID, VMID: vmUUID, TenantID: ev.tenantID,
			Kind: kind, Payload: payload,
		})
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

// enrichReinstallPayload 把 image 引用解析为下载信息（url 或节点共享池引用）。
// 解析不到可执行来源时返回原 payload（Agent 侧以 reinstall_image_unavailable
// 确定性失败），不阻塞队列。
func (a *API) enrichReinstallPayload(ctx context.Context, tx *sql.Tx, payload []byte, rootDiskGib sql.NullInt64) ([]byte, error) {
	var body struct {
		ImageID         string `json:"image_id"`
		ImageSourceName string `json:"image_source_name"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return payload, nil // 非 JSON/旧格式：原样下发，Agent 侧报参数错误
	}
	var ref imageRef
	switch {
	case body.ImageSourceName != "":
		var url, sha, format, osType, storageRef sql.NullString
		var size, egress sql.NullInt64
		var domains []byte
		err := row(ctx, tx, query.Select(
			"r.download_url", "r.sha256", "r.format", "r.size_bytes",
			"s.egress_bytes_limit", "s.domain_allowlist", "li.os_type", "li.storage_ref").
			From("kvmcloud_core.local_images li").
			Join("kvmcloud_core.remote_images r ON r.id = li.remote_image_id").
			Join("kvmcloud_core.image_sources s ON s.id = li.source_id").
			Where(sq.Eq{"li.name": body.ImageSourceName}).
			Where(sq.Eq{"li.pull_state": "available"}).
			OrderBy("li.updated_at DESC").Limit(1),
			&url, &sha, &format, &size, &egress, &domains, &osType, &storageRef)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		ref = imageRef{
			URL: url.String, SHA256: sha.String, Format: format.String,
			SizeBytes: size.Int64, SizeLimit: egress.Int64,
			OSType: osType.String, PoolRef: storageRef.String,
		}
		if len(domains) > 0 {
			_ = json.Unmarshal(domains, &ref.AllowDomains)
		}
	case body.ImageID != "":
		var storageRef, sha sql.NullString
		err := row(ctx, tx, query.Select("storage_ref", "encode(artifact_sha256, 'hex')").
			From("kvmcloud_core.images").
			Where(sq.Eq{"id": body.ImageID}).
			Where(sq.Eq{"state": "ready"}), &storageRef, &sha)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		// 目录镜像无下载 URL：仅当节点与控制面共享镜像池时可用（pool_ref）。
		ref = imageRef{PoolRef: storageRef.String, SHA256: sha.String}
	}
	if ref.URL == "" && ref.PoolRef == "" {
		return payload, nil
	}
	if rootDiskGib.Valid && rootDiskGib.Int64 > 0 {
		merged, err := mergePayloadField(payload, "root_disk_gib", rootDiskGib.Int64)
		if err != nil {
			return nil, err
		}
		payload = merged
	}
	return mergePayloadField(payload, "image", ref)
}

// natMaxMappings 节点级 NAT 快照上限（与 agentlib.maxNATMappings 一致）。
const natMaxMappings = 256

// natSnapshotPayload 下发给 Agent 的节点级全量 NAT 快照（声明式收敛）。
type natSnapshotPayload struct {
	Mode     string          `json:"mode"`
	WANIFace string          `json:"wan_iface"`
	PublicIP string          `json:"public_ip"`
	Mappings []natSnapshotRow `json:"mappings"`
	// Deleting 本次快照中处于 deleting 态的外端口（回报后置 deleted）。
	Deleting []natSnapshotRow `json:"deleting,omitempty"`
}

type natSnapshotRow struct {
	Protocol     string `json:"protocol"`
	ExternalPort int    `json:"external_port"`
	InternalPort int    `json:"internal_port"`
	InternalIPv4 string `json:"internal_ipv4"`
}

// enrichNATPayload 把单条 vm.nat 事件替换为节点级全量快照。
//
// 为什么全量：nft 表每次 flush 重建（声明式收敛），只下发单条会把同节点其它
// 映射一起抹掉。快照来源 = public_ips（网关节点 = 本节点） JOIN port_forwardings
// JOIN vm_nics；pending 与 active 都必需（active 是维持现状，pending 是新增），
// deleting 单独列出供 Agent 排除并供控制面回报时收敛为 deleted。
//
// 节点未配置公网 IP / WAN 网卡时返回空 mappings（Agent 侧清空 NAT 表），
// 并在 payload 里带 mode 便于 Agent 记录原因。
func (a *API) enrichNATPayload(ctx context.Context, tx *sql.Tx, nodeID uuid.UUID) ([]byte, error) {
	var mode, wanIface string
	var publicIP sql.NullString
	err := row(ctx, tx, query.Select("network_mode", "COALESCE(public_ip::text, '')", "wan_iface").
		From("kvmcloud_core.nodes").Where(sq.Eq{"id": nodeID.String()}),
		&mode, &publicIP, &wanIface)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // 节点不存在：调用方按空快照处理
	}
	if err != nil {
		return nil, err
	}

	snapshot := natSnapshotPayload{Mode: mode, WANIFace: wanIface, PublicIP: publicIP.String}
	if publicIP.String == "" {
		// 未配置公网出口：下发空快照（Agent 清空 NAT 表）。
		return json.Marshal(snapshot)
	}

	sqlText, args, err := query.Select(
		"pf.protocol", "pf.external_port", "pf.internal_port",
		"COALESCE(n.private_ipv4::text, '')", "pf.state").
		From("kvmcloud_core.port_forwardings pf").
		Join("kvmcloud_core.public_ips p ON p.id = pf.public_ip_id").
		Join("kvmcloud_core.vm_nics n ON n.id = pf.nic_id").
		Where(sq.Eq{"p.gateway_node_id": nodeID.String()}).
		Where(sq.Eq{"p.address": publicIP.String}).
		Where(sq.NotEq{"pf.state": "deleted"}).
		OrderBy("pf.external_port").Limit(natMaxMappings).ToSql()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var protocol, internalIP, state string
		var externalPort, internalPort int
		if err = rows.Scan(&protocol, &externalPort, &internalPort, &internalIP, &state); err != nil {
			return nil, err
		}
		row := natSnapshotRow{Protocol: protocol, ExternalPort: externalPort,
			InternalPort: internalPort, InternalIPv4: internalIP}
		if state == "deleting" {
			snapshot.Deleting = append(snapshot.Deleting, row)
			continue
		}
		// pending / active / error 都作为期望态下发（Agent 幂等重建）。
		snapshot.Mappings = append(snapshot.Mappings, row)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return json.Marshal(snapshot)
}

// AgentCommandReport Agent 执行结果回报：事件置 published + 任务推进终态。
// 幂等：事件已发布（ack 丢失重试）或任务已终态时仍返回成功。
func (a *API) AgentCommandReport(ctx context.Context, nodeID, eventID, taskID uuid.UUID,
	ok bool, errText, vmState string) error {
	tx, err := a.commandDB().BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// 事件归属校验 + 发布：WHERE node_id 挡跨节点伪造（与 legacy agentReportTask
	// 的 vm.NodeID 校验同款信任层级）。重复回报时行仍在，幂等推进。
	published, err := changed(exec(ctx, tx, query.Update("kvmcloud_core.outbox_events").
		Set("published_at", sq.Expr("now()")).
		Where(sq.Eq{"id": eventID.String(), "node_id": nodeID.String(), "task_id": taskID.String()})))
	if err != nil {
		return err
	}
	if !published {
		return &AgentCommandError{Status: 404, Code: "command_not_found"}
	}

	var kind, vmID string
	var taskTenant uuid.UUID
	err = row(ctx, tx, query.Select("kind", "vm_id", "tenant_id").From("kvmcloud_core.tasks").
		Where(sq.Eq{"id": taskID.String()}).
		Where("state IN ('pending','running','unknown')"), &kind, &vmID, &taskTenant)
	if errors.Is(err, sql.ErrNoRows) {
		// 任务已终态（重复回报）：事件已发布，幂等成功。
		return tx.Commit()
	}
	if err != nil {
		return err
	}

	newState, progress := "succeeded", 100
	if !ok {
		newState, progress = "failed", 0
	}
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.tasks").
		Set("state", newState).Set("progress", progress).
		Set("error_code", sanitizeErrorCode(ok, errText)).
		Set("updated_at", sq.Expr("now()")).
		Where(sq.Eq{"id": taskID.String()}).Where("state IN ('pending','running','unknown')")); err != nil {
		return err
	}

	// 电源任务的 VM 状态收敛：Agent 回报 libvirt 实际 domstate（白名单枚举），
	// 其余 kind 的状态机由各自回报语义决定（重装保持 stopped）。
	if ok && kind == "vm.power" && (vmState == "running" || vmState == "stopped") && vmID != "" {
		if _, err = exec(ctx, tx, query.Update("kvmcloud_core.vms").
			Set("state", vmState).Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": vmID}).
			Where("state IN ('running','stopped')")); err != nil {
			return err
		}
	}
	// NAT 映射状态收敛：Agent 应用的是节点级全量快照，成功即表示
	// 该节点下所有 pending→active、deleting→deleted；失败则 pending→error。
	if kind == "vm.nat" {
		if err = a.convergeNATStates(ctx, tx, nodeID, ok); err != nil {
			return err
		}
	}
	// 建机结果收敛（v0.9.0）：成功 → creating 转 running、根卷 creating 转
	// available、observed_version 追平 desired_version；失败 → error 并释放
	// 租户配额与节点预留（否则失败一次就永久吃掉额度）。
	if kind == "vm.create" && vmID != "" {
		if err = a.convergeCreateState(ctx, tx, taskTenant, vmID, ok); err != nil {
			return err
		}
	}
	// 变配 / 迁移失败回退（v0.9.0）：这两类 API 在受理时就改了状态/位置，
	// Agent 失败后必须回退，否则 VM 永久卡在 resizing / 与实际宿主机不符。
	if !ok && vmID != "" {
		switch kind {
		case "vm.resize":
			if _, err = exec(ctx, tx, query.Update("kvmcloud_core.vms").
				Set("state", "running").Set("updated_at", sq.Expr("now()")).
				Where(sq.Eq{"id": vmID}).Where(sq.Eq{"state": "resizing"})); err != nil {
				return err
			}
		case "vm.migrate":
			if _, err = exec(ctx, tx, query.Update("kvmcloud_core.vms").
				Set("state", "running").Set("updated_at", sq.Expr("now()")).
				Where(sq.Eq{"id": vmID}).Where(sq.Eq{"state": "migrating"})); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// convergeCreateState 建机结果收敛。
//
// 成功：vms creating→running、根卷 creating→available、observed_version 追平
// desired_version（Agent 已按 spec 建成）。
// 失败：vms→error，并释放租户配额与节点预留 —— 受理事务里已经扣减，
// 不释放会导致每失败一次就永久占用一份额度（资源泄漏）。
func (a *API) convergeCreateState(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID,
	vmID string, ok bool) error {
	if ok {
		if _, err := exec(ctx, tx, query.Update("kvmcloud_core.vms").
			Set("state", "running").
			Set("observed_version", sq.Expr("desired_version")).
			Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
			Where(sq.Eq{"state": "creating"})); err != nil {
			return err
		}
		_, err := exec(ctx, tx, query.Update("kvmcloud_core.volumes").
			Set("state", "available").
			Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String(), "role": "root"}).
			Where(sq.Eq{"state": "creating"}))
		return err
	}

	// 失败：先取规格（用于释放配额），再置 error 并释放预留。
	var vcpus, memMiB, diskGiB, minKbps int64
	err := row(ctx, tx, query.Select("vcpus", "memory_mib", "root_disk_gib").
		From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}),
		&vcpus, &memMiB, &diskGiB)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // VM 已被删除：无需收敛
	}
	if err != nil {
		return err
	}
	// 带宽保障量（释放配额时同扣同还）。
	var minNull sql.NullInt64
	_ = row(ctx, tx, query.Select("min_kbps").From("kvmcloud_core.bandwidth_policies").
		Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String()}), &minNull)
	if minNull.Valid {
		minKbps = minNull.Int64
	}
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.vms").
		Set("state", "error").Set("updated_at", sq.Expr("now()")).
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
		Where(sq.Eq{"state": "creating"})); err != nil {
		return err
	}
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.tenant_quotas").
		Set("used_vms", sq.Expr("GREATEST(used_vms - 1, 0)")).
		Set("used_vcpus", sq.Expr("GREATEST(used_vcpus - ?, 0)", vcpus)).
		Set("used_memory_mib", sq.Expr("GREATEST(used_memory_mib - ?, 0)", memMiB)).
		Set("used_disk_gib", sq.Expr("GREATEST(used_disk_gib - ?, 0)", diskGiB)).
		Set("used_min_kbps", sq.Expr("GREATEST(used_min_kbps - ?, 0)", minKbps)).
		Set("version", sq.Expr("version + 1")).
		Where(sq.Eq{"tenant_id": tenantID.String()})); err != nil {
		return err
	}
	// 节点预留同步释放（purpose=create 的那条）。
	_, err = exec(ctx, tx, query.Delete("kvmcloud_core.resource_reservations").
		Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String(), "purpose": "create"}))
	return err
}

// convergeNATStates 收敛某节点公网 IP 下的端口映射状态。
//
// 判据：Agent 已按节点级快照重建 nft 表——快照包含 pending+active 全集，
// 因此成功时 pending 可安全置 active（规则确已生效）；deleting 置 deleted
// （已从表中移除）。失败时只把 pending 置 error（规则未生效），active 保持
// 原状（旧规则可能仍在，避免误报失效）。
func (a *API) convergeNATStates(ctx context.Context, tx *sql.Tx, nodeID uuid.UUID, ok bool) error {
	// 该节点名下（经 public_ips.gateway_node_id 关联）的所有映射。
	sub := "SELECT pf.id FROM kvmcloud_core.port_forwardings pf " +
		"JOIN kvmcloud_core.public_ips p ON p.id = pf.public_ip_id " +
		"WHERE p.gateway_node_id = $1"
	if ok {
		if _, err := exec(ctx, tx, query.Update("kvmcloud_core.port_forwardings").
			Set("state", "active").
			Where(sub+" AND pf.state = 'pending'", nodeID.String())); err != nil {
			return err
		}
		if _, err := exec(ctx, tx, query.Update("kvmcloud_core.port_forwardings").
			Set("state", "deleted").
			Where(sub+" AND pf.state = 'deleting'", nodeID.String())); err != nil {
			return err
		}
		return nil
	}
	_, err := exec(ctx, tx, query.Update("kvmcloud_core.port_forwardings").
		Set("state", "error").
		Where(sub+" AND pf.state = 'pending'", nodeID.String()))
	return err
}

// agentErrorRe 仅保留机器可读字符的错误码白名单。
var agentErrorRe = regexp.MustCompile(`[^a-z0-9_]+`)

// sanitizeErrorCode Agent 自由文本错误 → 64 字符内机器可读 error_code。
func sanitizeErrorCode(ok bool, errText string) any {
	if ok {
		return nil
	}
	cleaned := agentErrorRe.ReplaceAllString(strings.ToLower(errText), "_")
	runes := []rune(cleaned)
	if len(runes) > 64 {
		runes = runes[:64]
	}
	code := strings.Trim(string(runes), "_")
	if code == "" {
		return "agent_failed"
	}
	return code
}

// mergePayloadField 向 JSON 对象追加一个顶层字段（保留原字段；非对象原样返回）。
func mergePayloadField(payload []byte, field string, value any) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		return payload, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	m[field] = encoded
	out, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------- gin handlers（/api/v1/agent/commands/*，内网信任域） --------

// 两个端点均以 hostname 为节点身份键（Agent 的 hostname()）：解析为
// kvmcloud_core.nodes.id 后按其领取/归属校验事件。节点未在 core 表纳管时
// 领取返回空队列、回报 403——不泄露部署拓扑差异。

// agentCommandsPending GET /api/v1/agent/commands/pending?hostname=&limit=
func (a *API) agentCommandsPending(c *gin.Context) {
	hostname := strings.TrimSpace(c.Query("hostname"))
	if hostname == "" {
		fail(c, http.StatusBadRequest, "hostname_required")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	coreNodeID, err := a.AgentResolveNodeIDByHostname(ctx, hostname)
	if err != nil {
		databaseError(c, err)
		return
	}
	if coreNodeID == uuid.Nil {
		c.JSON(http.StatusOK, gin.H{"commands": []AgentCommand{}})
		return
	}
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		n := 0
		for _, ch := range raw {
			if ch < '0' || ch > '9' {
				n = 0
				break
			}
			n = n*10 + int(ch-'0')
			if n > commandClaimLimit {
				break
			}
		}
		limit = n
	}
	commands, err := a.AgentClaimCommands(ctx, coreNodeID, limit)
	if err != nil {
		var ace *AgentCommandError
		if errors.As(err, &ace) {
			fail(c, ace.Status, ace.Code)
			return
		}
		databaseError(c, err)
		return
	}
	if commands == nil {
		commands = []AgentCommand{}
	}
	c.JSON(http.StatusOK, gin.H{"commands": commands})
}

// agentCommandsReport POST /api/v1/agent/commands/report?hostname=
func (a *API) agentCommandsReport(c *gin.Context) {
	hostname := strings.TrimSpace(c.Query("hostname"))
	if hostname == "" {
		fail(c, http.StatusBadRequest, "hostname_required")
		return
	}
	var request struct {
		EventID string `json:"event_id"`
		TaskID  string `json:"task_id"`
		OK      bool   `json:"ok"`
		Error   string `json:"error"`
		VMState string `json:"vm_state"`
	}
	if !strictJSON(c, &request) {
		return
	}
	eventID, err := uuid.Parse(request.EventID)
	if err != nil || eventID == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_event_id")
		return
	}
	taskID, err := uuid.Parse(request.TaskID)
	if err != nil || taskID == uuid.Nil {
		fail(c, http.StatusBadRequest, "invalid_task_id")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 8*time.Second)
	defer cancel()
	coreNodeID, err := a.AgentResolveNodeIDByHostname(ctx, hostname)
	if err != nil {
		databaseError(c, err)
		return
	}
	if coreNodeID == uuid.Nil {
		fail(c, http.StatusForbidden, "command_node_mismatch")
		return
	}
	// AgentCommandReport 内部以 WHERE node_id=coreID 校验事件归属（防伪造回报）。
	if err = a.AgentCommandReport(ctx, coreNodeID, eventID, taskID,
		request.OK, request.Error, request.VMState); err != nil {
		var ace *AgentCommandError
		if errors.As(err, &ace) {
			fail(c, ace.Status, ace.Code)
			return
		}
		databaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
