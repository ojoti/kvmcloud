BEGIN;

-- An expired VM must not reclaim a name already reused by a live instance.
CREATE UNIQUE INDEX IF NOT EXISTS vms_active_name ON kvmcloud_core.vms(tenant_id, name)
    WHERE state NOT IN ('deleted', 'purging', 'recycled');
DROP INDEX IF EXISTS kvmcloud_core.vms_live_name;

CREATE INDEX IF NOT EXISTS tasks_vm_failed_purges ON kvmcloud_core.tasks(vm_id, updated_at)
    WHERE kind = 'vm.purge' AND state = 'failed';

-- Tenant-side recycle and restore requests lock the VM and record intent only.
GRANT UPDATE (state, pre_delete_state, deleted_at, purge_after, desired_version, updated_at)
    ON kvmcloud_core.vms TO kvmcloud_core_api;

-- Purge detaches independent data disks; it must not attach them or touch another node.
GRANT UPDATE (vm_id) ON kvmcloud_core.volumes TO kvmcloud_core_command_worker;
DROP POLICY IF EXISTS command_worker_volume_update ON kvmcloud_core.volumes;
CREATE POLICY command_worker_volume_update ON kvmcloud_core.volumes
    AS RESTRICTIVE FOR UPDATE TO kvmcloud_core_command_worker
    USING (
        node_id = nullif(current_setting('app.node_id', true), '')::uuid
        AND (role = 'root' OR EXISTS (
            SELECT 1 FROM kvmcloud_core.vms m
            WHERE m.id = volumes.vm_id AND m.tenant_id = volumes.tenant_id
              AND m.node_id = volumes.node_id AND m.state = 'purging'
        ))
    )
    WITH CHECK (
        node_id = nullif(current_setting('app.node_id', true), '')::uuid
        AND (role = 'root' OR vm_id IS NULL)
    );

COMMIT;
