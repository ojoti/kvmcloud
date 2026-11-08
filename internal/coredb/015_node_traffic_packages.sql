-- 015_node_traffic_packages.sql — 流量包绑定计算节点（v1.0.0）。
--
-- 需求：流量包可按节点设置，由主控统一管理；新增时下发到该节点，由节点
-- 本地入账。现有租户级流量包（node_id IS NULL）保持兼容，继续参与全局 FIFO
-- 抵扣；带 node_id 的包只抵扣该节点上 VM 产生的用量。
BEGIN;

ALTER TABLE kvmcloud_core.traffic_packages
    ADD COLUMN IF NOT EXISTS node_id uuid REFERENCES kvmcloud_core.nodes(id);
-- 外部系统推送的包 ID（调用方自带，便于与计费系统对账）。
ALTER TABLE kvmcloud_core.traffic_packages
    ADD COLUMN IF NOT EXISTS external_ref varchar(128) NOT NULL DEFAULT '';

-- 节点级 FIFO 抵扣索引：按节点取包（NULL 分组走原索引）。
CREATE INDEX IF NOT EXISTS traffic_packages_node_fifo
    ON kvmcloud_core.traffic_packages (node_id, purchased_at, id)
    WHERE remaining_bytes > 0 AND node_id IS NOT NULL;

-- 同一外部系统的包 ID 只能入账一次（重复推送幂等）。
CREATE UNIQUE INDEX IF NOT EXISTS traffic_packages_external_once
    ON kvmcloud_core.traffic_packages (tenant_id, external_ref)
    WHERE external_ref <> '';

COMMIT;
