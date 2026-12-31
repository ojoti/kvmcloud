BEGIN;

-- 014 已将活跃名称限定在节点内，旧的租户级唯一约束仍会阻拦第二台节点。
-- 先建立新索引，再移除旧约束；失败和下架的历史不占用可用镜像的位置。
CREATE UNIQUE INDEX IF NOT EXISTS local_images_active_remote_node
    ON kvmcloud_core.local_images (tenant_id, source_id, remote_image_id, node_id)
    WHERE pull_state NOT IN ('failed', 'retired');
ALTER TABLE kvmcloud_core.local_images
    DROP CONSTRAINT IF EXISTS local_images_tenant_id_source_id_remote_image_id_key;

GRANT UPDATE (os_type, updated_at) ON kvmcloud_core.local_images TO kvmcloud_core_api;

COMMIT;
