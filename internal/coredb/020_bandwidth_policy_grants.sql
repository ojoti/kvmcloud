BEGIN;

-- HTTP requests manage desired policy values, never worker observations.
GRANT SELECT (id, tenant_id, nic_id, direction, min_kbps, max_kbps, priority,
              shared_pool_id, desired_version),
      UPDATE (min_kbps, max_kbps, priority, shared_pool_id, desired_version)
    ON kvmcloud_core.bandwidth_policies TO kvmcloud_core_api;

CREATE INDEX IF NOT EXISTS tasks_vm_bandwidth_recent ON kvmcloud_core.tasks(vm_id, created_at DESC, id DESC)
    WHERE kind = 'vm.bandwidth';

COMMIT;
