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

    IF NOT EXISTS (
        SELECT 1 FROM pg_policy
        WHERE polname = 'local_images_platform_manage'
          AND polrelid = 'kvmcloud_core.local_images'::regclass
    ) THEN
        CREATE POLICY local_images_platform_manage
            ON kvmcloud_core.local_images
            FOR ALL TO kvmcloud_core_api
            USING (
                tenant_id IS NULL AND
                nullif(current_setting('app.platform_read', true), '') = 'true'
            )
            WITH CHECK (
                tenant_id IS NULL AND
                nullif(current_setting('app.platform_read', true), '') = 'true'
            );
    END IF;
END
$$;

COMMIT;
