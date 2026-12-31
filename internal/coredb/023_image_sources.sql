BEGIN;
SET LOCAL search_path = kvmcloud_core, pg_catalog;

-- Accept dotted versions like 24.04 without admitting dot segments.
ALTER TABLE image_sources DROP CONSTRAINT IF EXISTS image_sources_base_url_check;
ALTER TABLE image_sources ADD CONSTRAINT image_sources_base_url_check CHECK (
    base_url ~ '^https://[A-Za-z0-9.:\[\]-]+(/([A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*)?)*$'
);

GRANT UPDATE (domain_allowlist, egress_bytes_limit, description)
    ON image_sources TO kvmcloud_core_api;
CREATE INDEX IF NOT EXISTS tasks_image_source_recent
    ON tasks (tenant_id, (safe_result->>'image_source_id'), created_at DESC, id DESC)
    WHERE kind = 'image.source.sync';

-- Only extend installations that still use the original platform catalog.
-- Recording the decision also respects subsequent manual removals.
DO $$
BEGIN
    INSERT INTO console_settings (key, value)
        VALUES ('image_cloud_sources_seeded', '{}'::jsonb) ON CONFLICT DO NOTHING;
    IF FOUND AND EXISTS (
        SELECT 1 FROM image_sources WHERE tenant_id IS NULL
        AND id BETWEEN '00000000-0000-0000-0002-000000000001' AND '00000000-0000-0000-0002-000000000008'
    ) THEN
        ALTER TABLE image_sources NO FORCE ROW LEVEL SECURITY;
        INSERT INTO image_sources
            (id, name, kind, base_url, egress_bytes_limit, domain_allowlist, priority, description)
        SELECT v.id, v.name, 'overseas', 'https://' || v.host || v.path, 10737418240,
               ARRAY[v.host], v.priority, v.description
        FROM (VALUES
            ('00000000-0000-0000-0002-000000000009'::uuid, 'ubuntu-cloud-24.04',
             'cloud-images.ubuntu.com', '/releases/noble/release/', 5,
             'Ubuntu 24.04 LTS 云镜像，支持 x86_64 和 ARM64。由 Canonical 提供镜像和 SHA-256 清单。'),
            ('00000000-0000-0000-0002-000000000010'::uuid, 'rocky-cloud-9',
             'download.rockylinux.org', '/pub/rocky/9/images/x86_64/', 8,
             'Rocky Linux 9 官方云镜像，包含 GenericCloud QCOW2（x86_64）。镜像及校验清单由 Rocky Linux 提供。')
        ) AS v(id, name, host, path, priority, description)
        WHERE NOT EXISTS (SELECT 1 FROM image_sources s WHERE s.tenant_id IS NULL AND s.name = v.name)
        ON CONFLICT DO NOTHING;
        ALTER TABLE image_sources FORCE ROW LEVEL SECURITY;
    END IF;
END
$$;
COMMIT;
