-- 014_node_local_images.sql - bind local image artifacts to a compute node.
BEGIN;

ALTER TABLE kvmcloud_core.local_images
    ADD COLUMN IF NOT EXISTS node_id uuid REFERENCES kvmcloud_core.nodes(id);

DROP INDEX IF EXISTS kvmcloud_core.local_images_active_name;
CREATE UNIQUE INDEX IF NOT EXISTS local_images_active_name
    ON kvmcloud_core.local_images(
        name,
        COALESCE(tenant_id, '00000000-0000-0000-0000-000000000000'::uuid),
        COALESCE(node_id, '00000000-0000-0000-0000-000000000001'::uuid)
    )
    WHERE pull_state NOT IN ('failed', 'retired');
CREATE INDEX IF NOT EXISTS local_images_node
    ON kvmcloud_core.local_images(node_id, updated_at)
    WHERE node_id IS NOT NULL AND pull_state NOT IN ('retired');

GRANT SELECT, INSERT (id, tenant_id, source_id, remote_image_id, name, os_type, node_id, pull_state),
    UPDATE (pull_state, error_code, desired_version)
    ON kvmcloud_core.local_images TO kvmcloud_core_api;
GRANT SELECT, UPDATE (storage_ref, size_bytes, observed_sha256, observed_version,
    pull_state, error_code, updated_at)
    ON kvmcloud_core.local_images TO kvmcloud_core_command_worker;

DROP POLICY IF EXISTS command_worker_node_local_images
    ON kvmcloud_core.local_images;
CREATE POLICY command_worker_node_local_images
    ON kvmcloud_core.local_images
    AS RESTRICTIVE FOR ALL TO kvmcloud_core_command_worker
    USING (node_id = nullif(current_setting('app.node_id', true), '')::uuid)
    WITH CHECK (node_id = nullif(current_setting('app.node_id', true), '')::uuid);

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM pg_policy
        WHERE polname = 'command_worker_local_images_access'
          AND polrelid = 'kvmcloud_core.local_images'::regclass
    ) THEN
        CREATE POLICY command_worker_local_images_access
            ON kvmcloud_core.local_images
            FOR ALL TO kvmcloud_core_command_worker
            USING (true)
            WITH CHECK (true);
    END IF;
END
$$;

-- 平台公共镜像（tenant_id IS NULL）的写通道。
-- ⚠️ 不能限定 TO kvmcloud_core_api：HTTP 连接实际用属主 kvmcloud 角色，
-- 角色不匹配时该 permissive 策略不生效，平台镜像插入会被 RLS 全拒（503）。
-- 安全边界由 USING 里的 platform_read 守卫承担（handler 只有在调用者持
-- platform:read 时才 set_config）。
DROP POLICY IF EXISTS local_images_platform_manage
    ON kvmcloud_core.local_images;
CREATE POLICY local_images_platform_manage
    ON kvmcloud_core.local_images
    FOR ALL
    USING (
        tenant_id IS NULL AND
        nullif(current_setting('app.platform_read', true), '') = 'true'
    )
    WITH CHECK (
        tenant_id IS NULL AND
        nullif(current_setting('app.platform_read', true), '') = 'true'
    );

-- 镜像源目录同步（v0.9.7）：worker upsert remote_images。
-- 表级 INSERT + 列级 UPDATE（ON CONFLICT DO UPDATE 需要后者）；
-- 只给列级 UPDATE 会连带丢掉表级 INSERT 之外的能力，必须两条分开写。
GRANT SELECT, INSERT ON kvmcloud_core.remote_images TO kvmcloud_core_command_worker;
GRANT UPDATE (download_url, sha256, last_seen_at)
    ON kvmcloud_core.remote_images TO kvmcloud_core_command_worker;

COMMIT;
