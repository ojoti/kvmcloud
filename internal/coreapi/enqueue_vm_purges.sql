WITH candidates AS MATERIALIZED (
    SELECT v.id, v.tenant_id, v.node_id
    FROM kvmcloud_core.vms v
    WHERE v.node_id = $1 AND v.state = 'deleted' AND v.purge_after <= now()
      AND NOT EXISTS (
          SELECT 1 FROM kvmcloud_core.tasks t
          WHERE t.vm_id = v.id AND t.state IN ('pending','running','unknown')
      )
      AND NOT EXISTS (
          SELECT 1 FROM kvmcloud_core.tasks t
          WHERE t.vm_id = v.id AND t.kind = 'vm.purge' AND t.state = 'failed'
            AND t.updated_at > now() - interval '5 minutes'
      )
    ORDER BY v.purge_after, v.id
    LIMIT $2
    FOR UPDATE OF v SKIP LOCKED
), transitioned AS (
    UPDATE kvmcloud_core.vms v
    SET state = 'purging', desired_version = desired_version + 1, updated_at = now()
    FROM candidates c
    WHERE v.id = c.id AND v.state = 'deleted' AND v.purge_after <= now()
    RETURNING v.id, v.tenant_id, v.node_id
), created_tasks AS (
    INSERT INTO kvmcloud_core.tasks (id, tenant_id, vm_id, node_id, kind)
    SELECT gen_random_uuid(), tenant_id, id, node_id, 'vm.purge'
    FROM transitioned
    RETURNING id, tenant_id, vm_id, node_id
)
INSERT INTO kvmcloud_core.outbox_events (id, tenant_id, task_id, node_id, subject, payload)
SELECT gen_random_uuid(), tenant_id, id, node_id,
       'kvmcloud.commands.' || node_id::text, jsonb_build_object('vm_id', vm_id)
FROM created_tasks
RETURNING id
