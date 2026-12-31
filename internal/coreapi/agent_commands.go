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
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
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

//go:embed enqueue_vm_purges.sql
var enqueueExpiredVMPurgesSQL string

func enqueueExpiredVMPurges(ctx context.Context, tx *sql.Tx, nodeID uuid.UUID) error {
	rows, err := tx.QueryContext(ctx, enqueueExpiredVMPurgesSQL, nodeID.String(), commandClaimLimit)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var eventID uuid.UUID
		if err := rows.Scan(&eventID); err != nil {
			return err
		}
	}
	return rows.Err()
}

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

type imagePullResult struct {
	StorageRef     string
	SizeBytes      int64
	ObservedSHA256 string
}


// pgTextArray 解析 Postgres text[] 列的字面量形态。
// pgx 把 text[] 扫进 []byte/string 时给出 "{a,b}" 而非 JSON，json.Unmarshal 会失败
// —— v0.9.7 前 allow_domains 因此恒为空，Agent 侧 M-09 白名单直接拒掉所有下载。
func pgTextArray(raw []byte) []string {
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return nil
	}
	if strings.HasPrefix(s, "[") { // 兼容 JSON 形态
		var out []string
		if json.Unmarshal(raw, &out) == nil {
			return out
		}
		return nil
	}
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return nil
	}
	body := strings.TrimSuffix(strings.TrimPrefix(s, "{"), "}")
	if strings.TrimSpace(body) == "" {
		return nil
	}
	out := make([]string, 0, 4)
	for _, part := range strings.Split(body, ",") {
		part = strings.TrimSpace(part)
		part = strings.Trim(part, `"`)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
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
	if _, err := tx.ExecContext(ctx, "SELECT set_config('app.node_id', $1, true)", nodeID.String()); err != nil {
		return nil, err
	}
	if err := enqueueExpiredVMPurges(ctx, tx, nodeID); err != nil {
		return nil, err
	}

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
		if _, err = tx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", ev.tenantID.String()); err != nil {
			return nil, err
		}
		var kind, vmID string
		var rootDiskGib sql.NullInt64
		// kind/vm_id 在 tasks 行上；worker 角色对 tasks 有 SELECT（004）。
		err = row(ctx, tx, query.Select("kind", "COALESCE(vm_id::text, '')").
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
		if kind == "vm.purge" && vmUUID != uuid.Nil {
			if _, err = exec(ctx, tx, query.Update("kvmcloud_core.port_forwardings pf").
				Set("state", "deleting").
				Set("desired_version", sq.Expr("desired_version + 1")).
				Where("pf.nic_id IN (SELECT id FROM kvmcloud_core.vm_nics WHERE vm_id = ? AND tenant_id = ?)",
					vmUUID.String(), ev.tenantID.String()).
				Where("pf.tenant_id = ? AND pf.state NOT IN ('deleted','deleting')", ev.tenantID.String())); err != nil {
				return nil, err
			}
		}
		if kind == "vm.reinstall" && vmUUID != uuid.Nil {
			if err = row(ctx, tx, query.Select("root_disk_gib").From("kvmcloud_core.vms").
				Where(sq.Eq{"id": vmUUID.String(), "tenant_id": ev.tenantID.String(), "node_id": nodeID.String(),
					"state": "stopped"}), &rootDiskGib); err != nil &&
				!errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}

		payload := ev.payload
		if kind == "vm.reset_password" {
			payload, err = decryptSensitiveValue(a.sensitiveDataKey, payload)
			if err != nil {
				return nil, err
			}
		}
		if kind == "vm.reinstall" {
			payload, err = a.enrichReinstallPayload(ctx, tx, ev.payload, rootDiskGib,
				ev.tenantID.String(), nodeID)
			if err != nil {
				return nil, err
			}
		}
		// NAT 任务和 purge 都携带节点级全量快照，避免清理 VM 时留下 DNAT 规则。
		if kind == "vm.nat" || kind == "vm.purge" {
			snapshot, nerr := a.enrichNATPayload(ctx, tx, nodeID)
			if nerr != nil {
				return nil, nerr
			}
			if snapshot != nil {
				if kind == "vm.nat" {
					payload = snapshot
				} else {
					payload = snapshot
					for field, value := range map[string]string{
						"event_id": ev.id.String(),
						"task_id":  ev.taskID.String(),
						"vm_id":    vmUUID.String(),
					} {
						payload, err = mergePayloadField(payload, field, value)
						if err != nil {
							return nil, err
						}
					}
				}
			}
		}
		// v0.9.1：为其余 kind 补齐 Agent 执行所需的派生字段（MAC / 目标地址 /
		// 卷路径 / 镜像下载信息）。缺字段时 Agent 会确定性失败并回报，
		// 这里只在能解析出来时补，解析失败保持原 payload。
		if enrichment, eerr := a.enrichCommandPayload(ctx, tx, kind, ev.tenantID.String(),
			nodeID, vmUUID, payload); eerr != nil {
			return nil, eerr
		} else if enrichment != nil {
			payload = enrichment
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
//
// 新任务只解析已选定的节点镜像，旧任务兼容按名称查找。两种路径都显式限定租户。
func (a *API) enrichReinstallPayload(ctx context.Context, tx *sql.Tx, payload []byte,
	rootDiskGib sql.NullInt64, tenantID string, nodeID uuid.UUID) ([]byte, error) {
	var body reinstallCommand
	if !rootDiskGib.Valid || rootDiskGib.Int64 <= 0 || json.Unmarshal(payload, &body) != nil {
		return payload, nil // 非 JSON/旧格式：原样下发，Agent 侧报参数错误
	}
	var ref imageRef
	switch {
	case body.LocalImageID != "":
		err := row(ctx, tx, query.Select("storage_ref", "os_type").From("kvmcloud_core.local_images").
			Where(sq.Eq{"id": body.LocalImageID, "name": body.ImageSourceName,
				"node_id": nodeID.String(), "pull_state": "available"}).
			Where(sq.Or{sq.Eq{"tenant_id": nil}, sq.Eq{"tenant_id": tenantID}}).
			Where("storage_ref IS NOT NULL AND size_bytes IS NOT NULL"), &ref.PoolRef, &ref.OSType)
		if errors.Is(err, sql.ErrNoRows) {
			return payload, nil
		}
		if err != nil {
			return nil, err
		}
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
			Where(sq.Eq{"li.node_id": nodeID.String()}).
			// 租户边界：平台级镜像（tenant_id IS NULL）或本租户的镜像。
			Where("(li.tenant_id IS NULL OR li.tenant_id::text = ?)", tenantID).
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
		ref.AllowDomains = pgTextArray(domains)
	case body.ImageID != "":
		var storageRef, sha sql.NullString
		err := row(ctx, tx, query.Select("storage_ref", "encode(artifact_sha256, 'hex')").
			From("kvmcloud_core.images").
			Where(sq.Eq{"id": body.ImageID}).
			// 同 M-10：镜像归属租户边界（平台公共或本租户）。
			Where("(tenant_id IS NULL OR tenant_id::text = ?)", tenantID).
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
	merged, err := mergePayloadField(payload, "root_disk_gib", rootDiskGib.Int64)
	if err != nil {
		return nil, err
	}
	return mergePayloadField(merged, "image", ref)
}

// natMaxMappings 节点级 NAT 快照上限（与 agentlib.maxNATMappings 一致）。
const natMaxMappings = 256

// natSnapshotPayload 下发给 Agent 的节点级全量 NAT 快照（声明式收敛）。
type natSnapshotPayload struct {
	Mode     string           `json:"mode"`
	WANIFace string           `json:"wan_iface"`
	PublicIP string           `json:"public_ip"`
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
	err := row(ctx, tx, query.Select("network_mode", "COALESCE(host(public_ip), '')", "wan_iface").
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
		"COALESCE(host(n.private_ipv4), '')", "pf.state").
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
	ok, unknown bool, errText, vmState string, imageResults ...imagePullResult) error {
	if unknown && ok {
		return &AgentCommandError{Status: http.StatusBadRequest, Code: "invalid_command_outcome"}
	}
	var imageResult imagePullResult
	if len(imageResults) > 0 {
		imageResult = imageResults[0]
	}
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
	if _, err = tx.ExecContext(ctx, "SELECT set_config('app.node_id', $1, true)", nodeID.String()); err != nil {
		return err
	}
	if !published {
		return &AgentCommandError{Status: 404, Code: "command_not_found"}
	}

	var kind, vmID string
	var taskTenant uuid.UUID
	err = row(ctx, tx, query.Select("kind", "COALESCE(vm_id::text, '')", "tenant_id").From("kvmcloud_core.tasks").
		Where(sq.Eq{"id": taskID.String()}).
		Where("state IN ('pending','running','unknown')"), &kind, &vmID, &taskTenant)
	if errors.Is(err, sql.ErrNoRows) {
		// 任务已终态（重复回报）：事件已发布，幂等成功。
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", taskTenant.String()); err != nil {
		return err
	}
	var commandPayload []byte
	switch kind {
	case "vm.resize", "vm.migrate", "image.pull", "vm.create", "vm.reinstall", "volume.snapshot":
		if err = row(ctx, tx, query.Select("payload").From("kvmcloud_core.outbox_events").
			Where(sq.Eq{"id": eventID.String(), "task_id": taskID.String(), "node_id": nodeID.String()}),
			&commandPayload); err != nil {
			return err
		}
	}

	newState, progress := "succeeded", 100
	if unknown {
		if kind != "vm.migrate" {
			return &AgentCommandError{Status: http.StatusBadRequest, Code: "invalid_command_outcome"}
		}
		newState, progress = "unknown", 0
	} else if !ok {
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
	if kind == "vm.nat" || (kind == "vm.purge" && ok) {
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
	if kind == "image.pull" {
		if err = a.convergeImagePull(ctx, tx, nodeID, commandPayload, imageResult, ok, errText); err != nil {
			return err
		}
	} else if kind == "vm.create" && createPayloadHasLocalImage(commandPayload) {
		ready := imageResult.StorageRef != "" && imageResult.SizeBytes > 0 &&
			validSHA256(imageResult.ObservedSHA256)
		if ok && !ready {
			return &AgentCommandError{Status: http.StatusBadRequest, Code: "invalid_image_pull_result"}
		}
		if err = a.convergeImagePull(ctx, tx, nodeID, commandPayload, imageResult, ready, errText); err != nil {
			return err
		}
	}
	// —— v0.9.1：其余任务类型的成功/失败收敛 ——
	// 没有这里，Agent 执行成功后业务数据仍停在中间态（resizing 永不结束、
	// 快照永远 creating、镜像永远 pending、回收站永不置 deleted）。
	if !unknown && (vmID != "" || kind == "volume.snapshot") {
		if err = a.convergeKindStates(ctx, tx, taskTenant, kind, vmID, nodeID, commandPayload, ok, vmState); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func createPayloadHasLocalImage(payload []byte) bool {
	var command struct {
		LocalImageID string `json:"local_image_id"`
	}
	return json.Unmarshal(payload, &command) == nil && command.LocalImageID != ""
}

func (a *API) convergeImagePull(ctx context.Context, tx *sql.Tx, nodeID uuid.UUID,
	payload []byte, result imagePullResult, ok bool, errText string) error {
	var command struct {
		LocalImageID string `json:"local_image_id"`
	}
	if err := json.Unmarshal(payload, &command); err != nil || command.LocalImageID == "" {
		return errors.New("invalid image pull command payload")
	}
	if ok {
		imageID, err := uuid.Parse(command.LocalImageID)
		if err != nil ||
			!plausibleImageSize(result.SizeBytes) ||
			!validSHA256(result.ObservedSHA256) ||
			result.StorageRef != "images/"+imageID.String()+".qcow2" {
			return errors.New("invalid image pull result")
		}
		updated, err := changed(exec(ctx, tx, query.Update("kvmcloud_core.local_images").
			Set("storage_ref", result.StorageRef).
			Set("size_bytes", result.SizeBytes).
			Set("observed_sha256", strings.ToLower(result.ObservedSHA256)).
			Set("observed_version", sq.Expr("desired_version")).
			Set("pull_state", "available").
			Set("error_code", nil).
			Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": command.LocalImageID, "node_id": nodeID.String()}).
			Where(sq.Eq{"pull_state": "pending"})))
		if err != nil {
			return err
		}
		if !updated {
			return errors.New("image pull target changed")
		}
		return nil
	}
	_, err := exec(ctx, tx, query.Update("kvmcloud_core.local_images").
		Set("pull_state", "failed").
		Set("error_code", sanitizeErrorCode(false, errText)).
		Set("updated_at", sq.Expr("now()")).
		Where(sq.Eq{"id": command.LocalImageID, "node_id": nodeID.String()}).
		Where(sq.Eq{"pull_state": "pending"}))
	return err
}

func priorVMState(payload []byte, key string) string {
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil {
		return "running"
	}
	var state string
	if json.Unmarshal(fields[key], &state) != nil {
		return "running"
	}
	switch state {
	case "running", "stopped", "error":
		return state
	default:
		return "running"
	}
}

func (a *API) convergeMigration(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID,
	vmID string, reportingNode uuid.UUID, payload []byte, ok bool) error {
	var command struct {
		SourceNodeID string `json:"source_node_id"`
		TargetNodeID string `json:"target_node_id"`
		SourceState  string `json:"source_state"`
	}
	if err := json.Unmarshal(payload, &command); err != nil {
		return fmt.Errorf("invalid migration command payload: %w", err)
	}
	sourceNode, sourceErr := uuid.Parse(command.SourceNodeID)
	targetNode, targetErr := uuid.Parse(command.TargetNodeID)
	if sourceErr != nil || targetErr != nil || sourceNode != reportingNode || sourceNode == targetNode {
		return errors.New("migration command node mismatch")
	}
	sourceState := command.SourceState
	if sourceState != "running" && sourceState != "stopped" {
		return errors.New("invalid migration source state")
	}

	var currentNode string
	var vcpus, memoryMiB, diskGiB int64
	if err := row(ctx, tx, query.Select("node_id", "vcpus", "memory_mib", "root_disk_gib").
		From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String(), "state": "migrating"}).
		Suffix("FOR UPDATE"), &currentNode, &vcpus, &memoryMiB, &diskGiB); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if currentNode != sourceNode.String() {
		return errors.New("migration VM is not on its source node")
	}
	var minKbps int64
	if err := row(ctx, tx, query.Select("COALESCE(bp.min_kbps, 0)").
		From("kvmcloud_core.vm_nics n").
		LeftJoin("kvmcloud_core.bandwidth_policies bp ON bp.nic_id = n.id AND bp.tenant_id = n.tenant_id").
		Where(sq.Eq{"n.vm_id": vmID, "n.tenant_id": tenantID.String(), "n.primary_nic": true}).
		Limit(1), &minKbps); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	accountingNode := sourceNode.String()
	if !ok {
		accountingNode = targetNode.String()
	}
	result, err := exec(ctx, tx, query.Update("kvmcloud_core.nodes").
		Set("used_vcpus", sq.Expr("used_vcpus - ?", vcpus)).
		Set("used_memory_mib", sq.Expr("used_memory_mib - ?", memoryMiB)).
		Set("used_disk_gib", sq.Expr("used_disk_gib - ?", diskGiB)).
		Set("used_min_kbps", sq.Expr("used_min_kbps - ?", minKbps)).
		Where(sq.Eq{"id": accountingNode}).
		Where(sq.Expr("used_vcpus >= ?", vcpus)).
		Where(sq.Expr("used_memory_mib >= ?", memoryMiB)).
		Where(sq.Expr("used_disk_gib >= ?", diskGiB)).
		Where(sq.Expr("used_min_kbps >= ?", minKbps)))
	if updated, changeErr := changed(result, err); changeErr != nil {
		return changeErr
	} else if !updated {
		return errors.New("migration node ledger invariant violated")
	}

	if !ok {
		result, err = exec(ctx, tx, query.Update("kvmcloud_core.vms").
			Set("state", sourceState).
			Set("observed_version", sq.Expr("desired_version")).
			Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String(),
				"node_id": sourceNode.String(), "state": "migrating"}))
		if updated, changeErr := changed(result, err); changeErr != nil {
			return changeErr
		} else if !updated {
			return errors.New("migration VM state changed before rollback")
		}
		return nil
	}

	if _, err = tx.ExecContext(ctx, "SELECT set_config('app.migration_target_node', $1, true)",
		targetNode.String()); err != nil {
		return err
	}
	result, err = exec(ctx, tx, query.Update("kvmcloud_core.vms").
		Set("node_id", targetNode.String()).
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String(),
			"node_id": sourceNode.String(), "state": "migrating"}))
	if updated, changeErr := changed(result, err); changeErr != nil {
		return changeErr
	} else if !updated {
		return errors.New("migration VM node changed before commit")
	}
	if _, err = tx.ExecContext(ctx, "SELECT set_config('app.node_id', $1, true)", targetNode.String()); err != nil {
		return err
	}
	result, err = exec(ctx, tx, query.Update("kvmcloud_core.vms").
		Set("state", sourceState).
		Set("observed_version", sq.Expr("desired_version")).
		Set("updated_at", sq.Expr("now()")).
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String(),
			"node_id": targetNode.String(), "state": "migrating"}))
	if updated, changeErr := changed(result, err); changeErr != nil {
		return changeErr
	} else if !updated {
		return errors.New("migration VM state changed before commit")
	}
	return nil
}

// convergeKindStates 统一收敛各任务类型对业务表的状态影响（幂等）。
func (a *API) convergeKindStates(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID,
	kind, vmID string, nodeID uuid.UUID, payload []byte, ok bool, vmState string) error {
	switch kind {
	case "vm.reinstall":
		if !ok {
			return nil
		}
		var command reinstallCommand
		if json.Unmarshal(payload, &command) != nil || command.VMID.String() != vmID ||
			(command.ImageSourceName == "" && command.ImageID == "") || vmState != "stopped" {
			return &AgentCommandError{Status: http.StatusBadRequest, Code: "invalid_command_outcome"}
		}
		// 旧事件的 image_id 可能是本地镜像 UUID；只有目录镜像可以写入外键。
		if command.ImageSourceName != "" {
			command.ImageID = ""
		}
		updated, err := changed(exec(ctx, tx, query.Update("kvmcloud_core.vms").
			Set("image_id", nullableText(command.ImageID)).
			Set("image_source_name", nullableText(command.ImageSourceName)).
			Set("observed_version", sq.Expr("desired_version")).
			Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": vmID, "node_id": nodeID.String(), "tenant_id": tenantID.String(), "state": "stopped"})))
		if err != nil {
			return err
		}
		if !updated {
			return errors.New("reinstall target changed")
		}
		return nil

	case "vm.resize":
		update := query.Update("kvmcloud_core.vms").
			Set("state", priorVMState(payload, "previous_state")).
			Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
			Where(sq.Eq{"state": "resizing"})
		if ok {
			update = update.Set("observed_version", sq.Expr("desired_version"))
		}
		_, err := exec(ctx, tx, update)
		return err

	case "vm.migrate":
		return a.convergeMigration(ctx, tx, tenantID, vmID, nodeID, payload, ok)

	case "vm.recycle":
		update := query.Update("kvmcloud_core.vms").
			Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
			Where(sq.Eq{"state": "recycling"})
		if ok {
			update = update.Set("state", "deleted")
		} else {
			update = update.Set("state", "error").
				Set("pre_delete_state", "").Set("deleted_at", nil).Set("purge_after", nil)
		}
		_, err := exec(ctx, tx, update)
		return err

	case "vm.restore":
		if !ok {
			// 恢复失败：留在回收站（recycled 语义由 deleted 表达）。
			_, err := exec(ctx, tx, query.Update("kvmcloud_core.vms").
				Set("state", "deleted").Set("updated_at", sq.Expr("now()")).
				Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
				Where(sq.Eq{"state": "restoring"}))
			return err
		}
		if vmState != "running" && vmState != "stopped" {
			return &AgentCommandError{Status: http.StatusBadRequest, Code: "invalid_command_outcome"}
		}
		_, err := exec(ctx, tx, query.Update("kvmcloud_core.vms").
			Set("state", vmState).
			Set("pre_delete_state", "").Set("deleted_at", nil).Set("purge_after", nil).
			Set("observed_version", sq.Expr("desired_version")).
			Set("updated_at", sq.Expr("now()")).
			Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
			Where(sq.Eq{"state": "restoring"}))
		return err

	case "vm.purge":
		if !ok {
			// Retry from the failed task's timestamp, never extend the restore window.
			_, err := exec(ctx, tx, query.Update("kvmcloud_core.vms").
				Set("state", "deleted").
				Set("updated_at", sq.Expr("now()")).
				Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
				Where(sq.Eq{"state": "purging"}))
			return err
		}
		return a.finalizeVMPurge(ctx, tx, tenantID, vmID)

	case "volume.snapshot":
		return convergeSnapshotState(ctx, tx, tenantID, payload, ok)
	}
	return nil
}

// 快照任务按卷互斥，但同租户可以有多个卷同时在执行。目标必须来自已核对的原始事件。
func convergeSnapshotState(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, payload []byte, ok bool) error {
	var command struct {
		VolumeID   uuid.UUID `json:"volume_id"`
		SnapshotID uuid.UUID `json:"snapshot_id"`
		Action     string    `json:"action"`
	}
	if err := json.Unmarshal(payload, &command); err != nil || command.VolumeID == uuid.Nil || command.SnapshotID == uuid.Nil {
		return errors.New("invalid snapshot command payload")
	}
	from, to := "creating", "available"
	switch command.Action {
	case "", "create":
	case "delete":
		from, to = "deleting", "deleted"
	default:
		return errors.New("invalid snapshot action")
	}
	if !ok {
		to = "error"
	}
	updated, err := changed(exec(ctx, tx, query.Update("kvmcloud_core.volume_snapshots").
		Set("state", to).
		Where(sq.Eq{"id": command.SnapshotID.String(), "tenant_id": tenantID.String(),
			"volume_id": command.VolumeID.String(), "state": from})))
	if err != nil {
		return err
	}
	if !updated {
		return errors.New("snapshot target changed")
	}
	return nil
}

func (a *API) finalizeVMPurge(ctx context.Context, tx *sql.Tx, tenantID uuid.UUID, vmID string) error {
	var nodeID string
	var vcpus, memoryMiB, diskGiB int64
	if err := row(ctx, tx, query.Select("node_id", "vcpus", "memory_mib", "root_disk_gib").
		From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String(), "state": "purging"}).
		Suffix("FOR UPDATE"), &nodeID, &vcpus, &memoryMiB, &diskGiB); err != nil {
		return err
	}
	var resourcesAccounted bool
	if err := row(ctx, tx, query.Select("count(*) > 0").
		From("kvmcloud_core.resource_reservations").
		Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String()}).
		Where(sq.NotEq{"state": "released"}),
		&resourcesAccounted); err != nil {
		return err
	}

	poolGuarantees := make(map[string]int64)
	if resourcesAccounted {
		poolRows, err := tx.QueryContext(ctx, `SELECT bp.shared_pool_id::text, COALESCE(sum(bp.min_kbps), 0)
FROM kvmcloud_core.vm_nics n
JOIN kvmcloud_core.bandwidth_policies bp ON bp.nic_id = n.id AND bp.tenant_id = n.tenant_id
WHERE n.vm_id = $1 AND n.tenant_id = $2 AND bp.shared_pool_id IS NOT NULL
	GROUP BY bp.shared_pool_id`, vmID, tenantID.String())
		if err != nil {
			return err
		}
		for poolRows.Next() {
			var poolID string
			var amount int64
			if err = poolRows.Scan(&poolID, &amount); err != nil {
				poolRows.Close()
				return err
			}
			poolGuarantees[poolID] = amount
		}
		if err = poolRows.Err(); err != nil {
			poolRows.Close()
			return err
		}
		poolRows.Close()
	}
	var minKbps int64
	if resourcesAccounted {
		if err := row(ctx, tx, query.Select("COALESCE(sum(bp.min_kbps), 0)").
			From("kvmcloud_core.vm_nics n").
			Join("kvmcloud_core.bandwidth_policies bp ON bp.nic_id = n.id AND bp.tenant_id = n.tenant_id").
			Where(sq.Eq{"n.vm_id": vmID, "n.tenant_id": tenantID.String()}), &minKbps); err != nil {
			return err
		}
	}

	poolLeases := make(map[string]int64)
	leaseRows, err := tx.QueryContext(ctx, `SELECT bl.pool_id::text, COALESCE(sum(bl.borrowed_kbps), 0)
FROM kvmcloud_core.vm_nics n
JOIN kvmcloud_core.bandwidth_policies bp ON bp.nic_id = n.id AND bp.tenant_id = n.tenant_id
JOIN kvmcloud_core.bandwidth_leases bl ON bl.policy_id = bp.id AND bl.tenant_id = bp.tenant_id
WHERE n.vm_id = $1 AND n.tenant_id = $2 AND bl.state <> 'expired'
GROUP BY bl.pool_id`, vmID, tenantID.String())
	if err != nil {
		return err
	}
	for leaseRows.Next() {
		var poolID string
		var amount int64
		if err = leaseRows.Scan(&poolID, &amount); err != nil {
			leaseRows.Close()
			return err
		}
		poolLeases[poolID] = amount
	}
	if err = leaseRows.Err(); err != nil {
		leaseRows.Close()
		return err
	}
	leaseRows.Close()

	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.bandwidth_leases bl").
		Set("state", "expired").
		Where("bl.policy_id IN (SELECT bp.id FROM kvmcloud_core.bandwidth_policies bp "+
			"JOIN kvmcloud_core.vm_nics n ON n.id = bp.nic_id "+
			"WHERE n.vm_id = ? AND n.tenant_id = ?)", vmID, tenantID.String()).
		Where("bl.state <> 'expired'")); err != nil {
		return err
	}
	for poolID, guaranteed := range poolGuarantees {
		result, updateErr := exec(ctx, tx, query.Update("kvmcloud_core.shared_bandwidth_pools").
			Set("guaranteed_kbps", sq.Expr("GREATEST(guaranteed_kbps - ?, 0)", guaranteed)).
			Set("leased_kbps", sq.Expr("GREATEST(leased_kbps - ?, 0)", poolLeases[poolID])).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"id": poolID, "tenant_id": tenantID.String()}))
		if updated, changeErr := changed(result, updateErr); changeErr != nil {
			return changeErr
		} else if !updated {
			return fmt.Errorf("purge bandwidth pool disappeared")
		}
	}
	for poolID, leased := range poolLeases {
		if _, exists := poolGuarantees[poolID]; exists {
			continue
		}
		result, updateErr := exec(ctx, tx, query.Update("kvmcloud_core.shared_bandwidth_pools").
			Set("leased_kbps", sq.Expr("GREATEST(leased_kbps - ?, 0)", leased)).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"id": poolID, "tenant_id": tenantID.String()}))
		if updated, changeErr := changed(result, updateErr); changeErr != nil {
			return changeErr
		} else if !updated {
			return fmt.Errorf("purge bandwidth pool disappeared")
		}
	}
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.bandwidth_policies").
		Set("min_kbps", int64(0)).Set("shared_pool_id", nil).
		Set("desired_version", sq.Expr("desired_version + 1")).
		Where("nic_id IN (SELECT id FROM kvmcloud_core.vm_nics WHERE vm_id = ? AND tenant_id = ?)",
			vmID, tenantID.String())); err != nil {
		return err
	}
	// Agent 只清理受管目录。独立数据盘解除挂载，保留其快照和异常状态。
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.volumes").
		Set("vm_id", nil).
		Set("state", sq.Expr("CASE WHEN state = 'attached' THEN 'available' ELSE state END")).
		Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String(), "node_id": nodeID, "role": "data"}).
		Where(sq.NotEq{"state": "deleted"})); err != nil {
		return err
	}
	managedRoot := sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String(), "node_id": nodeID,
		"role": "root", "backend": "qcow2"}
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.volumes").
		Set("state", "deleted").
		Where(managedRoot).Where("backend_ref = id::text").
		Where(sq.NotEq{"state": "deleted"})); err != nil {
		return err
	}
	// 托管根盘的内置快照随磁盘一起清除，不能继续占用租户的快照名额。
	roots := sq.Select("id").From("kvmcloud_core.volumes").Where(managedRoot).Where("backend_ref = id::text")
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.volume_snapshots").
		Set("state", "deleted").
		Where(sq.Eq{"tenant_id": tenantID.String()}).
		Where(sq.NotEq{"state": "deleted"}).
		Where(sq.Expr("volume_id IN (?)", roots))); err != nil {
		return err
	}
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.resource_reservations").
		Set("state", "released").Set("released_at", sq.Expr("now()")).
		Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String()}).
		Where(sq.NotEq{"state": "released"})); err != nil {
		return err
	}
	if resourcesAccounted {
		result, err := exec(ctx, tx, query.Update("kvmcloud_core.nodes").
			Set("used_vcpus", sq.Expr("GREATEST(used_vcpus - ?, 0)", vcpus)).
			Set("used_memory_mib", sq.Expr("GREATEST(used_memory_mib - ?, 0)", memoryMiB)).
			Set("used_disk_gib", sq.Expr("GREATEST(used_disk_gib - ?, 0)", diskGiB)).
			Set("used_min_kbps", sq.Expr("GREATEST(used_min_kbps - ?, 0)", minKbps)).
			Where(sq.Eq{"id": nodeID}))
		if updated, changeErr := changed(result, err); changeErr != nil {
			return changeErr
		} else if !updated {
			return fmt.Errorf("purge node disappeared")
		}
		result, err = exec(ctx, tx, query.Update("kvmcloud_core.tenant_quotas").
			Set("used_vms", sq.Expr("GREATEST(used_vms - 1, 0)")).
			Set("used_vcpus", sq.Expr("GREATEST(used_vcpus - ?, 0)", vcpus)).
			Set("used_memory_mib", sq.Expr("GREATEST(used_memory_mib - ?, 0)", memoryMiB)).
			Set("used_disk_gib", sq.Expr("GREATEST(used_disk_gib - ?, 0)", diskGiB)).
			Set("used_min_kbps", sq.Expr("GREATEST(used_min_kbps - ?, 0)", minKbps)).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"tenant_id": tenantID.String()}))
		if updated, changeErr := changed(result, err); changeErr != nil {
			return changeErr
		} else if !updated {
			return fmt.Errorf("purge tenant quota disappeared")
		}
	}
	// 结算依赖 NIC 和策略，历史租约、转发也引用它们。仅清空地址即可释放唯一索引。
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.vm_nics").
		Set("private_ipv4", nil).Set("private_ipv6", nil).
		Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String()})); err != nil {
		return err
	}
	result, err := exec(ctx, tx, query.Update("kvmcloud_core.vms").
		Set("state", "recycled").Set("pre_delete_state", "").
		Set("observed_version", sq.Expr("desired_version")).
		Set("updated_at", sq.Expr("now()")).
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String(), "state": "purging"}))
	if updated, changeErr := changed(result, err); changeErr != nil {
		return changeErr
	} else if !updated {
		return fmt.Errorf("purging VM state changed")
	}
	return nil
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

	// 失败：先取规格与节点账本（用于对称释放受理时的资源扣减）。
	var nodeID string
	var vcpus, memMiB, diskGiB, minKbps int64
	err := row(ctx, tx, query.Select("node_id", "vcpus", "memory_mib", "root_disk_gib").
		From("kvmcloud_core.vms").
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
		Suffix("FOR UPDATE"), &nodeID, &vcpus, &memMiB, &diskGiB)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // VM 已被删除：无需收敛
	}
	if err != nil {
		return err
	}
	// 带宽策略通过 VM NIC 关联；失败建机时租户/节点以及共享池账本都要回滚。
	if err := row(ctx, tx, query.Select("COALESCE(sum(bp.min_kbps), 0)").
		From("kvmcloud_core.vm_nics n").
		Join("kvmcloud_core.bandwidth_policies bp ON bp.nic_id = n.id AND bp.tenant_id = n.tenant_id").
		Where(sq.Eq{"n.vm_id": vmID, "n.tenant_id": tenantID.String()}), &minKbps); err != nil {
		return err
	}
	poolGuarantees := make(map[string]int64)
	poolRows, err := tx.QueryContext(ctx, `SELECT bp.shared_pool_id::text, COALESCE(sum(bp.min_kbps), 0)
FROM kvmcloud_core.vm_nics n
JOIN kvmcloud_core.bandwidth_policies bp ON bp.nic_id = n.id AND bp.tenant_id = n.tenant_id
WHERE n.vm_id = $1 AND n.tenant_id = $2 AND bp.shared_pool_id IS NOT NULL
GROUP BY bp.shared_pool_id`, vmID, tenantID.String())
	if err != nil {
		return err
	}
	for poolRows.Next() {
		var poolID string
		var amount int64
		if err = poolRows.Scan(&poolID, &amount); err != nil {
			poolRows.Close()
			return err
		}
		poolGuarantees[poolID] = amount
	}
	if err = poolRows.Err(); err != nil {
		poolRows.Close()
		return err
	}
	poolRows.Close()
	result, err := exec(ctx, tx, query.Update("kvmcloud_core.vms").
		Set("state", "error").Set("updated_at", sq.Expr("now()")).
		Where(sq.Eq{"id": vmID, "tenant_id": tenantID.String()}).
		Where(sq.Eq{"state": "creating"}))
	if updated, changeErr := changed(result, err); changeErr != nil {
		return changeErr
	} else if !updated {
		return nil
	}
	result, err = exec(ctx, tx, query.Update("kvmcloud_core.nodes").
		Set("used_vcpus", sq.Expr("GREATEST(used_vcpus - ?, 0)", vcpus)).
		Set("used_memory_mib", sq.Expr("GREATEST(used_memory_mib - ?, 0)", memMiB)).
		Set("used_disk_gib", sq.Expr("GREATEST(used_disk_gib - ?, 0)", diskGiB)).
		Set("used_min_kbps", sq.Expr("GREATEST(used_min_kbps - ?, 0)", minKbps)).
		Where(sq.Eq{"id": nodeID}))
	if updated, changeErr := changed(result, err); changeErr != nil {
		return changeErr
	} else if !updated {
		return fmt.Errorf("failed-create node disappeared")
	}
	result, err = exec(ctx, tx, query.Update("kvmcloud_core.tenant_quotas").
		Set("used_vms", sq.Expr("GREATEST(used_vms - 1, 0)")).
		Set("used_vcpus", sq.Expr("GREATEST(used_vcpus - ?, 0)", vcpus)).
		Set("used_memory_mib", sq.Expr("GREATEST(used_memory_mib - ?, 0)", memMiB)).
		Set("used_disk_gib", sq.Expr("GREATEST(used_disk_gib - ?, 0)", diskGiB)).
		Set("used_min_kbps", sq.Expr("GREATEST(used_min_kbps - ?, 0)", minKbps)).
		Set("version", sq.Expr("version + 1")).
		Where(sq.Eq{"tenant_id": tenantID.String()}))
	if updated, changeErr := changed(result, err); changeErr != nil {
		return changeErr
	} else if !updated {
		return fmt.Errorf("failed-create tenant quota disappeared")
	}
	for poolID, amount := range poolGuarantees {
		if _, err = exec(ctx, tx, query.Update("kvmcloud_core.shared_bandwidth_pools").
			Set("guaranteed_kbps", sq.Expr("GREATEST(guaranteed_kbps - ?, 0)", amount)).
			Set("version", sq.Expr("version + 1")).
			Where(sq.Eq{"id": poolID, "tenant_id": tenantID.String()})); err != nil {
			return err
		}
	}
	if _, err = exec(ctx, tx, query.Update("kvmcloud_core.bandwidth_policies").
		Set("min_kbps", int64(0)).Set("shared_pool_id", nil).
		Set("desired_version", sq.Expr("desired_version + 1")).
		Where(sq.Eq{"tenant_id": tenantID.String()}).
		Where("nic_id IN (SELECT id FROM kvmcloud_core.vm_nics WHERE vm_id = ? AND tenant_id = ?)",
			vmID, tenantID.String())); err != nil {
		return err
	}
	// 节点预留同步释放（purpose=create 的那条），保留释放记录供 purge 判断。
	_, err = exec(ctx, tx, query.Update("kvmcloud_core.resource_reservations").
		Set("state", "released").Set("released_at", sq.Expr("now()")).
		Where(sq.Eq{"vm_id": vmID, "tenant_id": tenantID.String(), "purpose": "create"}).
		Where(sq.NotEq{"state": "released"}))
	return err
}

// enrichCommandPayload 为各任务类型补齐 Agent 执行所需的派生字段。
//
// 为什么要富化：控制面创建任务时只写声明式标识（可审计、无秘密），而 Agent
// 需要的是"可执行参数"——网卡 MAC（定位 tap）、迁移目标 libvirt URI、
// 卷的本地路径、镜像下载地址与白名单。这些只能在领取时从库中派生。
//
// 返回 nil 表示无需富化或解析不到（Agent 侧会确定性失败）。
func (a *API) enrichCommandPayload(ctx context.Context, tx *sql.Tx, kind, tenantID string,
	nodeID, vmID uuid.UUID, payload []byte) ([]byte, error) {
	switch kind {
	case "vm.bandwidth", "vm.security":
		// 需要主 NIC 的 MAC（Agent 用它定位 tap 设备）。
		if vmID == uuid.Nil {
			return nil, nil
		}
		var mac sql.NullString
		err := row(ctx, tx, query.Select("mac::text").From("kvmcloud_core.vm_nics").
			Where(sq.Eq{"vm_id": vmID.String(), "tenant_id": tenantID}).
			OrderBy("primary_nic DESC").Limit(1), &mac)
		if errors.Is(err, sql.ErrNoRows) || !mac.Valid {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return mergePayloadField(payload, "mac", mac.String)

	case "vm.migrate":
		// 目标节点 → libvirt 连接 URI。需要目标节点的管理地址；core.nodes 目前
		// 只有 hostname，故用 hostname 作为主机名（qemu+ssh 由 Agent 侧免密通道承载）。
		var body struct {
			TargetNodeID string `json:"target_node_id"`
		}
		if json.Unmarshal(payload, &body) != nil || body.TargetNodeID == "" {
			return nil, nil
		}
		var hostname string
		err := row(ctx, tx, query.Select("hostname").From("kvmcloud_core.nodes").
			Where(sq.Eq{"id": body.TargetNodeID}), &hostname)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if hostname == "" {
			return nil, nil
		}
		return mergePayloadField(payload, "target_uri", "qemu+ssh://"+hostname+"/system")

	case "volume.snapshot":
		var body struct {
			VolumeID   uuid.UUID `json:"volume_id"`
			SnapshotID uuid.UUID `json:"snapshot_id"`
		}
		if json.Unmarshal(payload, &body) != nil || body.VolumeID == uuid.Nil || body.SnapshotID == uuid.Nil {
			return nil, nil
		}
		var backend, backendRef, role, rootVMID string
		err := row(ctx, tx, query.Select("backend", "backend_ref", "role", "COALESCE(vm_id::text, '')").
			From("kvmcloud_core.volumes").
			Where(sq.Eq{"id": body.VolumeID.String(), "tenant_id": tenantID, "node_id": nodeID.String()}).
			Where(sq.NotEq{"state": "deleted"}),
			&backend, &backendRef, &role, &rootVMID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out, err := mergePayloadField(payload, "backend", backend)
		if err != nil {
			return nil, err
		}
		// CreateVM 用卷 UUID 标记托管根盘，磁盘实际路径由节点按 VM ID 解析。
		if backend == "qcow2" && role == "root" && backendRef == body.VolumeID.String() {
			if out, err = mergePayloadField(out, "root_vm_id", rootVMID); err != nil {
				return nil, err
			}
		}
		if out, err = mergePayloadField(out, "volume_ref", backendRef); err != nil {
			return nil, err
		}
		return mergePayloadField(out, "snapshot_name", body.SnapshotID.String())

	case "image.pull", "vm.create":
		// 本地镜像拉取：从 remote_images + image_sources 解析下载地址与白名单。
		var body struct {
			LocalImageID string `json:"local_image_id"`
		}
		if json.Unmarshal(payload, &body) != nil || body.LocalImageID == "" {
			return nil, nil
		}
		var url, sha, format sql.NullString
		var sizeLimit sql.NullInt64
		var domains []byte
		var name sql.NullString
		err := row(ctx, tx, query.Select(
			"r.download_url", "r.sha256", "r.format", "s.egress_bytes_limit",
			"s.domain_allowlist", "li.name").
			From("kvmcloud_core.local_images li").
			Join("kvmcloud_core.remote_images r ON r.id = li.remote_image_id").
			Join("kvmcloud_core.image_sources s ON s.id = li.source_id").
			Where(sq.Eq{"li.id": body.LocalImageID, "li.node_id": nodeID.String()}),
			&url, &sha, &format, &sizeLimit, &domains, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		allow := pgTextArray(domains)
		if kind == "vm.create" {
			image := map[string]any{
				"url": url.String, "sha256": sha.String, "format": format.String,
				"size_limit": sizeLimit.Int64, "name": name.String, "allow_domains": allow,
			}
			return mergePayloadField(payload, "image_pull", image)
		}
		out := payload
		if out, err = mergePayloadField(out, "url", url.String); err != nil {
			return nil, err
		}
		if out, err = mergePayloadField(out, "sha256", sha.String); err != nil {
			return nil, err
		}
		if out, err = mergePayloadField(out, "format", format.String); err != nil {
			return nil, err
		}
		if out, err = mergePayloadField(out, "size_limit", sizeLimit.Int64); err != nil {
			return nil, err
		}
		if out, err = mergePayloadField(out, "name", name.String); err != nil {
			return nil, err
		}
		return mergePayloadField(out, "allow_domains", allow)
	}
	return nil, nil
}

// convergeNATStates 收敛某节点公网 IP 下的端口映射状态。
//
// 判据：Agent 已按节点级快照重建 nft 表——快照包含 pending+active 全集，
// 因此成功时 pending 可安全置 active（规则确已生效）；deleting 置 deleted
// （已从表中移除）。失败时只把 pending 置 error（规则未生效），active 保持
// 原状（旧规则可能仍在，避免误报失效）。
func (a *API) convergeNATStates(ctx context.Context, tx *sql.Tx, nodeID uuid.UUID, ok bool) error {
	// 由外层 UPDATE 统一为子查询和状态参数编号。
	publicIPs := sq.Select("id").From("kvmcloud_core.public_ips").
		Where(sq.Eq{"gateway_node_id": nodeID.String()})
	transition := func(from, to string) error {
		_, err := exec(ctx, tx, query.Update("kvmcloud_core.port_forwardings").
			Set("state", to).
			Where(sq.Eq{"state": from}).
			Where(sq.Expr("public_ip_id IN (?)", publicIPs)))
		return err
	}
	if !ok {
		return transition("pending", "error")
	}
	if err := transition("pending", "active"); err != nil {
		return err
	}
	return transition("deleting", "deleted")
}

// agentErrorRe 仅保留机器可读字符的错误码白名单。
var agentErrorRe = regexp.MustCompile(`[^a-z0-9_]+`)
var sha256ResultRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validSHA256(value string) bool {
	return sha256ResultRe.MatchString(strings.ToLower(value))
}

// plausibleImageSize 镜像产物的合理大小下界（v1.0.0）。
//
// 之前只校验 size_bytes > 0，于是镜像源返回的 302/404 错误页（几 KB）也能
// 被登记成 available，之后建机直接失败、还会长期占着节点磁盘。下限取 1 MiB
// （最小可用发行版镜像也在数十 MB）。
//
// 不设上限：大镜像（数十 GB 的整盘镜像）是正常需求，宁可多占磁盘也不误拒。
const minPlausibleImageBytes int64 = 1 << 20

func plausibleImageSize(size int64) bool {
	return size >= minPlausibleImageBytes
}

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
		EventID         string `json:"event_id"`
		TaskID          string `json:"task_id"`
		OK              bool   `json:"ok"`
		Unknown         bool   `json:"unknown"`
		Error           string `json:"error"`
		VMState         string `json:"vm_state"`
		ImageStorageRef string `json:"image_storage_ref"`
		ImageSizeBytes  int64  `json:"image_size_bytes"`
		ImageSHA256     string `json:"image_sha256"`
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
		request.OK, request.Unknown, request.Error, request.VMState,
		imagePullResult{
			StorageRef:     request.ImageStorageRef,
			SizeBytes:      request.ImageSizeBytes,
			ObservedSHA256: request.ImageSHA256,
		}); err != nil {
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
