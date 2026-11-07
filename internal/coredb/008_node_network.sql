-- 008_node_network.sql — 节点网络模式配置（v0.8.0）。
-- 与 004~007 同模式：独立幂等迁移，新装与存量库同路径补建。
-- 设计要点：
--   * 每节点一份网络配置：mode（nat|bridge）、public_ip、wan_iface。
--     NAT 模式下 public_ip 作为该节点的公网出口（端口转发 DNAT 目标），
--     wan_iface 是主机承载该公网地址的网卡（Agent 侧 masquerade 出接口）。
--   * public_ip 允许为空（仅内网/桥接场景）；非空时必须是合法 IPv4 /32 语义
--     （inet 列 + family=4 CHECK）。
--   * wan_iface 由控制面下发给 Agent，禁止交给 Agent 自动探测（首块非 lo 网卡
--     可能是管理网口）。合法性在 API 侧用与 Agent 相同白名单校验。
--   * public_ips.description：前端 NAT 页已引用该字段（此前无列，属无效引用）。
BEGIN;

ALTER TABLE kvmcloud_core.nodes
    ADD COLUMN IF NOT EXISTS network_mode text NOT NULL DEFAULT 'nat';
ALTER TABLE kvmcloud_core.nodes
    DROP CONSTRAINT IF EXISTS nodes_network_mode_check;
ALTER TABLE kvmcloud_core.nodes
    ADD CONSTRAINT nodes_network_mode_check CHECK (network_mode IN ('nat','bridge'));

ALTER TABLE kvmcloud_core.nodes
    ADD COLUMN IF NOT EXISTS public_ip inet;
ALTER TABLE kvmcloud_core.nodes
    DROP CONSTRAINT IF EXISTS nodes_public_ip_v4_check;
ALTER TABLE kvmcloud_core.nodes
    ADD CONSTRAINT nodes_public_ip_v4_check
    CHECK (public_ip IS NULL OR (family(public_ip) = 4 AND masklen(public_ip) = 32));

ALTER TABLE kvmcloud_core.nodes
    ADD COLUMN IF NOT EXISTS wan_iface varchar(15) NOT NULL DEFAULT '';

ALTER TABLE kvmcloud_core.public_ips
    ADD COLUMN IF NOT EXISTS description varchar(512) NOT NULL DEFAULT '';

COMMIT;
