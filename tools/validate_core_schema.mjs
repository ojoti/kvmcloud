// Optional validation runtime: @electric-sql/pglite, outside app dependencies.
// node tools/validate_core_schema.mjs <path-to-pglite-dist-index.js>
import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

const modulePath = process.argv[2];
if (!modulePath) throw new Error('Pass the path to the PGlite module');
const { PGlite } = await import(pathToFileURL(resolve(modulePath)).href);
const db = new PGlite();
const migrationDir = new URL('../internal/coredb/', import.meta.url);
const tenantA = 'aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa';
const tenantB = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb';
const actor = 'cccccccc-cccc-4ccc-8ccc-cccccccccccc';
const cluster = 'dddddddd-dddd-4ddd-8ddd-dddddddddddd';
const node = 'eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee';
const image = 'ffffffff-ffff-4fff-8fff-ffffffffffff';
const networkA = '11111111-1111-4111-8111-111111111111';
const networkB = '22222222-2222-4222-8222-222222222222';
const vmA = '33333333-3333-4333-8333-333333333333';
const vmB = '44444444-4444-4444-8444-444444444444';
let passed = 0;

async function check(name, fn) {
  await fn();
  passed++;
  console.log(`PASS ${name}`);
}

async function asTenant(tenant, fn) {
  await db.exec('BEGIN; SET LOCAL ROLE kvmcloud_core_api;');
  try {
    if (tenant) await db.query("SELECT set_config('app.tenant_id', $1, true)", [tenant]);
    return await fn();
  } finally {
    await db.exec('ROLLBACK;');
  }
}

async function reject(sql, code) {
  await assert.rejects(db.exec(sql), error => error.code === code);
}

try {
  await check('baseline and least-privilege roles apply', async () => {
    const files = readdirSync(migrationDir).filter(name => /^\d{3}_.*\.sql$/.test(name)).sort();
    assert.equal(files[0], '001_schema.sql');
    for (const file of files) {
      await db.exec(readFileSync(new URL(file, migrationDir), 'utf8'));
    }
  });
  await db.exec(`
    INSERT INTO kvmcloud_core.tenants(id,name) VALUES ('${tenantA}','a'),('${tenantB}','b');
    INSERT INTO kvmcloud_core.principals(id,subject) VALUES ('${actor}','oidc:test');
    INSERT INTO kvmcloud_core.clusters(id,name,region) VALUES ('${cluster}','test','test');
    INSERT INTO kvmcloud_core.networks(id,tenant_id,cluster_id,name)
      VALUES ('${networkA}','${tenantA}','${cluster}','a'),('${networkB}','${tenantB}','${cluster}','b');
    INSERT INTO kvmcloud_core.images(id,name,artifact_sha256,storage_ref,state,min_disk_gib)
      VALUES ('${image}','test',decode(repeat('00',32),'hex'),'image:test','ready',1);
    INSERT INTO kvmcloud_core.nodes(id,cluster_id,hostname,agent_spki_sha256,state,schedulable,
      physical_vcpus,physical_memory_mib,physical_disk_gib,physical_nic_kbps)
      VALUES ('${node}','${cluster}','test',decode(repeat('01',32),'hex'),'online',true,8,16384,500,1000000);
    INSERT INTO kvmcloud_core.tenant_quotas(tenant_id,max_vms,max_vcpus,max_memory_mib,max_disk_gib,max_min_kbps)
      VALUES ('${tenantA}',10,32,65536,1000,1000000),('${tenantB}',10,32,65536,1000,1000000);
    INSERT INTO kvmcloud_core.vms(id,tenant_id,node_id,image_id,network_id,name,vcpus,memory_mib,root_disk_gib)
      VALUES ('${vmA}','${tenantA}','${node}','${image}','${networkA}','a',1,128,1),
             ('${vmB}','${tenantB}','${node}','${image}','${networkB}','b',1,128,1);
  `);
  await check('RLS exposes only the active tenant', async () => {
    await asTenant(tenantA, async () => {
      const result = await db.query('SELECT id FROM kvmcloud_core.vms');
      assert.deepEqual(result.rows, [{ id: vmA }]);
    });
    await asTenant(null, async () => {
      assert.equal((await db.query('SELECT id FROM kvmcloud_core.vms')).rows.length, 0);
    });
  });
  await check('public images are readable; tenant network metadata can be locked', async () => {
    await asTenant(tenantA, async () => {
      assert.equal((await db.query('SELECT id FROM kvmcloud_core.images')).rows.length, 1);
      assert.equal((await db.query('SELECT id FROM kvmcloud_core.networks FOR SHARE')).rows.length, 1);
      assert.equal((await db.query('SELECT id FROM kvmcloud_core.tenants FOR SHARE')).rows.length, 1);
    });
  });
  await check('HTTP role can atomically reserve four dimensions', async () => {
    await asTenant(tenantA, async () => {
      const result = await db.query(`UPDATE kvmcloud_core.nodes SET
        used_vcpus=used_vcpus+1, used_memory_mib=used_memory_mib+128,
        used_disk_gib=used_disk_gib+1, used_min_kbps=used_min_kbps+10
        WHERE id=$1 AND used_vcpus::numeric+1 <= floor(physical_vcpus::numeric*cpu_ratio)
        RETURNING used_vcpus,used_memory_mib,used_disk_gib,used_min_kbps`, [node]);
      assert.equal(result.rows[0].used_vcpus, 1);
      assert.equal(result.rows[0].used_memory_mib, 128);
      assert.equal(result.rows[0].used_disk_gib, 1);
      assert.equal(result.rows[0].used_min_kbps, 10);
    });
    const result = await db.query('SELECT used_vcpus FROM kvmcloud_core.nodes WHERE id=$1', [node]);
    assert.equal(result.rows[0].used_vcpus, 0);
  });
  await check('node over-allocation and negative quotas are rejected', async () => {
    await reject(`UPDATE kvmcloud_core.nodes SET used_vcpus=33 WHERE id='${node}'`, '23514');
    await reject(`UPDATE kvmcloud_core.tenant_quotas SET used_disk_gib=-1 WHERE tenant_id='${tenantA}'`, '23514');
  });
  await check('composite foreign key rejects cross-tenant network reference', async () => {
    await reject(`INSERT INTO kvmcloud_core.vms(id,tenant_id,node_id,network_id,name,vcpus,memory_mib,root_disk_gib)
      VALUES (gen_random_uuid(),'${tenantA}','${node}','${networkB}','cross',1,128,1)`, '23503');
  });
  await check('TCP rules cannot exploit SQL NULL checks', async () => {
    await db.exec(`INSERT INTO kvmcloud_core.security_groups(id,tenant_id,name)
      VALUES ('55555555-5555-4555-8555-555555555555','${tenantA}','default')`);
    await reject(`INSERT INTO kvmcloud_core.security_group_rules(id,tenant_id,group_id,direction,ethertype,protocol,remote_cidr)
      VALUES (gen_random_uuid(),'${tenantA}','55555555-5555-4555-8555-555555555555','ingress',4,'tcp','0.0.0.0/0')`, '23514');
  });
  await check('tenant can recycle and restore its own VM but cannot change observed state', async () => {
    await asTenant(tenantA, async () => {
      const locked = await db.query('SELECT id FROM kvmcloud_core.vms FOR UPDATE');
      assert.deepEqual(locked.rows, [{ id: vmA }]);
      const moved = await db.query(`UPDATE kvmcloud_core.vms SET
        pre_delete_state=state, state='recycling', deleted_at=now(), purge_after=now()+interval '7 days',
        desired_version=desired_version+1 RETURNING id`);
      assert.deepEqual(moved.rows, [{ id: vmA }]);
      await db.exec('SET LOCAL ROLE kvmcloud_core_command_worker');
      await db.query("SELECT set_config('app.node_id', $1, true)", [node]);
      await db.query("UPDATE kvmcloud_core.vms SET state='deleted' WHERE id=$1", [vmA]);
      await db.exec('SET LOCAL ROLE kvmcloud_core_api');
      const restored = await db.query(`UPDATE kvmcloud_core.vms SET state='restoring',
        desired_version=desired_version+1, updated_at=now()
        WHERE id=$1 AND state='deleted' AND purge_after>now() RETURNING id`, [vmA]);
      assert.deepEqual(restored.rows, [{ id: vmA }]);
    });
    await assert.rejects(asTenant(tenantA, () => db.exec('UPDATE kvmcloud_core.vms SET observed_version=desired_version')),
      error => error.code === '42501');
  });
  await check('purge permits name reuse and retries without reopening expired retention', async () => {
    const sql = readFileSync(new URL('../internal/coreapi/enqueue_vm_purges.sql', import.meta.url), 'utf8');
    const schedule = async () => (await db.query(sql, [node, 8])).rows.length;
    await db.exec('BEGIN');
    try {
      await db.query(`UPDATE kvmcloud_core.vms SET state='deleted',
        deleted_at=now()-interval '8 days', purge_after=now()-interval '1 day' WHERE id=$1`, [vmA]);
      await db.query(`INSERT INTO kvmcloud_core.vms(id,tenant_id,node_id,image_id,network_id,name,vcpus,memory_mib,root_disk_gib)
        VALUES (gen_random_uuid(),$1,$2,$3,$4,'a',1,128,1)`, [tenantA, node, image, networkA]);
      await db.exec('SAVEPOINT before_restore');
      await reject(`UPDATE kvmcloud_core.vms SET state='restoring' WHERE id='${vmA}'`, '23505');
      await db.exec('ROLLBACK TO SAVEPOINT before_restore');
      await db.exec('SET LOCAL ROLE kvmcloud_core_command_worker');
      await db.query("SELECT set_config('app.node_id', $1, true)", [node]);
      assert.equal(await schedule(), 1);
      assert.equal(await schedule(), 0);
      const task = await db.query(`SELECT t.id, e.payload FROM kvmcloud_core.tasks t
        JOIN kvmcloud_core.outbox_events e ON e.task_id=t.id WHERE t.kind='vm.purge' AND t.vm_id=$1`, [vmA]);
      assert.deepEqual(task.rows[0].payload, { vm_id: vmA });
      await db.query("UPDATE kvmcloud_core.tasks SET state='failed', updated_at=now() WHERE id=$1", [task.rows[0].id]);
      await db.query("UPDATE kvmcloud_core.vms SET state='deleted', updated_at=now() WHERE id=$1", [vmA]);
      assert.equal(await schedule(), 0);
      const expired = await db.query('SELECT purge_after<=now() AS expired FROM kvmcloud_core.vms WHERE id=$1', [vmA]);
      assert.equal(expired.rows[0].expired, true);
      await db.query("UPDATE kvmcloud_core.tasks SET updated_at=now()-interval '5 minutes' WHERE id=$1", [task.rows[0].id]);
      assert.equal(await schedule(), 1);
    } finally {
      await db.exec('ROLLBACK');
    }
  });
  await check('HTTP role can update only its own desired bandwidth policy', async () => {
    const nic = '11111111-1111-4111-8111-000000000009';
    await asTenant(tenantA, async () => {
      await db.query(`INSERT INTO kvmcloud_core.vm_nics (id,tenant_id,vm_id,network_id,mac)
        VALUES ($1,$2,$3,$4,'52:54:00:00:00:09')`, [nic, tenantA, vmA, networkA]);
      await db.query(`INSERT INTO kvmcloud_core.bandwidth_policies (id,tenant_id,nic_id,min_kbps,max_kbps)
        VALUES (gen_random_uuid(),$1,$2,1000,5000)`, [tenantA, nic]);
      const apply = `UPDATE kvmcloud_core.bandwidth_policies
        SET min_kbps=0, max_kbps=10000, priority=50, shared_pool_id=NULL, desired_version=desired_version+1
        WHERE nic_id=$1 AND direction='egress' RETURNING min_kbps, max_kbps, desired_version`;
      await db.query("SELECT set_config('app.tenant_id', $1, true)", [tenantB]);
      assert.equal((await db.query(apply, [nic])).rows.length, 0);
      await db.query("SELECT set_config('app.tenant_id', $1, true)", [tenantA]);
      assert.deepEqual((await db.query(apply, [nic])).rows, [{ min_kbps: 0, max_kbps: 10000, desired_version: 2 }]);
    });
    await assert.rejects(asTenant(tenantA, () => db.exec('UPDATE kvmcloud_core.bandwidth_policies SET observed_version=1')),
      error => error.code === '42501');
  });
  await check('only one unresolved mutation per VM', async () => {
    await db.exec(`INSERT INTO kvmcloud_core.tasks(id,tenant_id,vm_id,node_id,kind,state)
      VALUES (gen_random_uuid(),'${tenantA}','${vmA}','${node}','vm.create','unknown')`);
    await reject(`INSERT INTO kvmcloud_core.tasks(id,tenant_id,vm_id,node_id,kind)
      VALUES (gen_random_uuid(),'${tenantA}','${vmA}','${node}','vm.resize')`, '23505');
  });
  await check('purge releases the IP without deleting forwarding and lease history', async () => {
    const nic = '10000000-0000-4000-8000-000000000001';
    const policy = '10000000-0000-4000-8000-000000000002';
    const pool = '10000000-0000-4000-8000-000000000003';
    const publicIP = '10000000-0000-4000-8000-000000000004';
    const address = '192.168.122.10';
    await db.exec('BEGIN');
    try {
      await db.query(`INSERT INTO kvmcloud_core.vm_nics (id,tenant_id,vm_id,network_id,mac,private_ipv4)
        VALUES ($1,$2,$3,$4,'52:54:00:00:00:01',$5)`, [nic, tenantA, vmA, networkA, address]);
      await db.query(`INSERT INTO kvmcloud_core.shared_bandwidth_pools (id,tenant_id,cluster_id,name,capacity_kbps)
        VALUES ($1,$2,$3,'test',10000)`, [pool, tenantA, cluster]);
      await db.query(`INSERT INTO kvmcloud_core.bandwidth_policies (id,tenant_id,nic_id,min_kbps,max_kbps,shared_pool_id)
        VALUES ($1,$2,$3,1000,5000,$4)`, [policy, tenantA, nic, pool]);
      await db.query(`INSERT INTO kvmcloud_core.bandwidth_leases
        (id,tenant_id,policy_id,pool_id,node_id,borrowed_kbps,generation,expires_at,state)
        VALUES (gen_random_uuid(),$1,$2,$3,$4,250,1,now(),'expired')`, [tenantA, policy, pool, node]);
      await db.query(`INSERT INTO kvmcloud_core.public_ips (id,tenant_id,gateway_node_id,address)
        VALUES ($1,$2,$3,'192.0.2.1')`, [publicIP, tenantA, node]);
      await db.query(`INSERT INTO kvmcloud_core.port_forwardings
        (id,tenant_id,public_ip_id,nic_id,protocol,external_port,internal_port,state)
        VALUES (gen_random_uuid(),$1,$2,$3,'tcp',8080,80,'deleting')`, [tenantA, publicIP, nic]);
      await db.exec('SET LOCAL ROLE kvmcloud_core_command_worker');
      await db.query("SELECT set_config('app.node_id', $1, true), set_config('app.tenant_id', $2, true)", [node, tenantA]);
      const assigned = await db.query('SELECT host(private_ipv4) AS ip FROM kvmcloud_core.vm_nics WHERE id=$1', [nic]);
      assert.equal(assigned.rows[0].ip, address);
      const deleted = await db.query(`UPDATE kvmcloud_core.port_forwardings SET state=$1
        WHERE state=$2 AND public_ip_id IN (SELECT id FROM kvmcloud_core.public_ips WHERE gateway_node_id=$3)
        RETURNING nic_id`, ['deleted', 'deleting', node]);
      assert.deepEqual(deleted.rows, [{ nic_id: nic }]);
      await db.query(`UPDATE kvmcloud_core.vm_nics SET private_ipv4=NULL,private_ipv6=NULL
        WHERE vm_id=$1 AND tenant_id=$2`, [vmA, tenantA]);
      const history = await db.query(`SELECT l.state FROM kvmcloud_core.bandwidth_leases l
        JOIN kvmcloud_core.bandwidth_policies b ON b.id=l.policy_id
        JOIN kvmcloud_core.vm_nics n ON n.id=b.nic_id WHERE n.id=$1 AND n.private_ipv4 IS NULL`, [nic]);
      assert.deepEqual(history.rows, [{ state: 'expired' }]);
      await db.exec('SET LOCAL ROLE kvmcloud_core_api');
      await db.query(`INSERT INTO kvmcloud_core.vm_nics
        (id,tenant_id,vm_id,network_id,mac,private_ipv4,primary_nic)
        VALUES (gen_random_uuid(),$1,$2,$3,'52:54:00:00:00:02',$4,false)`, [tenantA, vmA, networkA, address]);
    } finally {
      await db.exec('ROLLBACK');
    }
  });
  await check('snapshot creation and worker acknowledgement are scoped to the volume node', async () => {
    const volume = '452c258f-55f5-44dd-a83d-238015aa1a19';
    const snapshot = '1d88f518-bd08-427f-95ae-16ba358f6deb';
    await db.query(`INSERT INTO kvmcloud_core.volumes
      (id,tenant_id,node_id,name,backend,backend_ref,size_gib,state)
      VALUES ($1,$2,$3,'data','qcow2','data.qcow2',10,'available')`, [volume, tenantA, node]);
    await asTenant(tenantA, async () => {
      const locked = await db.query('SELECT id FROM kvmcloud_core.volumes WHERE id=$1 FOR UPDATE', [volume]);
      assert.equal(locked.rows.length, 1);
      await db.query(`INSERT INTO kvmcloud_core.volume_snapshots
        (id,tenant_id,volume_id,name,consistency,state)
        VALUES ($1,$2,$3,'before','crash','creating')`, [snapshot, tenantA, volume]);
      await db.exec('SET LOCAL ROLE kvmcloud_core_command_worker');
      const update = `UPDATE kvmcloud_core.volume_snapshots SET state='available'
        WHERE id=$1 AND volume_id=$2 AND tenant_id=$3 AND state='creating' RETURNING id`;
      const args = [snapshot, volume, tenantA];
      await db.query("SELECT set_config('app.node_id', $1, true)", ['00000000-0000-4000-8000-000000000099']);
      assert.equal((await db.query(update, args)).rows.length, 0);
      await db.query("SELECT set_config('app.node_id', $1, true)", [node]);
      assert.deepEqual((await db.query(update, args)).rows, [{ id: snapshot }]);
      assert.equal((await db.query(update, args)).rows.length, 0);
    });
  });
  await check('managed snapshots exclude power tasks and only root snapshots retire on purge', async () => {
    const root = '452c258f-55f5-44dd-a83d-238015aa1a21';
    const data = '452c258f-55f5-44dd-a83d-238015aa1a22';
    await asTenant(tenantB, async () => {
      await db.query("UPDATE kvmcloud_core.vms SET state='stopped' WHERE id=$1", [vmB]);
      for (const [id, role] of [[root, 'root'], [data, 'data']]) {
        await db.query(`INSERT INTO kvmcloud_core.volumes
          (id,tenant_id,node_id,vm_id,name,backend,backend_ref,role,size_gib,state)
          VALUES ($1,$2,$3,$4,$5::text,'qcow2',$6,$5::text,10,$7)`,
          [id, tenantB, node, vmB, role, id, role === 'data' ? 'attached' : 'available']);
        await db.query(`INSERT INTO kvmcloud_core.volume_snapshots
          (id,tenant_id,volume_id,name,consistency,state)
          VALUES (gen_random_uuid(),$1,$2,'before','crash','available')`, [tenantB, id]);
      }
      const quotaLock = await db.query('SELECT id FROM kvmcloud_core.tenants WHERE id=$1 FOR NO KEY UPDATE', [tenantB]);
      assert.deepEqual(quotaLock.rows, [{ id: tenantB }]);
      const lockVM = `SELECT m.id, m.node_id FROM kvmcloud_core.vms m
        JOIN kvmcloud_core.volumes d ON d.vm_id=m.id AND d.tenant_id=m.tenant_id AND d.node_id=m.node_id
        WHERE d.id=$1 AND d.tenant_id=$2 AND m.state='stopped'
          AND d.role='root' AND d.backend='qcow2' AND d.backend_ref=d.id::text FOR UPDATE OF m`;
      assert.deepEqual((await db.query(lockVM, [root, tenantB])).rows, [{ id: vmB, node_id: node }]);
      assert.deepEqual((await db.query(lockVM, [data, tenantB])).rows, []);
      const locked = await db.query(`SELECT CASE WHEN role='root' AND backend='qcow2'
        AND backend_ref=id::text THEN vm_id::text END AS root_vm
        FROM kvmcloud_core.volumes WHERE id=$1 FOR UPDATE`, [root]);
      assert.deepEqual(locked.rows, [{ root_vm: vmB }]);
      await db.query(`INSERT INTO kvmcloud_core.tasks(id,tenant_id,vm_id,volume_id,node_id,kind)
        VALUES (gen_random_uuid(),$1,$2,$3,$4,'volume.snapshot')`, [tenantB, vmB, root, node]);
      await db.exec('SAVEPOINT before_power');
      await reject(`INSERT INTO kvmcloud_core.tasks(id,tenant_id,vm_id,node_id,kind)
        VALUES (gen_random_uuid(),'${tenantB}','${vmB}','${node}','vm.power')`, '23505');
      await db.exec('ROLLBACK TO SAVEPOINT before_power');
      await db.exec('SET LOCAL ROLE kvmcloud_core_command_worker');
      await db.query("SELECT set_config('app.node_id', $1, true)", [node]);
      await db.query("UPDATE kvmcloud_core.tasks SET state='succeeded' WHERE volume_id=$1", [root]);
      const detach = `UPDATE kvmcloud_core.volumes SET vm_id=NULL,
        state=CASE WHEN state='attached' THEN 'available' ELSE state END
        WHERE vm_id=$1 AND tenant_id=$2 AND node_id=$3 AND role='data' AND state<>'deleted'
        RETURNING id, vm_id, state`;
      const args = [vmB, tenantB, node];
      assert.deepEqual((await db.query(detach, args)).rows, []);
      await db.query("UPDATE kvmcloud_core.vms SET state='purging' WHERE id=$1", [vmB]);
      await db.query("SELECT set_config('app.node_id', $1, true)", ['00000000-0000-4000-8000-000000000099']);
      assert.deepEqual((await db.query(detach, args)).rows, []);
      const retireRoots = `UPDATE kvmcloud_core.volumes SET state='deleted'
        WHERE vm_id=$1 AND tenant_id=$2 AND node_id=$3 AND role='root'
          AND backend='qcow2' AND backend_ref=id::text AND state<>'deleted' RETURNING id`;
      assert.deepEqual((await db.query(retireRoots, args)).rows, []);
      await db.query("SELECT set_config('app.node_id', $1, true)", [node]);
      assert.deepEqual((await db.query(detach, args)).rows, [{ id: data, vm_id: null, state: 'available' }]);
      assert.deepEqual((await db.query('UPDATE kvmcloud_core.volumes SET vm_id=$1 WHERE id=$2 RETURNING id', [vmB, data])).rows, []);
      assert.deepEqual((await db.query(retireRoots, args)).rows, [{ id: root }]);
      const retired = await db.query(`UPDATE kvmcloud_core.volume_snapshots SET state='deleted'
        WHERE tenant_id=$1 AND state<>'deleted' AND volume_id IN (
          SELECT id FROM kvmcloud_core.volumes WHERE tenant_id=$1 AND vm_id=$2 AND node_id=$3
            AND role='root' AND backend='qcow2' AND backend_ref=id::text
        ) RETURNING volume_id`, [tenantB, vmB, node]);
      assert.deepEqual(retired.rows, [{ volume_id: root }]);
      const remaining = await db.query("SELECT volume_id FROM kvmcloud_core.volume_snapshots WHERE state<>'deleted'");
      assert.deepEqual(remaining.rows, [{ volume_id: data }]);
    });
  });
  await check('audit rows cannot be rewritten or truncated', async () => {
    await asTenant(tenantA, async () => {
      await db.query(`INSERT INTO kvmcloud_core.audit_logs
        (id,tenant_id,actor_id,request_id,action,resource_type,resource_id,outcome)
        VALUES (gen_random_uuid(),$1,$2,gen_random_uuid(),'test','vm',$3,'accepted')`, [tenantA, actor, vmA]);
      assert.equal((await db.query('SELECT id FROM kvmcloud_core.audit_logs')).rows.length, 1);
    });
    await reject('UPDATE kvmcloud_core.audit_logs SET action=action', '42501');
    await reject('TRUNCATE kvmcloud_core.audit_logs', '42501');
  });
  await check('HTTP role cannot alter node state or schema', async () => {
    await assert.rejects(asTenant(tenantA, () => db.exec(`UPDATE kvmcloud_core.nodes SET state='online'`)),
      error => error.code === '42501');
    await assert.rejects(asTenant(tenantA, () => db.exec('ALTER TABLE kvmcloud_core.audit_logs DISABLE TRIGGER ALL')),
      error => error.code === '42501');
  });
  await check('enrollment role can append only platform enrollment audit', async () => {
    await db.exec('BEGIN; SET LOCAL ROLE kvmcloud_core_enrollment;');
    try {
      await db.query(`INSERT INTO kvmcloud_core.audit_logs
        (id,actor_id,request_id,action,resource_type,resource_id,outcome)
        VALUES (gen_random_uuid(),$1,gen_random_uuid(),'nodes.install-token','node',$2,'accepted')`, [actor, node]);
    } finally {
      await db.exec('ROLLBACK;');
    }
  });
  // --- 镜像模块（003_images.sql）---
  const platformSource = '66666666-6666-4666-8666-666666666666';
  const remoteA = '77777777-7777-4777-8777-777777777777';
  const localA = '88888888-8888-4888-8888-888888888888';
  await check('cloud presets are seeded once without re-enabling or restoring removed sources', async () => {
    const migration = readFileSync(new URL('023_image_sources.sql', migrationDir), 'utf8');
    const platform = 'FROM kvmcloud_core.image_sources WHERE tenant_id IS NULL';
    const rows = (await db.query(`SELECT name, base_url, domain_allowlist ${platform} ORDER BY priority`)).rows;
    assert.equal(rows.length, 10);
    assert.deepEqual(rows.slice(0, 2).map(r => r.name), ['ubuntu-cloud-24.04', 'rocky-cloud-9']);
    for (const r of rows) assert.ok(r.domain_allowlist.includes(new URL(r.base_url).hostname));
    await db.exec(`UPDATE kvmcloud_core.image_sources SET state='disabled' WHERE name='rocky-cloud-9';
      DELETE FROM kvmcloud_core.image_sources WHERE name='ubuntu-cloud-24.04';`);
    await db.exec(migration);
    assert.equal((await db.query(`SELECT name ${platform}`)).rows.length, 9);
    assert.equal((await db.query(`SELECT state ${platform} AND name='rocky-cloud-9'`)).rows[0].state, 'disabled');
    assert.ok((await db.query(`SELECT relforcerowsecurity FROM pg_class WHERE oid='kvmcloud_core.image_sources'::regclass`)).rows[0].relforcerowsecurity);
  });
  await check('source settings are tenant-only; versioned paths and scoped sync history work', async () => {
    const src = '00000000-0000-0000-0002-000000000010';
    await db.exec(`INSERT INTO kvmcloud_core.image_sources(tenant_id, name, kind, base_url, domain_allowlist, egress_bytes_limit)
      VALUES ('${tenantA}', 'user-cloud', 'custom', 'https://mirror.example/24.04/', ARRAY['mirror.example'], 2048);
      INSERT INTO kvmcloud_core.tasks (id,tenant_id,node_id,kind,state,safe_result)
      VALUES (gen_random_uuid(),'${tenantA}','${node}','image.source.sync','failed','{"image_source_id":"${src}"}'),
             (gen_random_uuid(),'${tenantB}','${node}','image.source.sync','succeeded','{"image_source_id":"${src}"}')`);
    await reject(`UPDATE kvmcloud_core.image_sources SET base_url='https://mirror.example/a/../b/' WHERE name='user-cloud'`, '23514');
    for (const tenant of [tenantA, tenantB]) {
      await asTenant(tenant, async () => {
        const edits = await db.query(`UPDATE kvmcloud_core.image_sources SET priority=0, description='updated',
          egress_bytes_limit=1024, domain_allowlist=ARRAY['mirror.example'] WHERE name IN ('user-cloud','rocky-cloud-9') RETURNING name`);
        assert.deepEqual(edits.rows, tenant === tenantA ? [{ name: 'user-cloud' }] : []);
        await db.query(`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ['image.source.sync:' + tenant + ':' + src]);
        const tasks = await db.query(`SELECT state FROM kvmcloud_core.tasks WHERE kind='image.source.sync'
          AND safe_result->>'image_source_id'=$1`, [src]);
        assert.deepEqual(tasks.rows, [{ state: tenant === tenantA ? 'failed' : 'succeeded' }]);
        await reject(`UPDATE kvmcloud_core.image_sources SET base_url='https://other.example/'`, '42501');
      });
    }
  });
  await check('image module tables apply with allowlist + version constraints', async () => {
    await db.exec(`INSERT INTO kvmcloud_core.image_sources(id,name,kind,base_url,domain_allowlist,egress_bytes_limit)
      VALUES ('${platformSource}','mirrors','domestic','https://mirrors.example.com/',
      ARRAY['mirrors.example.com'],68719476736)`);
    await reject(`INSERT INTO kvmcloud_core.image_sources(id,tenant_id,name,kind,base_url,domain_allowlist,egress_bytes_limit)
      VALUES (gen_random_uuid(),'${tenantA}','bad','custom','https://c.example.com/','{}',68719476736)`,
      '23514');
    await db.exec(`INSERT INTO kvmcloud_core.remote_images(id,source_id,name,version,arch,format,download_url)
      VALUES ('${remoteA}','${platformSource}','ubuntu-24.04-lts','v1','x86_64','qcow2',
      'https://mirrors.example.com/ubuntu.qcow2')`);
  });
  await check('tenant sees platform source but cannot modify it', async () => {
    await asTenant(tenantA, async () => {
      assert.equal((await db.query('SELECT id FROM kvmcloud_core.image_sources WHERE id=$1', [platformSource])).rows.length, 1);
      // RLS 对 UPDATE 静默过滤：平台级行对本租户 manage policy 不可见 → 0 行受影响（API 层呈现为 404）。
      const r = await db.query(`UPDATE kvmcloud_core.image_sources SET priority=1 WHERE id='${platformSource}'`);
      assert.equal(r.rowCount ?? r.affectedRows, 0);
    });
  });
  await check('local image RLS and HTTP role column grants', async () => {
    await asTenant(tenantA, async () => {
      await db.query(`INSERT INTO kvmcloud_core.local_images(id,tenant_id,source_id,remote_image_id,name,os_type)
        VALUES ('${localA}','${tenantA}','${platformSource}','${remoteA}','ubuntu-24.04-lts','linux')`);
      await db.query(`UPDATE kvmcloud_core.local_images SET pull_state='downloading' WHERE id='${localA}'`);
    });
    await asTenant(tenantB, async () => {
      assert.equal((await db.query('SELECT id FROM kvmcloud_core.local_images')).rows.length, 0);
    });
    // 被拒语句会中止事务，放到独立事务里验证（42501：HTTP 角色缺 storage_ref 列授权）。
    await asTenant(tenantA, async () => {
      await assert.rejects(() => db.query(
        `UPDATE kvmcloud_core.local_images SET storage_ref='images/x.qcow2' WHERE id='${localA}'`),
        error => error.code === '42501');
    });
  });
  await check('image pulls and retries are node-local and do not grant artifact or node writes', async () => {
    await db.exec(readFileSync(new URL('022_image_market.sql', migrationDir), 'utf8'));
    const other = 'dddddddd-eeee-4eee-8eee-eeeeeeeeeeee';
    await db.exec(`INSERT INTO kvmcloud_core.nodes(id,cluster_id,hostname,agent_spki_sha256,state,schedulable,
      physical_vcpus,physical_memory_mib,physical_disk_gib,physical_nic_kbps)
      VALUES ('${other}','${cluster}','mirror-node',decode(repeat('02',32),'hex'),'online',true,8,16384,500,1000000)`);
    const insert = `INSERT INTO kvmcloud_core.local_images(tenant_id,source_id,remote_image_id,name,os_type,node_id,pull_state)
      VALUES ($1,$2,$3,'ubuntu-24.04-lts','linux',$4,$5)`;
    await asTenant(tenantA, async () => {
      await db.query(insert, [tenantA, platformSource, remoteA, node, 'failed']);
      await db.query(insert, [tenantA, platformSource, remoteA, other, 'available']);
      const retry = await db.query(`UPDATE kvmcloud_core.local_images SET pull_state='pending',error_code=NULL,
        os_type='linux',updated_at=now() WHERE remote_image_id=$1 AND node_id=$2 AND pull_state='failed'
        RETURNING node_id`, [remoteA, node]);
      assert.deepEqual(retry.rows, [{ node_id: node }]);
      assert.equal((await db.query('SELECT pull_state FROM kvmcloud_core.local_images WHERE node_id=$1', [other])).rows[0].pull_state, 'available');
      await assert.rejects(db.query(insert, [tenantA, platformSource, remoteA, node, 'pending']), e => e.code === '23505');
    });
    await asTenant(tenantA, async () => {
      await assert.rejects(db.query('UPDATE kvmcloud_core.local_images SET node_id=$1', [node]), e => e.code === '42501');
    });
  });
  await check('only the VM node can acknowledge the installed image; local UUIDs stay out of the catalog FK', async () => {
    await assert.rejects(asTenant(tenantA, () => db.query(
      'UPDATE kvmcloud_core.vms SET image_id=NULL WHERE id=$1', [vmA])), error => error.code === '42501');
    await asTenant(tenantA, async () => {
      await db.query("UPDATE kvmcloud_core.vms SET state='stopped', desired_version=desired_version+1 WHERE id=$1", [vmA]);
      await db.exec('SET LOCAL ROLE kvmcloud_core_command_worker');
      const record = `UPDATE kvmcloud_core.vms SET image_id=$1, image_source_name=$2,
        observed_version=desired_version, updated_at=now()
        WHERE id=$3 AND node_id=$4 AND tenant_id=$5 AND state='stopped'
        RETURNING image_id, image_source_name, observed_version=desired_version AS synced`;
      const args = [null, 'ubuntu-24.04-lts', vmA, node, tenantA];
      await db.query("SELECT set_config('app.node_id', $1, true)", ['00000000-0000-4000-8000-000000000099']);
      assert.deepEqual((await db.query(record, args)).rows, []);
      await db.query("SELECT set_config('app.node_id', $1, true)", [node]);
      const catalog = await db.query(`SELECT storage_ref, encode(artifact_sha256,'hex') AS digest
        FROM kvmcloud_core.images WHERE id=$1 AND state='ready' AND (tenant_id IS NULL OR tenant_id=$2)`, [image, tenantA]);
      assert.deepEqual(catalog.rows, [{ storage_ref: 'image:test', digest: '00'.repeat(32) }]);
      await db.exec('SAVEPOINT before_local_fk');
      await reject(`UPDATE kvmcloud_core.vms SET image_id='${localA}' WHERE id='${vmA}'`, '23503');
      await db.exec('ROLLBACK TO SAVEPOINT before_local_fk');
      assert.deepEqual((await db.query(record, args)).rows, [
        { image_id: null, image_source_name: 'ubuntu-24.04-lts', synced: true },
      ]);
      assert.deepEqual((await db.query(record, [image, null, vmA, node, tenantA])).rows, [
        { image_id: image, image_source_name: null, synced: true },
      ]);
    });
  });
  await check('vms.image_source_name and extended task kinds accept image pipeline', async () => {
    await asTenant(tenantA, async () => {
      await db.query(`INSERT INTO kvmcloud_core.tasks(id,tenant_id,node_id,kind)
        VALUES (gen_random_uuid(),'${tenantA}','${node}','image.pull')`);
      // HTTP 角色走 INSERT 建 VM（含镜像源规范名）；校验替代路径：整行插入后按 RLS 读回。
      await db.query(`INSERT INTO kvmcloud_core.vms(id,tenant_id,node_id,image_id,image_source_name,
        domain_uuid,network_id,name,vcpus,memory_mib,root_disk_gib,state)
        VALUES (gen_random_uuid(),'${tenantA}','${node}','${image}','ubuntu-24.04-lts',
        gen_random_uuid(),'${networkA}','img-src-vm',1,512,10,'creating')`);
      const v = await db.query(`SELECT image_source_name FROM kvmcloud_core.vms WHERE name='img-src-vm'`);
      assert.equal(v.rows[0].image_source_name, 'ubuntu-24.04-lts');
    });
    await reject(`INSERT INTO kvmcloud_core.tasks(id,tenant_id,node_id,kind)
      VALUES (gen_random_uuid(),'${tenantA}','${node}','image.totally-fake')`, '23514');
  });
  console.log(`${passed} PostgreSQL schema checks passed (PGlite; not multi-connection concurrency tests).`);
} finally {
  await db.close();
}
