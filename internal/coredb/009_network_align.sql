-- 009_network_align.sql — 默认网络网段对齐 virbr0（v0.9.0）。
-- 背景：种子曾写 192.168.124.0/24，而 libvirt 默认 virbr0 实际为
-- 192.168.122.0/24。VM 由 virbr0 DHCP 取 122 段地址，控制面账本却是 124 段，
-- 导致端口转发的 DNAT 目标打空、列表页显示的 IP 不可达。
-- 仅当默认网络仍是旧网段且尚未分配任何地址时对齐（有存量 VM 时保留原值，
-- 避免账本与虚拟机实际地址进一步错位）。
BEGIN;

UPDATE kvmcloud_core.networks n
SET ipv4_cidr = '192.168.122.0/24'
WHERE n.id = '00000000-0000-0000-0000-000000000003'
  AND n.ipv4_cidr = '192.168.124.0/24'::cidr
  AND NOT EXISTS (
    SELECT 1 FROM kvmcloud_core.vm_nics v
    WHERE v.network_id = n.id AND v.private_ipv4 IS NOT NULL
  );

COMMIT;
