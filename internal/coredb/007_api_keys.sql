-- 007_api_keys.sql — API 对接密钥（v0.7.0）。
-- 与 004/005/006 同模式：独立幂等迁移，新装与存量库同路径补建。
-- 设计要点：
--   * 密钥本体 256 bit（32 字节）随机，仅返回一次；库里只存 SHA-256 摘要
--     （key_sha256 bytea CHECK octet_length=32，UNIQUE，001 已建）。
--   * 新增 name（管理识别用）与 last_used_at（最近使用，best-effort 回写）。
--   * 鉴权查找通道：authenticate 钩子在「未绑定租户」状态下按摘要精确查一行。
--     001 的 tenant_isolation 策略要求 app.tenant_id 已绑定，故补一条
--     api_key_auth_lookup（SELECT TO kvmcloud_core_api，仅未过期未撤销行）；
--     策略间 OR 语义，不影响既有租户隔离。该策略暴露的是元数据（hash 摘要、
--     租户/主体、scopes），不含明文，且表级 INSERT/UPDATE 仍受租户策略约束。
BEGIN;

ALTER TABLE kvmcloud_core.api_keys
    ADD COLUMN IF NOT EXISTS name varchar(64) NOT NULL DEFAULT '';
ALTER TABLE kvmcloud_core.api_keys
    ADD COLUMN IF NOT EXISTS last_used_at timestamptz;

CREATE INDEX IF NOT EXISTS api_keys_tenant_created
    ON kvmcloud_core.api_keys (tenant_id, created_at DESC);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_policy
        WHERE polname = 'api_key_auth_lookup'
          AND polrelid = 'kvmcloud_core.api_keys'::regclass) THEN
        CREATE POLICY api_key_auth_lookup ON kvmcloud_core.api_keys
            FOR SELECT TO kvmcloud_core_api
            USING (revoked_at IS NULL AND expires_at > now());
    END IF;
END
$$;

-- 授权（002 从未授予 api_keys）：签发/列表/撤销走租户事务；
-- 鉴权查找走上面的策略（未绑定租户亦可命中）。
GRANT SELECT ON kvmcloud_core.api_keys TO kvmcloud_core_api;
GRANT INSERT ON kvmcloud_core.api_keys TO kvmcloud_core_api;
GRANT UPDATE (revoked_at, last_used_at) ON kvmcloud_core.api_keys TO kvmcloud_core_api;

COMMIT;
