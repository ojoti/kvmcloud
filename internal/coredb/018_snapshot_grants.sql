-- 快照创建需要锁卷，回报只需读取目标标识和修改快照状态。
BEGIN;

GRANT UPDATE (name) ON kvmcloud_core.volumes TO kvmcloud_core_api;
GRANT INSERT (id, tenant_id, volume_id, name, consistency, state), UPDATE (state)
    ON kvmcloud_core.volume_snapshots TO kvmcloud_core_api;
GRANT SELECT (id, tenant_id, volume_id, state), UPDATE (state)
    ON kvmcloud_core.volume_snapshots TO kvmcloud_core_command_worker;

-- 与已有 tenant_isolation 取交集，命令只作用于当前节点上的卷。
DROP POLICY IF EXISTS command_worker_snapshot_node ON kvmcloud_core.volume_snapshots;
CREATE POLICY command_worker_snapshot_node ON kvmcloud_core.volume_snapshots
    AS RESTRICTIVE FOR ALL TO kvmcloud_core_command_worker
    USING (EXISTS (
        SELECT 1 FROM kvmcloud_core.volumes v
        WHERE v.id = volume_snapshots.volume_id
          AND v.tenant_id = volume_snapshots.tenant_id
          AND v.node_id = nullif(current_setting('app.node_id', true), '')::uuid
    ));

COMMIT;
