-- 012_topup_integrity.sql — 充值对账完整性（v0.9.6，审计 H-07）。
--
-- billing_ledger 增加 external_ref（支付流水/凭证号）并建唯一索引：
-- 同一笔支付凭证只能入账一次，重复提交在 DB 层被拒（应用层 409）。
-- 充值入口已收敛为平台管理员代充（topup_platform_only）；本迁移保证
-- 即使鉴权被绕过，"凭空重复入账"也会撞唯一约束。
BEGIN;

ALTER TABLE kvmcloud_core.billing_ledger
    ADD COLUMN IF NOT EXISTS external_ref varchar(128) NOT NULL DEFAULT '';

CREATE UNIQUE INDEX IF NOT EXISTS billing_topup_ref_once
    ON kvmcloud_core.billing_ledger (tenant_id, external_ref)
    WHERE kind = 'topup' AND external_ref <> '';

COMMIT;
