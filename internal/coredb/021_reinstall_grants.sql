BEGIN;

-- Only a successful node acknowledgement changes the VM's installed image.
GRANT SELECT (id, tenant_id, state, storage_ref, artifact_sha256)
    ON kvmcloud_core.images TO kvmcloud_core_command_worker;
GRANT UPDATE (image_id, image_source_name)
    ON kvmcloud_core.vms TO kvmcloud_core_command_worker;

COMMIT;
