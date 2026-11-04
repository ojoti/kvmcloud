// Package coredb kvmcloud_core 基线迁移（嵌入 DDL）与平台种子数据。
//
// 迁移顺序 001 → 002 → 003 → 004：002 头注释明确"after 001"（GRANT 依赖表先行
// 存在），003 的列级授权依赖 002 建立的角色，004 为 Agent 命令 worker 授权
// （独立文件幂等应用，新旧库同路径）。每个文件自带 BEGIN/COMMIT，无参数 Exec 走
// simple 协议整体执行；kvmcloud_core schema 已存在则整体跳过 001-003（幂等）。
//
// 迁移账号需要 CREATEROLE（002 建角色）；权限不足时返回错误，装配方据此降级
// 停用 coreapi（legacy 控制台不受影响）。
//
// 种子数据（固定 UUID，部署唯一）：
//   - 平台租户 + 控制台主体 + 配额（控制台静态令牌的 Principal 绑定）；
//   - 控制面占位集群/节点（镜像同步任务的 tasks.node_id 外键依赖）；
//   - 默认网络（创建 VM 的 network_id 依赖；更多网络由运维后续种子）。
//
// 注意：基线对全部租户表启用 FORCE ROW LEVEL SECURITY，owner 亦受限——
// 种子写入必须在绑定 app.tenant_id 的事务内完成。
package coredb

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
)

//go:embed 001_schema.sql 002_roles.sql 003_images.sql 004_worker_grants.sql
var ddl embed.FS

// 固定种子 UUID（部署内唯一；勿在运行期变更）。
const (
	PlatformTenantID    = "00000000-0000-0000-0000-000000000000"
	ControlNodeID       = "00000000-0000-0000-0000-000000000001"
	ControlClusterID    = "00000000-0000-0000-0000-000000000002"
	DefaultNetworkID    = "00000000-0000-0000-0000-000000000003"
	ConsolePrincipalID  = "00000000-0000-0000-0000-000000000004"
)

// MigrateCore 幂等应用 kvmcloud_core 基线并写入种子数据。
func MigrateCore(ctx context.Context, db *sql.DB) error {
	var exists bool
	err := db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'kvmcloud_core')").Scan(&exists)
	if err != nil {
		return err
	}
	if exists {
		if err := ensureImageDescriptionColumn(ctx, db); err != nil {
			return err
		}
		// Agent 命令 worker 角色（004）与基线解耦：存量库也必须补授权，
		// 否则 Agent 领取/回报在 RLS 下被拒绝（relation 权限错误）。
		sqlText, err := ddl.ReadFile("004_worker_grants.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb worker_grants: %w", err)
		}
		return nil
	}
	for _, step := range []struct{ name, file string }{
		{"schema", "001_schema.sql"},
		{"roles", "002_roles.sql"},
		{"images", "003_images.sql"},
		{"worker_grants", "004_worker_grants.sql"},
	} {
		sqlText, err := ddl.ReadFile(step.file)
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb %s: %w", step.name, err)
		}
	}
	return seed(ctx, db)
}

// ensureImageDescriptionColumn 存量库升级路径：image_sources.description 列
// （v0.3.1 起新装由 003 直接建列；此处幂等补列，避免旧库查询报错）。
// 平台级预置镜像源的 INSERT 必须在 FORCE RLS 启用前完成（见 003 预置段），
// 存量库补种请以 migration-owner（superuser）执行 003 的预置段。
func ensureImageDescriptionColumn(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx,
		"ALTER TABLE IF EXISTS kvmcloud_core.image_sources " +
			"ADD COLUMN IF NOT EXISTS description varchar(512) NOT NULL DEFAULT ''")
	if err != nil {
		return fmt.Errorf("coredb image description column: %w", err)
	}
	if err = ensureVMPreDeleteStateColumn(ctx, db); err != nil {
		return err
	}
	return ensureTaskKinds(ctx, db)
}

// ensureVMPreDeleteStateColumn 存量库升级路径：vms.pre_delete_state
// （回收站恢复目标态快照；v0.3.2 起新装由 001 直接建列）。
func ensureVMPreDeleteStateColumn(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx,
		"ALTER TABLE IF EXISTS kvmcloud_core.vms " +
			"ADD COLUMN IF NOT EXISTS pre_delete_state text NOT NULL DEFAULT ''")
	if err != nil {
		return fmt.Errorf("coredb vm pre_delete_state column: %w", err)
	}
	return nil
}

// taskKindsFull 任务种类全集（与 003 的约束一致；存量库幂等重建约束）。
const taskKindsFull = "'vm.create','vm.bandwidth','vm.nat','vm.security'," +
	"'vm.resize','vm.adopt','vm.scan','vm.migrate','vm.recycle','vm.restore','vm.purge'," +
	"'volume.snapshot','image.pull','image.source.sync','vm.power','vm.reset_password','vm.reinstall'"

// ensureTaskKinds 存量库升级路径：tasks 种类约束补齐电源/密码/重装三类。
func ensureTaskKinds(ctx context.Context, db *sql.DB) error {
	stmts := []string{
		"ALTER TABLE IF EXISTS kvmcloud_core.tasks DROP CONSTRAINT IF EXISTS tasks_kind_check",
		"ALTER TABLE IF EXISTS kvmcloud_core.tasks " +
			"ADD CONSTRAINT tasks_kind_check CHECK (kind IN (" + taskKindsFull + "))",
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("coredb task kinds: %w", err)
		}
	}
	return nil
}

// seed 写入平台租户/控制面占位/默认网络（租户表 FORCE RLS → 事务内绑定 tenant）。
func seed(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true), set_config('lock_timeout', '2s', true)",
		PlatformTenantID); err != nil {
		return err
	}
	// 无 RLS 的表（clusters/nodes/principals）与租户表一起在此事务内写入。
	statements := []string{
		"INSERT INTO kvmcloud_core.tenants (id, name, state) VALUES (" +
			q(PlatformTenantID) + ", 'platform', 'active') ON CONFLICT (id) DO NOTHING",
		"INSERT INTO kvmcloud_core.principals (id, subject) VALUES (" +
			q(ConsolePrincipalID) + ", 'console') ON CONFLICT (id) DO NOTHING",
		"INSERT INTO kvmcloud_core.tenant_memberships (tenant_id, principal_id, role) VALUES (" +
			q(PlatformTenantID) + ", " + q(ConsolePrincipalID) + ", 'owner') ON CONFLICT DO NOTHING",
		"INSERT INTO kvmcloud_core.tenant_quotas (tenant_id, max_vms, max_vcpus, max_memory_mib, max_disk_gib, max_min_kbps) VALUES (" +
			q(PlatformTenantID) + ", 1000, 65536, 1048576, 1048576, 10000000) ON CONFLICT (tenant_id) DO NOTHING",
		"INSERT INTO kvmcloud_core.clusters (id, name, region) VALUES (" +
			q(ControlClusterID) + ", 'control-plane', 'local') ON CONFLICT (id) DO NOTHING",
		// 控制面占位节点：仅满足镜像同步任务的 node_id 外键；不可调度、心跳陈旧即被看门狗标注。
		"INSERT INTO kvmcloud_core.nodes (id, cluster_id, hostname, state, schedulable, agent_spki_sha256, physical_vcpus, physical_memory_mib, physical_disk_gib, physical_nic_kbps) VALUES (" +
			q(ControlNodeID) + ", " + q(ControlClusterID) + ", 'control-plane', 'online', false, " +
			"decode(repeat('0', 64), 'hex'), 1, 1024, 10, 1000) ON CONFLICT (id) DO NOTHING",
		// 默认网络：与 libvirt virbr0 缺省网段一致，供声明式 IPAM 分配私网地址。
		"INSERT INTO kvmcloud_core.networks (id, tenant_id, cluster_id, name, ipv4_cidr) VALUES (" +
			q(DefaultNetworkID) + ", " + q(PlatformTenantID) + ", " + q(ControlClusterID) + ", 'default', '192.168.124.0/24') ON CONFLICT DO NOTHING",
	}
	for _, s := range statements {
		if _, err = tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("coredb seed: %w", err)
		}
	}
	return tx.Commit()
}

func q(id string) string { return "'" + id + "'::uuid" }
