-- 010_platform_read.sql — 平台级只读访问（v0.9.0，财务/业务系统对接）。
--
-- 背景：API 对接密钥强制绑定单一租户，RLS 使"跨租户对账"无法实现。
-- 财务系统需要按平台视角读取账单、订单、钱包、用量、租户清单。
--
-- 设计（最小暴露面）：
--   * 仅对"只读报表类"表开放平台读：billing_ledger / traffic_orders /
--     traffic_packages / tenant_wallets / usage_reports / traffic_debits /
--     tenants / tenant_quotas / vms / volumes。
--   * 放行条件是会话变量 app.platform_read = 'true'（由服务端在
--     beginPlatformRead 事务内绑定，只对持有 platform:read scope 的密钥生效）。
--   * 策略为 FOR SELECT + TO kvmcloud_core_api（策略间 OR 语义，与既有
--     tenant_isolation 并存）：普通租户连接不设该变量时行为完全不变。
--   * 写操作不开放：WITH CHECK 不设，INSERT/UPDATE 仍走租户策略。
BEGIN;

DO $$
DECLARE
    relation_name text;
BEGIN
    FOREACH relation_name IN ARRAY ARRAY[
        'billing_ledger','traffic_orders','traffic_packages','tenant_wallets',
        'usage_reports','traffic_debits','tenants','tenant_quotas','vms','volumes'
    ] LOOP
        IF NOT EXISTS (
            SELECT 1 FROM pg_policy
            WHERE polname = 'platform_read'
              AND polrelid = format('kvmcloud_core.%I', relation_name)::regclass
        ) THEN
            EXECUTE format(
                'CREATE POLICY platform_read ON kvmcloud_core.%I FOR SELECT TO kvmcloud_core_api ' ||
                'USING (nullif(current_setting(''app.platform_read'', true), '''') = ''true'')',
                relation_name
            );
        END IF;
    END LOOP;
END
$$;

-- 报表类表的 SELECT 授权（002 从未授予；最小权限部署必需）。
GRANT SELECT ON kvmcloud_core.billing_ledger, kvmcloud_core.traffic_orders,
    kvmcloud_core.traffic_packages, kvmcloud_core.tenant_wallets,
    kvmcloud_core.usage_reports, kvmcloud_core.traffic_debits,
    kvmcloud_core.tenants, kvmcloud_core.tenant_quotas,
    kvmcloud_core.volumes, kvmcloud_core.volume_snapshots,
    kvmcloud_core.public_ips, kvmcloud_core.port_forwardings,
    kvmcloud_core.vm_nics, kvmcloud_core.networks
    TO kvmcloud_core_api;

-- 充值：钱包余额更新（billing_ledger 只 INSERT，append-only 不变）。
GRANT INSERT ON kvmcloud_core.billing_ledger TO kvmcloud_core_api;
GRANT UPDATE (balance_minor, version) ON kvmcloud_core.tenant_wallets TO kvmcloud_core_api;

-- 报表索引：按租户 + 时间的 keyset 分页与账期聚合。
CREATE INDEX IF NOT EXISTS billing_ledger_tenant_time
    ON kvmcloud_core.billing_ledger (tenant_id, created_at DESC, id);
CREATE INDEX IF NOT EXISTS traffic_orders_tenant_time
    ON kvmcloud_core.traffic_orders (tenant_id, created_at DESC, id);
CREATE INDEX IF NOT EXISTS usage_reports_tenant_time
    ON kvmcloud_core.usage_reports (tenant_id, period_start DESC, id);

COMMIT;
