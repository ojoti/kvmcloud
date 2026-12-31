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
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed 001_schema.sql 002_roles.sql 003_images.sql 004_worker_grants.sql 005_console_settings.sql 006_identity.sql 007_api_keys.sql 008_node_network.sql 009_network_align.sql 010_platform_read.sql 011_node_credentials.sql 012_topup_integrity.sql 013_recycle_purge.sql 014_node_local_images.sql 015_node_traffic_packages.sql 016_image_size_guard.sql 017_worker_vm_state_grants.sql
//go:embed 018_snapshot_grants.sql 019_recycle_lifecycle.sql 020_bandwidth_policy_grants.sql 021_reinstall_grants.sql
//go:embed 022_image_market.sql 023_image_sources.sql
var ddl embed.FS

// 固定种子 UUID（部署内唯一；勿在运行期变更）。
// PlatformTenantID 曾为全零（=uuid.Nil）：principal() 的 requireTenant 哨兵
// （TenantID == uuid.Nil → 403）把平台租户本体误杀，全租户面端点 403。
// 改用固定非零值；老库的全零行由 seed 的 UPDATE 兼容迁移（tenants 主键变更
// 级联不可行——无外键引用 tenants.id 之外的硬编码，直接 UPDATE ... WHERE id=全零）。
const (
	PlatformTenantID       = "00000000-0000-0000-0000-000000000010"
	ControlNodeID          = "00000000-0000-0000-0000-000000000001"
	ControlClusterID       = "00000000-0000-0000-0000-000000000002"
	DefaultNetworkID       = "00000000-0000-0000-0000-000000000003"
	ConsolePrincipalID     = "00000000-0000-0000-0000-000000000004"
	LegacyPlatformTenantID = "00000000-0000-0000-0000-000000000000" // 老部署残留值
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
		// image_sources.base_url 的 CHECK 约束在 v0.9.4 之前是错的：
		// '^https://[A-Za-z0-9.:\[\]-]+(/$|/$[A-Za-z0-9/_.-]*$)' 里的 $ 是行尾
		// 锚点而非斜杠，导致任何带路径的 URL（/ubuntu-releases/）都不合法
		// —— 新装时 003 的预置源 INSERT 直接 23514 失败，整条迁移链中断，
		// 后续 006（登录列）不执行 → 控制台登录 503 auth_backend_unavailable。
		// 存量库的约束同样要修，否则运维手动登记镜像源会一直被拒。
		if err := ensureImageSourceURLConstraint(ctx, db); err != nil {
			return err
		}
		// 存量库升级路径：003_images.sql 的三张镜像表/列/授权/RLS（老库建库时
		// 003 尚不存在；不补则 004 的 GRANT 引用缺表整体失败 → coreapi 降级）。
		if err := ensureImageModuleTables(ctx, db); err != nil {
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
		// 控制台系统设置表（005）：同 004 模式，存量库幂等补建。
		sqlText, err = ddl.ReadFile("005_console_settings.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb console_settings: %w", err)
		}
		// 镜像市场预置源补种（老库升级）：003 的预置段只在新建库执行，
		// 且存量库 FORCE RLS 会挡住 tenant_id=NULL 的平台级行。仅在"平台级源
		// 一个都没有且从未补种过"时执行一次（用户主动删光后不再重灌）。
		if err := ensurePresetImageSources(ctx, db); err != nil {
			return err
		}
		// 种子数据补种：老库建库时 seed 尚不存在（平台租户/控制台主体/占位
		// 集群节点/默认网络缺失 → 控制台静态令牌鉴权行不存在 → 全端点 403）。
		// seed() 全语句 ON CONFLICT DO NOTHING，幂等；存量业务数据不动。
		if err := seed(ctx, db); err != nil {
			return err
		}
		// 控制台登录体系（006）：principals 登录列/唯一索引/memberships
		// 登录策略/授权，存量库幂等补建。
		sqlText, err = ddl.ReadFile("006_identity.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb identity: %w", err)
		}
		// API 对接密钥（007）：name/last_used_at 列 + 鉴权查找策略 + 授权。
		sqlText, err = ddl.ReadFile("007_api_keys.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb api_keys: %w", err)
		}
		// 节点网络模式（008）：nodes 网络列 + public_ips.description，存量库幂等补建。
		sqlText, err = ddl.ReadFile("008_node_network.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb node_network: %w", err)
		}
		// 默认网络网段对齐 virbr0（009）：仅空账本时迁移旧网段。
		// 注意：ReadFile 一次只能读一个文件——曾误把 "009 010" 写成单个参数，
		// 导致存量库升级每次都报 "file does not exist" 并跳过 010 策略。
		sqlText, err = ddl.ReadFile("009_network_align.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb network_align: %w", err)
		}
		// 平台级只读策略（010）：财务/业务系统跨租户对账 + 报表 GRANT/索引。
		sqlText, err = ddl.ReadFile("010_platform_read.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb platform_read: %w", err)
		}
		// 节点命令通道凭据（011）：nodes.node_secret_hash，存量库幂等补列。
		sqlText, err = ddl.ReadFile("011_node_credentials.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb node_credentials: %w", err)
		}
		// 流量包节点绑定（015）：node_id + external_ref + 索引。
		sqlText, err = ddl.ReadFile("015_node_traffic_packages.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb node_traffic_packages: %w", err)
		}
		// 充值对账完整性（012）：billing_ledger.external_ref + 唯一索引。
		sqlText, err = ddl.ReadFile("012_topup_integrity.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb topup_integrity: %w", err)
		}
		sqlText, err = ddl.ReadFile("013_recycle_purge.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb recycle_purge: %w", err)
		}
		sqlText, err = ddl.ReadFile("014_node_local_images.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb node_local_images: %w", err)
		}
		// 登录成员关系查询策略：把实际连接角色补进去（v0.9.4）。
		if err := ensureMembershipLookupPolicy(ctx, db); err != nil {
			return err
		}		// API Key 鉴权策略同修（M-13）。
		if err := ensureAPIKeyLookupPolicy(ctx, db); err != nil {
			return err
		}
		// 平台只读报表策略同修：010 只 TO kvmcloud_core_api，而 HTTP 连接用属主
		// kvmcloud → /billing/usage-reports 与 /billing/traffic-debits 稳定 503。
		if err := ensurePlatformReadPolicies(ctx, db); err != nil {
			return err
		}
		// 存量"非正常大小"镜像记录清理（016）。
		sqlText, err = ddl.ReadFile("016_image_size_guard.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb image_size_guard: %w", err)
		}
		// 命令 worker 收敛建机结果的授权（017）：vms/volumes 等状态 UPDATE。
		sqlText, err = ddl.ReadFile("017_worker_vm_state_grants.sql")
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb worker_vm_state_grants: %w", err)
		}
		for _, file := range []string{"018_snapshot_grants.sql", "019_recycle_lifecycle.sql", "020_bandwidth_policy_grants.sql", "021_reinstall_grants.sql", "022_image_market.sql", "023_image_sources.sql"} {
			sqlText, err := ddl.ReadFile(file)
			if err != nil {
				return err
			}
			if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
				return fmt.Errorf("coredb %s: %w", file, err)
			}
		}
		return nil
	}
	for _, step := range []struct{ name, file string }{
		{"schema", "001_schema.sql"},
		{"roles", "002_roles.sql"},
		{"images", "003_images.sql"},
		{"worker_grants", "004_worker_grants.sql"},
		{"console_settings", "005_console_settings.sql"},
		{"identity", "006_identity.sql"},
		{"api_keys", "007_api_keys.sql"},
		{"node_network", "008_node_network.sql"},
		{"network_align", "009_network_align.sql"},
		{"platform_read", "010_platform_read.sql"},
		{"node_credentials", "011_node_credentials.sql"},
		{"topup_integrity", "012_topup_integrity.sql"},
		{"recycle_purge", "013_recycle_purge.sql"},
		{"node_local_images", "014_node_local_images.sql"},
		{"node_traffic_packages", "015_node_traffic_packages.sql"},
		{"image_size_guard", "016_image_size_guard.sql"},
		{"worker_vm_state_grants", "017_worker_vm_state_grants.sql"},
		{"snapshot_grants", "018_snapshot_grants.sql"},
		{"recycle_lifecycle", "019_recycle_lifecycle.sql"},
		{"bandwidth_policy_grants", "020_bandwidth_policy_grants.sql"},
		{"reinstall_grants", "021_reinstall_grants.sql"},
		{"image_market", "022_image_market.sql"},
		{"image_sources", "023_image_sources.sql"},
	} {
		sqlText, err := ddl.ReadFile(step.file)
		if err != nil {
			return err
		}
		if _, err = db.ExecContext(ctx, string(sqlText)); err != nil {
			return fmt.Errorf("coredb %s: %w", step.name, err)
		}
	}
	if err := seed(ctx, db); err != nil {
		return err
	}
	// 登录成员关系查询策略：把实际连接角色（安装器用 kvmcloud 直连）补进去，
	// 否则登录时 SELECT tenant_memberships 被 RLS 过滤成 0 行 → 503。
	if err := ensureMembershipLookupPolicy(ctx, db); err != nil {
		return err
	}
	// API Key 鉴权策略同修（M-13）。
	if err := ensureAPIKeyLookupPolicy(ctx, db); err != nil {
		return err
	}
	// 平台只读报表策略同修（见 ensurePlatformReadPolicies）。
	if err := ensurePlatformReadPolicies(ctx, db); err != nil {
		return err
	}
	// 新装库的预置源由 003 写入；这里补上补种标记，保证用户后续清空镜像源后
	// 升级路径不会再次重灌（见 ensurePresetImageSources）。
	_, err = db.ExecContext(ctx,
		"INSERT INTO kvmcloud_core.console_settings (key, value) VALUES ($1, '{}'::jsonb) "+
			"ON CONFLICT (key) DO NOTHING", presetSeedMarkerKey)
	return err
}

// ensureMembershipLookupPolicy 把"实际连接角色"补进登录成员关系查询策略。
//
// 背景（v0.9.4）：006_identity.sql 的 auth_membership_lookup 只授予
// kvmcloud_core_api。但安装器生成的 DATABASE_URL 用的是迁移属主 kvmcloud，
// 运行时查询走不到该策略，只剩 tenant_isolation（要求 app.tenant_id 与行
// 匹配），而登录事务只 set_config('app.principal_id')，于是 SELECT 返回 0 行
// → ErrNoRows → 登录恒为 503 auth_backend_unavailable。
//
// 这里按 current_user 动态补角色（不硬编码角色名，兼容自定义部署），
// 策略语义不变：只放行"principal_id = app.principal_id"的行。
func ensureMembershipLookupPolicy(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'auth_membership_lookup' "+
			"AND polrelid = 'kvmcloud_core.tenant_memberships'::regclass)").Scan(&exists); err != nil {
		return fmt.Errorf("coredb membership policy probe: %w", err)
	}
	if !exists {
		return nil // 006 尚未建策略（极早期库），由 006 负责
	}
	var cur string
	if err := db.QueryRowContext(ctx, "SELECT current_user").Scan(&cur); err != nil {
		return fmt.Errorf("coredb current_user: %w", err)
	}
	// current_user 已由数据库返回（非用户输入）；仍按标识符白名单校验后拼接。
	if !identOK.MatchString(cur) {
		return fmt.Errorf("coredb membership policy: unusual current_user %q", cur)
	}
	// 幂等：重复 ALTER 同一角色集不会报错。
	stmt := "ALTER POLICY auth_membership_lookup ON kvmcloud_core.tenant_memberships " +
		"TO kvmcloud_core_api, " + pgQuoteIdent(cur)
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("coredb membership policy alter: %w", err)
	}
	return nil
}

// ensureAPIKeyLookupPolicy API Key 鉴权策略补实际连接角色（v0.9.6，M-13 局部）。
//
// 007 的 api_key_auth_lookup 只 TO kvmcloud_core_api，而安装器 DSN 用属主
// kvmcloud 直连 → ResolveAPIKey 走不到策略查不到行 → 对接密钥恒 401
// （审计 M-13 预测，测试机实机复现）。与 ensureMembershipLookupPolicy 同根因同解法。
func ensureAPIKeyLookupPolicy(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'api_key_auth_lookup' "+
			"AND polrelid = 'kvmcloud_core.api_keys'::regclass)").Scan(&exists); err != nil {
		return fmt.Errorf("coredb apikey policy probe: %w", err)
	}
	if !exists {
		return nil // 007 尚未建策略（极早期库），由 007 负责
	}
	var cur string
	if err := db.QueryRowContext(ctx, "SELECT current_user").Scan(&cur); err != nil {
		return fmt.Errorf("coredb apikey current_user: %w", err)
	}
	if !identOK.MatchString(cur) {
		return fmt.Errorf("coredb apikey policy: unusual current_user %q", cur)
	}
	stmt := "ALTER POLICY api_key_auth_lookup ON kvmcloud_core.api_keys " +
		"TO kvmcloud_core_api, " + pgQuoteIdent(cur)
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("coredb apikey policy alter: %w", err)
	}
	return nil
}

// ensurePlatformReadPolicies 平台只读报表策略补实际连接角色（v1.0.0）。
//
// 010_platform_read.sql 把 platform_read 策略写成 `FOR SELECT TO kvmcloud_core_api`，
// 而生产 DSN 用属主 kvmcloud 直连 HTTP 请求 → 策略对该角色完全不生效 →
// beginPlatformRead 里 set_config('app.platform_read','true') 白设，
// GET /billing/usage-reports 与 /billing/traffic-debits 被 RLS 拒绝，稳定 503。
//
// 解法与 ensureMembershipLookupPolicy / ensureAPIKeyLookupPolicy 同源：按
// current_user 动态把实际角色补进策略的 TO 列表。策略语义不变——放行条件仍
// 是 app.platform_read = 'true'，只有持有 platform:read scope 的密钥才会设置它。
func ensurePlatformReadPolicies(ctx context.Context, db *sql.DB) error {
	var cur string
	if err := db.QueryRowContext(ctx, "SELECT current_user").Scan(&cur); err != nil {
		return fmt.Errorf("coredb platform_read current_user: %w", err)
	}
	if !identOK.MatchString(cur) {
		return fmt.Errorf("coredb platform_read policy: unusual current_user %q", cur)
	}
	role := pgQuoteIdent(cur)
	for _, rel := range []string{
		"billing_ledger", "traffic_orders", "traffic_packages", "tenant_wallets",
		"usage_reports", "traffic_debits", "tenants", "tenant_quotas", "vms", "volumes",
	} {
		// 表名来自上面的白名单常量（非用户输入）；这里必须内联到 SQL 文本里：
		// 用 format('kvmcloud_core.%I', $1)::regclass 会让 Postgres 无法推断
		// $1 的类型，报 42P18 "could not determine data type of parameter"。
		qualified := "kvmcloud_core." + pgQuoteIdent(rel)
		var exists bool
		if err := db.QueryRowContext(ctx,
			"SELECT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'platform_read' "+
				"AND polrelid = '"+strings.ReplaceAll(qualified, "'", "''")+"'::regclass)",
		).Scan(&exists); err != nil {
			return fmt.Errorf("coredb platform_read probe %s: %w", rel, err)
		}
		if !exists {
			continue // 表或策略尚未建立（极早期库），由 010 负责
		}
		stmt := "ALTER POLICY platform_read ON " + qualified +
			" TO kvmcloud_core_api, " + role
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("coredb platform_read alter %s: %w", rel, err)
		}
	}
	return nil
}

// identOK 允许的 SQL 标识符形态（角色名）。
var identOK = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)
// pgQuoteIdent 双引号转义（标识符已过 identOK）。
func pgQuoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// ensureImageSourceURLConstraint 存量库升级路径：修正 image_sources.base_url
// 的 CHECK 约束（见 003_images.sql 中的说明）。
//
// 历史缺陷：'^https://[A-Za-z0-9.:\[\]-]+(/$|/$[A-Za-z0-9/_.-]*$)' 的第二分支
// 里 $ 是行尾锚点而非斜杠字面量，实际语义退化成"斜杠后必须立即结束"，
// 于是 /ubuntu-releases/ 这类正常路径全部非法（8 个预置源中 7 个违规）。
//
// 幂等：先删后加；约束不存在时 DROP 不报错。
func ensureImageSourceURLConstraint(ctx context.Context, db *sql.DB) error {
	const name = "image_sources_base_url_check"
	const expr = `'^https://[A-Za-z0-9.:\[\]-]+(/([A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*)?)*$'`
	// 表可能尚未创建（极早期库）：跳过，由 003 新装路径负责。
	var exists bool
	if err := db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM information_schema.tables "+
			"WHERE table_schema='kvmcloud_core' AND table_name='image_sources')").Scan(&exists); err != nil {
		return fmt.Errorf("coredb image source constraint probe: %w", err)
	}
	if !exists {
		return nil
	}
	if _, err := db.ExecContext(ctx,
		"ALTER TABLE kvmcloud_core.image_sources DROP CONSTRAINT IF EXISTS "+name+", ADD CONSTRAINT "+name+
			" CHECK (base_url ~ "+expr+")"); err != nil {
		return fmt.Errorf("coredb image source constraint add: %w", err)
	}
	return nil
}

// ensureImageDescriptionColumn 存量库升级路径：image_sources.description 列
// （v0.3.1 起新装由 003 直接建列；此处幂等补列，避免旧库查询报错）。
// 平台级预置镜像源的 INSERT 必须在 FORCE RLS 启用前完成（见 003 预置段），
// 存量库补种请以 migration-owner（superuser）执行 003 的预置段。
func ensureImageDescriptionColumn(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx,
		"ALTER TABLE IF EXISTS kvmcloud_core.image_sources "+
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
		"ALTER TABLE IF EXISTS kvmcloud_core.vms "+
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

// ensureImageModuleTables 存量库升级路径：003_images.sql 全量对象（三张镜像表、
// vms.image_source_name 列、任务种类约束、镜像 worker 角色与授权、RLS 策略、
// 平台级预置镜像源）。逐条幂等：已存在的表/列/角色/策略跳过，存量数据不动。
// 表 DDL 与 003 保持同构——新装走 003 文件，这里只服务老库升级。
func ensureImageModuleTables(ctx context.Context, db *sql.DB) error {
	// 表存在性探测：三张表齐了则只补列/约束/授权/RLS（幂等便宜）。
	var n int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM information_schema.tables WHERE table_schema='kvmcloud_core' "+
			"AND table_name IN ('image_sources','remote_images','local_images')").Scan(&n); err != nil {
		return fmt.Errorf("coredb image module probe: %w", err)
	}
	if n < 3 {
		ddlText, err := ddl.ReadFile("003_images.sql")
		if err != nil {
			return err
		}
		// 003 为整文件事务（BEGIN/COMMIT + 建表 + ALTER vms/tasks + 预置源 +
		// 授权 + RLS）。老库此时 tasks 约束仍为 001 旧集，003 末尾 DROP/ADD
		// 正好重建为全集；预置源 INSERT 段 WHERE NOT EXISTS 幂等。整文件重放
		// 失败（如某对象已存在）则逐语句降级：仅建缺失表。
		if _, err = db.ExecContext(ctx, string(ddlText)); err != nil {
			if err2 := ensureImageTablesPerObject(ctx, db); err2 != nil {
				return fmt.Errorf("coredb image module replay: %v; per-object: %w", err, err2)
			}
		}
		return ensureImageDescriptionColumn(ctx, db)
	}
	return ensureImageDescriptionColumn(ctx, db)
}

// presetImageSourcesSQL 平台级预置第三方镜像源（与 003_images.sql 预置段同源）。
// 幂等：固定 UUID + ON CONFLICT DO NOTHING。免责声明随行写入 description。
const presetImageSourcesSQL = `
INSERT INTO kvmcloud_core.image_sources
    (id, tenant_id, name, kind, base_url, egress_bytes_limit, domain_allowlist, priority, state, description)
SELECT v.id, NULL, v.name, v.kind, v.base_url, v.max_bytes, v.domains, v.prio, 'active', v.descr
FROM (VALUES
    ('00000000-0000-0000-0002-000000000001'::uuid, 'aliyun-ubuntu-releases', 'domestic',
     'https://mirrors.aliyun.com/ubuntu-releases/', 10737418240::bigint,
     ARRAY['mirrors.aliyun.com']::text[], 10::int,
     '第三方镜像源（阿里云开源镜像站）：Ubuntu 发行版 ISO 公开镜像。镜像内容、完整性与可用性由第三方站点提供与维护，与本平台无关；下载后请以官方 CHECKSUM 自行校验。'),
    ('00000000-0000-0000-0002-000000000002'::uuid, 'tuna-ubuntu-releases', 'domestic',
     'https://mirrors.tuna.tsinghua.edu.cn/ubuntu-releases/', 10737418240::bigint,
     ARRAY['mirrors.tuna.tsinghua.edu.cn']::text[], 20::int,
     '第三方镜像源（清华大学 TUNA 开源镜像站）：Ubuntu 发行版 ISO 公开镜像。镜像内容、完整性与可用性由第三方站点提供与维护，与本平台无关；下载后请以官方 CHECKSUM 自行校验。'),
    ('00000000-0000-0000-0002-000000000003'::uuid, 'ubuntu-official-releases', 'overseas',
     'https://releases.ubuntu.com/', 10737418240::bigint,
     ARRAY['releases.ubuntu.com']::text[], 50::int,
     '第三方发布站（Ubuntu/Canonical 官方）：Ubuntu 发行版 ISO。Ubuntu 许可条款由 Canonical 约定，站点内容与本平台无关；下载后请以官方 CHECKSUM 自行校验。'),
    ('00000000-0000-0000-0002-000000000004'::uuid, 'microsoft-eval-windows', 'overseas',
     'https://www.microsoft.com/en-us/evalcenter/', 10737418240::bigint,
     ARRAY['www.microsoft.com', 'software-static.download.prss.microsoft.com', 'software-download.microsoft.com']::text[], 60::int,
     '第三方来源（微软官方评估中心）：Windows / Windows Server 评估版镜像。Windows 许可与分发由微软约束，与本平台无关；该页为动态页面，目录同步可能为空，直链需由运维登记后方可拉取。'),
    ('00000000-0000-0000-0002-000000000005'::uuid, 'ustc-ubuntu-releases', 'domestic',
     'https://mirrors.ustc.edu.cn/ubuntu-releases/', 10737418240::bigint,
     ARRAY['mirrors.ustc.edu.cn']::text[], 30::int,
     '第三方镜像源（中国科学技术大学开源镜像站）：Ubuntu 发行版 ISO 公开镜像。镜像内容、完整性与可用性由第三方站点提供与维护，与本平台无关；下载后请以官方 CHECKSUM 自行校验。'),
    ('00000000-0000-0000-0002-000000000006'::uuid, 'huawei-ubuntu-releases', 'domestic',
     'https://mirrors.huaweicloud.com/ubuntu-releases/', 10737418240::bigint,
     ARRAY['mirrors.huaweicloud.com']::text[], 40::int,
     '第三方镜像源（华为云开源镜像站）：Ubuntu 发行版 ISO 公开镜像。镜像内容、完整性与可用性由第三方站点提供与维护，与本平台无关；下载后请以官方 CHECKSUM 自行校验。'),
    ('00000000-0000-0000-0002-000000000007'::uuid, 'tencent-ubuntu-releases', 'domestic',
     'https://mirrors.cloud.tencent.com/ubuntu-releases/', 10737418240::bigint,
     ARRAY['mirrors.cloud.tencent.com']::text[], 50::int,
     '第三方镜像源（腾讯云开源镜像站）：Ubuntu 发行版 ISO 公开镜像。镜像内容、完整性与可用性由第三方站点提供与维护，与本平台无关；下载后请以官方 CHECKSUM 自行校验。'),
    ('00000000-0000-0000-0002-000000000008'::uuid, 'nju-ubuntu-releases', 'domestic',
     'https://mirrors.nju.edu.cn/ubuntu-releases/', 10737418240::bigint,
     ARRAY['mirrors.nju.edu.cn']::text[], 70::int,
     '第三方镜像源（南京大学开源镜像站）：Ubuntu 发行版 ISO 公开镜像。镜像内容、完整性与可用性由第三方站点提供与维护，与本平台无关；下载后请以官方 CHECKSUM 自行校验。')
) AS v(id, name, kind, base_url, max_bytes, domains, prio, descr)
ON CONFLICT DO NOTHING`

// presetSeedMarkerKey console_settings 中的补种标记键（补种一次后不再重灌，
// 用户主动清空镜像源不会被每次启动覆盖）。
const presetSeedMarkerKey = "image_sources_seeded"

// ensurePresetImageSources 老库升级补齐镜像市场预置源。
//
// 只在两个条件同时成立时写入：平台级（tenant_id IS NULL）镜像源为空，
// 且 console_settings 无补种标记。写入后置标记——用户后续清理不会反弹。
// RLS：image_sources 为 FORCE RLS，平台级行（tenant_id NULL）不满足
// tenant_isolation 的 WITH CHECK；在单事务内临时 NO FORCE（表属主可执行），
// 失败回滚即恢复原状。非属主账号（无 ALTER 权限）则跳过并返回 nil。
func ensurePresetImageSources(ctx context.Context, db *sql.DB) error {
	var existing int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM kvmcloud_core.image_sources WHERE tenant_id IS NULL").Scan(&existing); err != nil {
		return fmt.Errorf("coredb preset image sources probe: %w", err)
	}
	if existing > 0 {
		return nil
	}
	var marked int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM kvmcloud_core.console_settings WHERE key = $1",
		presetSeedMarkerKey).Scan(&marked); err != nil {
		return fmt.Errorf("coredb preset image sources marker: %w", err)
	}
	if marked > 0 {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// 临时解除 FORCE RLS（事务内生效，回滚/提交均恢复按需重设）。
	if _, err = tx.ExecContext(ctx,
		"ALTER TABLE kvmcloud_core.image_sources NO FORCE ROW LEVEL SECURITY"); err != nil {
		// 非表属主无权调整 RLS：回滚后尝试直接插入（超级用户/BYPASSRLS 可成）。
		_ = tx.Rollback()
		if _, err2 := db.ExecContext(ctx, presetImageSourcesSQL); err2 != nil {
			return nil // 权限不足，放弃补种（不阻断升级）
		}
		_, _ = db.ExecContext(ctx,
			"INSERT INTO kvmcloud_core.console_settings (key, value) VALUES ($1, '{}'::jsonb) "+
				"ON CONFLICT (key) DO NOTHING", presetSeedMarkerKey)
		return nil
	}
	if _, err = tx.ExecContext(ctx, presetImageSourcesSQL); err != nil {
		return fmt.Errorf("coredb preset image sources insert: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		"ALTER TABLE kvmcloud_core.image_sources FORCE ROW LEVEL SECURITY"); err != nil {
		return fmt.Errorf("coredb preset image sources rls restore: %w", err)
	}
	if _, err = tx.ExecContext(ctx,
		"INSERT INTO kvmcloud_core.console_settings (key, value) VALUES ($1, '{}'::jsonb) "+
			"ON CONFLICT (key) DO NOTHING", presetSeedMarkerKey); err != nil {
		return fmt.Errorf("coredb preset image sources marker write: %w", err)
	}
	return tx.Commit()
}

// ensureImageTablesPerObject 003 整文件重放失败时的兜底：按对象幂等补建
// （CREATE TABLE IF NOT EXISTS 同构 DDL + 补列 + 角色/授权/RLS 逐条 IF 分支）。
func ensureImageTablesPerObject(ctx context.Context, db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS kvmcloud_core.image_sources (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id uuid REFERENCES kvmcloud_core.tenants(id),
			name varchar(64) NOT NULL,
			description varchar(512) NOT NULL DEFAULT '',
			kind text NOT NULL CHECK (kind IN ('domestic','overseas','custom')),
			base_url text NOT NULL CHECK (base_url ~ '^https://[A-Za-z0-9.:\[\]-]+(/$|/$[A-Za-z0-9/_.-]*$)'),
			egress_bytes_limit bigint NOT NULL CHECK (egress_bytes_limit BETWEEN 1 AND 1125899906842624),
			domain_allowlist text[] NOT NULL DEFAULT '{}',
			priority integer NOT NULL DEFAULT 100 CHECK (priority BETWEEN 0 AND 1000),
			state text NOT NULL DEFAULT 'active' CHECK (state IN ('active','disabled')),
			last_synced_at timestamptz,
			created_at timestamptz NOT NULL DEFAULT now(),
			UNIQUE (tenant_id, name),
			CHECK (kind <> 'custom' OR COALESCE(array_length(domain_allowlist, 1), 0) >= 1))`,
		`CREATE TABLE IF NOT EXISTS kvmcloud_core.remote_images (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			source_id uuid NOT NULL REFERENCES kvmcloud_core.image_sources(id),
			name varchar(128) NOT NULL,
			version varchar(64) NOT NULL,
			arch text NOT NULL CHECK (arch IN ('x86_64','aarch64')),
			format text NOT NULL CHECK (format IN ('qcow2','raw','iso','vhd')),
			download_url text NOT NULL CHECK (download_url ~ '^https://[A-Za-z0-9.:\[\]-]+/[A-Za-z0-9/_.%+~-]+$'),
			sha256 text CHECK (sha256 ~ '^[0-9a-f]{64}$'),
			size_bytes bigint CHECK (size_bytes > 0),
			last_seen_at timestamptz NOT NULL DEFAULT now(),
			UNIQUE (source_id, name, version, arch, format))`,
		`CREATE TABLE IF NOT EXISTS kvmcloud_core.local_images (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			tenant_id uuid REFERENCES kvmcloud_core.tenants(id),
			source_id uuid NOT NULL REFERENCES kvmcloud_core.image_sources(id),
			remote_image_id uuid NOT NULL REFERENCES kvmcloud_core.remote_images(id),
			name varchar(128) NOT NULL,
			os_type text NOT NULL CHECK (os_type IN ('linux','windows')),
			storage_ref text CHECK (storage_ref ~ '^images/[0-9a-f-]{36}\.qcow2$'),
			size_bytes bigint CHECK (size_bytes > 0),
			observed_sha256 text CHECK (observed_sha256 ~ '^[0-9a-f]{64}$'),
			pull_state text NOT NULL DEFAULT 'pending' CHECK (pull_state IN
				('pending','downloading','verifying','converting','injecting','available','failed','retired')),
			error_code varchar(64),
			desired_version bigint NOT NULL DEFAULT 1,
			observed_version bigint NOT NULL DEFAULT 0,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			UNIQUE (tenant_id, source_id, remote_image_id),
			CHECK (observed_version BETWEEN 0 AND desired_version))`,
		"ALTER TABLE kvmcloud_core.vms ADD COLUMN IF NOT EXISTS image_source_name varchar(128)",
		// 索引（CONCURRENTLY 不适合迁移事务内，普通 CREATE IF NOT EXISTS 幂等）。
		"CREATE INDEX IF NOT EXISTS image_sources_priority ON kvmcloud_core.image_sources(state, priority) WHERE tenant_id IS NULL",
		"CREATE INDEX IF NOT EXISTS remote_images_name ON kvmcloud_core.remote_images(name, arch)",
		"CREATE UNIQUE INDEX IF NOT EXISTS local_images_active_name ON kvmcloud_core.local_images(name, COALESCE(tenant_id,'00000000-0000-0000-0000-000000000000'::uuid)) WHERE pull_state NOT IN ('failed','retired')",
		"CREATE INDEX IF NOT EXISTS local_images_poll ON kvmcloud_core.local_images(updated_at) WHERE pull_state NOT IN ('available','retired')",
		// 镜像 worker 角色 + 授权（与 003 内联段同形）。
		"DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'kvmcloud_core_image_worker') THEN CREATE ROLE kvmcloud_core_image_worker NOLOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS; END IF; END $$",
		"GRANT USAGE ON SCHEMA kvmcloud_core TO kvmcloud_core_image_worker",
		"GRANT SELECT, INSERT, UPDATE (name, priority, state) ON kvmcloud_core.image_sources TO kvmcloud_core_api",
		"GRANT SELECT ON kvmcloud_core.remote_images TO kvmcloud_core_api",
		"GRANT SELECT, INSERT (id, tenant_id, source_id, remote_image_id, name, os_type, pull_state), UPDATE (pull_state, error_code, desired_version) ON kvmcloud_core.local_images TO kvmcloud_core_api",
		"GRANT SELECT, UPDATE (storage_ref, size_bytes, observed_sha256, observed_version) ON kvmcloud_core.local_images TO kvmcloud_core_image_worker",
		// RLS：先降FORCE再建策略（策略已存在报错吞掉——幂等）。
		"ALTER TABLE kvmcloud_core.image_sources ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE kvmcloud_core.image_sources FORCE ROW LEVEL SECURITY",
		"ALTER TABLE kvmcloud_core.remote_images ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE kvmcloud_core.remote_images FORCE ROW LEVEL SECURITY",
		"ALTER TABLE kvmcloud_core.local_images ENABLE ROW LEVEL SECURITY",
		"ALTER TABLE kvmcloud_core.local_images FORCE ROW LEVEL SECURITY",
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("coredb image per-object: %w (stmt: %.80s)", err, s)
		}
	}
	// 策略逐条幂等：已存在（duplicate_object 42P07 类）忽略。
	policies := []string{
		"CREATE POLICY image_sources_visible ON kvmcloud_core.image_sources FOR SELECT USING (tenant_id IS NULL OR tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)",
		"CREATE POLICY image_sources_manage ON kvmcloud_core.image_sources FOR ALL USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid) WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)",
		"CREATE POLICY remote_images_visible ON kvmcloud_core.remote_images FOR SELECT USING (EXISTS (SELECT 1 FROM kvmcloud_core.image_sources s WHERE s.id = source_id AND (s.tenant_id IS NULL OR s.tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)))",
		"CREATE POLICY local_images_visible ON kvmcloud_core.local_images FOR SELECT USING (tenant_id IS NULL OR tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)",
		"CREATE POLICY local_images_write ON kvmcloud_core.local_images FOR ALL USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid) WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)",
		// worker 跨租户策略（004 对新表的重放会在其后完成，这里兜底）。
		"CREATE POLICY command_worker_delivery ON kvmcloud_core.outbox_events FOR ALL TO kvmcloud_core_command_worker USING (true) WITH CHECK (true)",
		"CREATE POLICY command_worker_delivery ON kvmcloud_core.tasks FOR ALL TO kvmcloud_core_command_worker USING (true) WITH CHECK (true)",
	}
	for _, p := range policies {
		if _, err := db.ExecContext(ctx, p); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "42P06" { // duplicate policy/object
				continue
			}
			return fmt.Errorf("coredb image policy: %w (stmt: %.80s)", err, p)
		}
	}
	return ensureTaskKinds(ctx, db)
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
	// 老部署兼容：PlatformTenantID 曾为全零（uuid.Nil），seed 只在全新库跑、
	// 且修复前所有租户面端点被 Nil 哨兵 403 挡死——全零租户下不可能有业务
	// 数据。安全清除残留行，再按新 ID 落种（子表行一并清除）。
	// RLS 策略按 app.tenant_id 匹配行：删全零行必须先把会话绑定为全零租户，
	// 清理完成后切回新平台租户（两段均 transaction-local）。
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", LegacyPlatformTenantID); err != nil {
		return err
	}
	purge := []string{
		"DELETE FROM kvmcloud_core.tenant_memberships WHERE tenant_id = " + q(LegacyPlatformTenantID),
		"DELETE FROM kvmcloud_core.tenant_quotas WHERE tenant_id = " + q(LegacyPlatformTenantID),
		"DELETE FROM kvmcloud_core.networks WHERE tenant_id = " + q(LegacyPlatformTenantID) +
			" AND id = " + q(DefaultNetworkID),
		"DELETE FROM kvmcloud_core.tenants WHERE id = " + q(LegacyPlatformTenantID),
	}
	for _, s := range purge {
		if _, err = tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("coredb seed purge legacy tenant: %w", err)
		}
	}
	if _, err = tx.ExecContext(ctx,
		"SELECT set_config('app.tenant_id', $1, true)", PlatformTenantID); err != nil {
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
		// 默认网络：与 libvirt virbr0 缺省网段一致（192.168.122.0/24）。
		// 曾写 192.168.124.0/24，与 virbr0 实际网段不符 → DNAT 目标打空
		//（v0.9.0 修正；存量库由 009 迁移幂等对齐）。
		"INSERT INTO kvmcloud_core.networks (id, tenant_id, cluster_id, name, ipv4_cidr) VALUES (" +
			q(DefaultNetworkID) + ", " + q(PlatformTenantID) + ", " + q(ControlClusterID) + ", 'default', '192.168.122.0/24') ON CONFLICT DO NOTHING",
	}
	for _, s := range statements {
		if _, err = tx.ExecContext(ctx, s); err != nil {
			return fmt.Errorf("coredb seed: %w", err)
		}
	}
	return tx.Commit()
}

func q(id string) string { return "'" + id + "'::uuid" }
