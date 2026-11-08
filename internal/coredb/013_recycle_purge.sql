-- 013_recycle_purge.sql — restore/purge state machine and node-scoped purge worker.
BEGIN;

-- 存量库补列：001 新装有 updated_at，旧建库没有（013 的 GRANT/SET 引用它，
-- 缺列会让整条迁移 42703 失败并降级）。
ALTER TABLE kvmcloud_core.vms ADD COLUMN IF NOT EXISTS updated_at timestamptz;
ALTER TABLE kvmcloud_core.vms ADD COLUMN IF NOT EXISTS pre_delete_state text NOT NULL DEFAULT '';
ALTER TABLE kvmcloud_core.vms ADD COLUMN IF NOT EXISTS deleted_at timestamptz;
ALTER TABLE kvmcloud_core.vms ADD COLUMN IF NOT EXISTS purge_after timestamptz;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM kvmcloud_core.console_settings
        WHERE key = 'migration.013_recycle_purge') THEN
        EXECUTE 'ALTER TABLE kvmcloud_core.vms DROP CONSTRAINT IF EXISTS vms_state_check';
        EXECUTE $ddl$ALTER TABLE kvmcloud_core.vms ADD CONSTRAINT vms_state_check CHECK (state IN
            ('creating','running','stopped','resizing','adopting','migrating',
             'recycling','restoring','purging','recycled','deleting','deleted','error'))$ddl$;

        EXECUTE 'DROP INDEX IF EXISTS kvmcloud_core.vms_live_name';
        EXECUTE $ddl$CREATE UNIQUE INDEX vms_live_name ON kvmcloud_core.vms(tenant_id, name)
            WHERE state NOT IN ('deleted','recycled')$ddl$;
        EXECUTE 'DROP INDEX IF EXISTS kvmcloud_core.vms_node';
        EXECUTE $ddl$CREATE INDEX vms_node ON kvmcloud_core.vms(node_id)
            WHERE state NOT IN ('deleted','recycled')$ddl$;
        EXECUTE 'DROP INDEX IF EXISTS kvmcloud_core.vms_recycle';
        EXECUTE 'CREATE INDEX vms_recycle ON kvmcloud_core.vms(node_id, purge_after) WHERE state = ''deleted''';
        INSERT INTO kvmcloud_core.console_settings (key, value)
            VALUES ('migration.013_recycle_purge', '{}'::jsonb)
            ON CONFLICT (key) DO NOTHING;
    END IF;
END
$$;

-- The command worker can only schedule a purge for an expired VM on the
-- authenticated node, and can only finalize accounting for its task tenant.
GRANT SELECT, UPDATE (state, node_id, desired_version, updated_at, pre_delete_state,
    deleted_at, purge_after) ON kvmcloud_core.vms TO kvmcloud_core_command_worker;
GRANT INSERT (id, tenant_id, vm_id, node_id, kind)
    ON kvmcloud_core.tasks TO kvmcloud_core_command_worker;
-- 任务终态收敛（镜像同步 worker / 回收确认）：更新状态与脱敏结果。
GRANT UPDATE (state, safe_result, updated_at, error_code)
    ON kvmcloud_core.tasks TO kvmcloud_core_command_worker;

-- 镜像源目录同步（v0.9.6）：worker 把解析出的镜像写进 remote_images
-- （该表历史上只有 SELECT 授权 —— 同步 worker 从未存在）。
GRANT SELECT, INSERT, UPDATE (download_url, last_seen_at)
    ON kvmcloud_core.remote_images TO kvmcloud_core_command_worker;
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_policy
        WHERE polname = 'remote_images_worker_write'
          AND polrelid = 'kvmcloud_core.remote_images'::regclass) THEN
        CREATE POLICY remote_images_worker_write ON kvmcloud_core.remote_images
            FOR ALL TO kvmcloud_core_command_worker
            USING (true) WITH CHECK (true);
    END IF;
END
$$;
GRANT INSERT (id, tenant_id, task_id, node_id, subject, payload)
    ON kvmcloud_core.outbox_events TO kvmcloud_core_command_worker;
GRANT UPDATE (used_vcpus, used_memory_mib, used_disk_gib, used_min_kbps)
    ON kvmcloud_core.nodes TO kvmcloud_core_command_worker;
GRANT UPDATE (used_vms, used_vcpus, used_memory_mib, used_disk_gib,
    used_min_kbps, version) ON kvmcloud_core.tenant_quotas TO kvmcloud_core_command_worker;
GRANT SELECT ON kvmcloud_core.vm_nics, kvmcloud_core.bandwidth_policies,
    kvmcloud_core.bandwidth_leases, kvmcloud_core.resource_reservations,
    kvmcloud_core.volumes, kvmcloud_core.tenant_quotas,
    kvmcloud_core.shared_bandwidth_pools,
    kvmcloud_core.port_forwardings, kvmcloud_core.public_ips TO kvmcloud_core_command_worker;
GRANT UPDATE (private_ipv4, private_ipv6)
    ON kvmcloud_core.vm_nics TO kvmcloud_core_command_worker;
GRANT UPDATE (min_kbps, shared_pool_id, desired_version)
    ON kvmcloud_core.bandwidth_policies TO kvmcloud_core_command_worker;
GRANT UPDATE (guaranteed_kbps, leased_kbps, version)
    ON kvmcloud_core.shared_bandwidth_pools TO kvmcloud_core_command_worker;
GRANT UPDATE (state) ON kvmcloud_core.bandwidth_leases,
    kvmcloud_core.volumes TO kvmcloud_core_command_worker;
GRANT UPDATE (state, released_at)
    ON kvmcloud_core.resource_reservations TO kvmcloud_core_command_worker;
GRANT UPDATE (state, desired_version)
    ON kvmcloud_core.port_forwardings TO kvmcloud_core_command_worker;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'command_worker_node_vms'
        AND polrelid = 'kvmcloud_core.vms'::regclass) THEN
        CREATE POLICY command_worker_node_vms ON kvmcloud_core.vms
            FOR ALL TO kvmcloud_core_command_worker
            USING (node_id = nullif(current_setting('app.node_id', true), '')::uuid)
            WITH CHECK (node_id = nullif(current_setting('app.node_id', true), '')::uuid);
    ELSIF EXISTS (SELECT 1 FROM pg_policy
        WHERE polname = 'command_worker_node_vms'
          AND polrelid = 'kvmcloud_core.vms'::regclass
          AND (pg_get_expr(polqual, polrelid) LIKE '%tenant_id%'
            OR pg_get_expr(polwithcheck, polrelid) LIKE '%tenant_id%')) THEN
        ALTER POLICY command_worker_node_vms ON kvmcloud_core.vms
            USING (node_id = nullif(current_setting('app.node_id', true), '')::uuid)
            WITH CHECK (node_id = nullif(current_setting('app.node_id', true), '')::uuid);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'command_worker_node_scope'
        AND polrelid = 'kvmcloud_core.vms'::regclass) THEN
        CREATE POLICY command_worker_node_scope ON kvmcloud_core.vms
            AS RESTRICTIVE FOR ALL TO kvmcloud_core_command_worker
            USING (node_id = nullif(current_setting('app.node_id', true), '')::uuid)
            WITH CHECK (node_id = nullif(current_setting('app.node_id', true), '')::uuid OR
                (state = 'migrating' AND
                 node_id = nullif(current_setting('app.migration_target_node', true), '')::uuid));
    ELSE
        ALTER POLICY command_worker_node_scope ON kvmcloud_core.vms
            USING (node_id = nullif(current_setting('app.node_id', true), '')::uuid)
            WITH CHECK (node_id = nullif(current_setting('app.node_id', true), '')::uuid OR
                (state = 'migrating' AND
                 node_id = nullif(current_setting('app.migration_target_node', true), '')::uuid));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'command_worker_node_public_ips'
        AND polrelid = 'kvmcloud_core.public_ips'::regclass) THEN
        CREATE POLICY command_worker_node_public_ips ON kvmcloud_core.public_ips
            FOR SELECT TO kvmcloud_core_command_worker
            USING (gateway_node_id = nullif(current_setting('app.node_id', true), '')::uuid);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'command_worker_node_vm_nics'
        AND polrelid = 'kvmcloud_core.vm_nics'::regclass) THEN
        CREATE POLICY command_worker_node_vm_nics ON kvmcloud_core.vm_nics
            FOR SELECT TO kvmcloud_core_command_worker
            USING (EXISTS (SELECT 1 FROM kvmcloud_core.vms v
                WHERE v.id = vm_nics.vm_id AND v.tenant_id = vm_nics.tenant_id
                  AND v.node_id = nullif(current_setting('app.node_id', true), '')::uuid));
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_policy WHERE polname = 'command_worker_node_port_forwardings'
        AND polrelid = 'kvmcloud_core.port_forwardings'::regclass) THEN
        CREATE POLICY command_worker_node_port_forwardings ON kvmcloud_core.port_forwardings
            FOR ALL TO kvmcloud_core_command_worker
            USING (EXISTS (SELECT 1 FROM kvmcloud_core.public_ips p
                WHERE p.id = port_forwardings.public_ip_id
                  AND p.tenant_id = port_forwardings.tenant_id
                  AND p.gateway_node_id = nullif(current_setting('app.node_id', true), '')::uuid))
            WITH CHECK (EXISTS (SELECT 1 FROM kvmcloud_core.public_ips p
                WHERE p.id = port_forwardings.public_ip_id
                  AND p.tenant_id = port_forwardings.tenant_id
                  AND p.gateway_node_id = nullif(current_setting('app.node_id', true), '')::uuid));
    END IF;
END
$$;

COMMIT;
