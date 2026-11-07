package coreapi

// core 节点表同步（v0.9.0）：legacy public.nodes → kvmcloud_core.nodes 桥接。
//
// 为什么需要：Agent 注册/心跳写的是 legacy public.nodes，而 coreapi 的建机
// 调度（CreateVM → candidateNode）与端口转发的 gateway_node_id 外键都挂在
// kvmcloud_core.nodes 上。两表此前完全没有桥接，core 表只有一条不可调度的
// control-plane 占位行 → 建机必然 409 capacity_unavailable。
//
// 同步策略：按 hostname 幂等 upsert（两表都有 UNIQUE(cluster_id, hostname)，
// 但 core 表的 cluster 为控制面平台集群）。cluster 优先沿用节点已有的
// cluster_id；不存在则用默认集群 ControlClusterID。
//
// 只同步"可调度"所需的列：state/schedulable/物理容量/四维超开比/last_seen_at。
// used_* 账本列不动（由 coreapi 自己的预留/释放逻辑维护）。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"

	"github.com/kvm-cloud/platform/internal/coredb"
	"github.com/kvm-cloud/platform/internal/model"
)

// SyncCoreNode 实现 grpcserver.CoreNodeSyncer。
func (a *API) SyncCoreNode(ctx context.Context, n *model.Node) error {
	if n == nil || n.Hostname == "" {
		return nil
	}
	// 物理容量必须为正（core.nodes 有 CHECK）；缺报数据时跳过，避免脏写。
	vcpus := int64(n.PhysicalVCPUs)
	if vcpus <= 0 || n.PhysicalMemMB <= 0 || n.PhysicalDiskGB <= 0 || n.PhysicalNICBwKbps <= 0 {
		return fmt.Errorf("node capacity incomplete (vcpus=%d mem=%d disk=%d nic=%d)",
			vcpus, n.PhysicalMemMB, n.PhysicalDiskGB, n.PhysicalNICBwKbps)
	}
	// 超开比落到 core 表的合法区间（1..64 / 1..8）。
	cpu := clampFloat(n.CPUOvercommitRatio, 1, 64, 4)
	mem := clampFloat(n.MemOvercommitRatio, 1, 8, 1.5)
	disk := clampFloat(n.DiskOvercommitRatio, 1, 64, 2)
	bw := clampFloat(n.BWOvercommitRatio, 1, 64, 1)

	// agent_spki_sha256 是 NOT NULL UNIQUE（32 字节）：节点未上报时用 hostname
	// 的 sha256 派生一个稳定值，保证幂等且不与其他节点冲突。
	var spki []byte
	if v, err := sha256Hex(n.Hostname); err == nil {
		spki = v
	}

	tx, err := a.DB.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", coredb.PlatformTenantID); err != nil {
		return err
	}

	// 已有行：沿用其 cluster/agent_spki，只刷新容量与在线状态。
	var existingID string
	err = tx.QueryRowContext(ctx,
		"SELECT id::text FROM kvmcloud_core.nodes WHERE hostname = $1", n.Hostname).Scan(&existingID)
	switch {
	case err == nil:
		_, err = tx.ExecContext(ctx,
			"UPDATE kvmcloud_core.nodes SET state = 'online', schedulable = true, "+
				"physical_vcpus = $1, physical_memory_mib = $2, physical_disk_gib = $3, "+
				"physical_nic_kbps = $4, cpu_ratio = $5, memory_ratio = $6, disk_ratio = $7, "+
				"bandwidth_ratio = $8, last_seen_at = now() WHERE id = $9",
			vcpus, n.PhysicalMemMB, n.PhysicalDiskGB, n.PhysicalNICBwKbps,
			cpu, mem, disk, bw, existingID)
		if err != nil {
			return fmt.Errorf("core node update: %w", err)
		}
	case errors.Is(err, sql.ErrNoRows):
		// 新节点：首次插入（cluster 用平台默认集群）。
		_, err = tx.ExecContext(ctx,
			"INSERT INTO kvmcloud_core.nodes (id, cluster_id, hostname, state, schedulable, "+
				"agent_spki_sha256, physical_vcpus, physical_memory_mib, physical_disk_gib, "+
				"physical_nic_kbps, cpu_ratio, memory_ratio, disk_ratio, bandwidth_ratio, last_seen_at) "+
				"VALUES (gen_random_uuid(), $1, $2, 'online', true, $3, $4, $5, $6, $7, $8, $9, $10, $11, now())",
			coredb.ControlClusterID, n.Hostname, spki, vcpus, n.PhysicalMemMB,
			n.PhysicalDiskGB, n.PhysicalNICBwKbps, cpu, mem, disk, bw)
		if err != nil {
			return fmt.Errorf("core node insert: %w", err)
		}
	default:
		return fmt.Errorf("core node probe: %w", err)
	}
	return tx.Commit()
}

// clampFloat 把超开比夹到 DDL 允许的区间；非正值取默认。
func clampFloat(v, min, max, def float64) float64 {
	if v <= 0 {
		return def
	}
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

// sha256Hex 返回 hostname 的 sha256（32 字节，用于 agent_spki_sha256 占位）。
func sha256Hex(s string) ([]byte, error) {
	sum := sha256.Sum256([]byte(s))
	return sum[:], nil
}
