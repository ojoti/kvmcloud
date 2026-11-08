-- 017_worker_vm_state_grants.sql — 命令 worker 收敛建机结果所需的授权（v1.1.1）。
--
-- 背景：Agent 回报 vm.create 结果时，控制面要收敛状态并（失败时）回滚受理阶段
-- 扣掉的资源。004_worker_grants.sql 只给了 worker 对 vms 的 SELECT，于是：
--     ERROR: permission denied for table vms (SQLSTATE 42501)
-- Agent 的回报被 503 拒绝、任务永远卡在 running —— 而 VM 其实已经跑起来了
-- （virsh 里是 running），只是控制面不知道。
--
-- 历史上这个缺口没暴露：测试机此前没有可启动的基础镜像，建机在更早阶段就失败，
-- 从未走到收敛这一步。
--
-- 列的来源是 internal/coreapi/agent_commands.go 的 convergeCreateState：
--   成功：vms(state, observed_version, updated_at) / volumes(state)
--   失败：vms(state, updated_at) / nodes(used_*) / tenant_quotas(used_*, version)
--         shared_bandwidth_pools(guaranteed_kbps, version)
--         bandwidth_policies(min_kbps, shared_pool_id, desired_version)
--
-- 最小权限：只授予这些列，不给表级 UPDATE/DELETE。
BEGIN;

-- 成功路径
GRANT UPDATE (state, observed_version, updated_at)
    ON kvmcloud_core.vms TO kvmcloud_core_command_worker;
GRANT UPDATE (state)
    ON kvmcloud_core.volumes TO kvmcloud_core_command_worker;

-- 失败路径：释放节点占用
GRANT UPDATE (used_vcpus, used_memory_mib, used_disk_gib, used_min_kbps)
    ON kvmcloud_core.nodes TO kvmcloud_core_command_worker;

-- 失败路径：释放租户配额
GRANT UPDATE (used_vms, used_vcpus, used_memory_mib, used_disk_gib, used_min_kbps, version)
    ON kvmcloud_core.tenant_quotas TO kvmcloud_core_command_worker;

-- 失败路径：回滚共享池保障量
GRANT UPDATE (guaranteed_kbps, version)
    ON kvmcloud_core.shared_bandwidth_pools TO kvmcloud_core_command_worker;

-- 失败路径：清空带宽策略的保障/池绑定
GRANT UPDATE (min_kbps, shared_pool_id, desired_version)
    ON kvmcloud_core.bandwidth_policies TO kvmcloud_core_command_worker;

COMMIT;
