-- 005_console_settings.sql — 控制台系统设置（平台级键值；模块 14）。
-- 与 004 同模式：独立幂等迁移，新装与存量库同路径补建。
-- 平台级配置（TLS 域名等元数据），非租户数据：不进 RLS 租户隔离列表；
-- 私钥/证书本身绝不入库（落主控数据目录 tls/，0600，由 tlsmgr 管理）。
BEGIN;

CREATE TABLE IF NOT EXISTS kvmcloud_core.console_settings (
    key        varchar(128) PRIMARY KEY,
    value      jsonb NOT NULL DEFAULT '{}'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT now()
);

REVOKE ALL ON kvmcloud_core.console_settings FROM PUBLIC;
GRANT SELECT, INSERT, UPDATE ON kvmcloud_core.console_settings TO kvmcloud_core_api;
GRANT SELECT ON kvmcloud_core.console_settings TO kvmcloud_core_enrollment;

COMMIT;
