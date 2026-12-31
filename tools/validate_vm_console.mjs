// Usage: node tools/validate_vm_console.mjs <playwright-core/index.mjs> <web-dist> [screenshot-dir]
import assert from 'node:assert/strict'
import { resolve } from 'node:path'
import { pathToFileURL } from 'node:url'

const [modulePath, dist, screenshots] = process.argv.slice(2)
if (!modulePath || !dist) throw new Error('Pass the Playwright entry point and built console directory')
const { chromium } = await import(pathToFileURL(resolve(modulePath)).href)
const browser = await chromium.launch({ channel: 'chrome', headless: true })
const origin = 'http://127.0.0.1:5173'
const date = offset => new Date(Date.now() + offset).toISOString()
const base = {
  vcpus: 2, memory_mib: 2048, root_disk_gib: 40, node_id: 'node-001',
  image_source_name: 'debian-12', created_at: date(-864000000), private_ipv4: '192.168.122.10',
}
const active = {
  ...base, id: 'active', name: 'web-01', state: 'running',
  capabilities: { power: true, reset_password: true, delete: true, bandwidth: true, resize: true, migrate: true },
}
const stopped = {
  ...base, id: 'stopped', name: 'offline-01', state: 'stopped', capabilities: { reinstall: true },
}
const images = [
  { id: '11111111-1111-4111-8111-111111111111', node_id: base.node_id },
  { id: '22222222-2222-4222-8222-222222222222', node_id: 'another-node' },
  { id: '33333333-3333-4333-8333-333333333333', node_id: base.node_id },
].map(i => ({ ...i, name: 'debian-12', pull_state: 'available', size_bytes: 104857600 }))
const deleted = ['retained', 'expired', 'missing'].map((id, i) => ({
  ...base, id, name: `archive-0${i + 1}`, state: 'deleted', deleted_at: date(-432000000),
  purge_after: [date(129600000), date(-60000), null][i], restore_target: 'stopped',
  capabilities: { restore: i === 0 },
}))
const policy = { min_kbps: 500, max_kbps: 2000, priority: 20, shared_pool_id: 'pool-01' }
const volumes = ['a', 'b'].map(id => ({
  id, name: `disk-${id}`, role: 'root', node_id: base.node_id, state: 'available', backend: 'qcow2', size_gib: 40,
}))

try {
  const page = await browser.newPage({ viewport: { width: 1366, height: 860 }, serviceWorkers: 'block' })
  page.setDefaultTimeout(5000)
  const errors = []
  page.on('pageerror', e => errors.push(e.message))
  let releaseList, releasePolicy, policyRead = 0, savedPolicy, restores = 0, polls = 0
  const reinstalls = []
  const creates = []
  let deletes = 0, releaseSnapshots
  const snapshotsGate = new Promise(resolve => { releaseSnapshots = resolve })
  const listGate = new Promise(resolve => { releaseList = resolve })
  const policyGate = new Promise(resolve => { releasePolicy = resolve })
  let delayList = false
  await page.route('**/*', async route => {
    const req = route.request(), url = new URL(req.url()), path = url.pathname
    const send = (json, status = 200) => route.fulfill({ status, json })
    if (url.origin !== origin) return route.abort()
    if (path === '/vms' || path === '/volumes') return route.fulfill({ path: resolve(dist, 'index.html') })
    if (/^\/assets\/[\w.-]+$/.test(path)) return route.fulfill({ path: resolve(dist, path.slice(1)) })
    if (path === '/api/v1/auth/me') return send({ username: 'test' })
    if (path === '/api/v1/volumes') return send({ items: volumes })
    if (path.endsWith('/snapshots') && req.method() === 'GET') {
      const old = path.includes('/a/')
      if (old) await snapshotsGate
      const id = old ? 'old' : 'current'
      return send({ items: [{ id, name: `${id}-snapshot`, state: 'available', created_at: date(-60000) }] })
    }
    if (path === '/api/v1/volumes/b/snapshots' && req.method() === 'POST') {
      creates.push(req.postDataJSON())
      return send({ snapshot_id: 'new', task_id: 'create-snapshot' }, 202)
    }
    if (path === '/api/v1/snapshots/current' && req.method() === 'DELETE') {
      deletes++
      return send({ task_id: 'delete-snapshot' }, 202)
    }
    if (path === '/api/v1/tasks/create-snapshot') return send({ state: 'failed', error_code: 'vm_not_stopped' })
    if (path === '/api/v1/tasks/delete-snapshot') return send({ state: deletes === 1 ? 'cancelled' : 'unknown' })
    if (path === '/api/v1/local-images') return send({ items: images })
    if (path === '/api/v1/remote-images' || path === '/api/v1/legacy/vms') {
      return send({ items: [] })
    }
    if (path === '/api/v1/vms') {
      if (url.searchParams.get('state') === 'deleted') return send({ items: deleted })
      if (delayList) await listGate
      return send({ items: [active, stopped] })
    }
    if (path === '/api/v1/vms/stopped/reinstall' && req.method() === 'POST') {
      reinstalls.push(req.postDataJSON())
      return send({ error: { code: 'root_snapshots_exist' } }, 409)
    }
    if (path.endsWith('/addresses')) return send({ private: [{ private_ipv4: base.private_ipv4 }], public: [] })
    if (path.endsWith('/bandwidth')) {
      if (req.method() === 'PUT') {
        savedPolicy = req.postDataJSON()
        return send({ task_id: 'bw' }, 202)
      }
      if (path.includes('/active/')) {
        policyRead++
        if (policyRead === 1) await policyGate
        if (policyRead === 2) return send({ error: { code: 'unavailable' } }, 503)
      }
      return send({ desired: policy })
    }
    if (path === '/api/v1/vms/retained/restore' && req.method() === 'POST') {
      restores++
      return send({ task_id: 'restore' }, 202)
    }
    if (path === '/api/v1/tasks/restore') {
      polls++
      return send({ state: ['failed', 'cancelled', 'unknown', 'succeeded'][polls - 1], error_code: 'vm_state_conflict' })
    }
    if (path === '/api/v1/tasks/bw') return send({ state: 'succeeded' })
    const vm = [active, ...deleted].find(x => path === `/api/v1/vms/${x.id}`)
    if (vm) return send(vm)
    return route.abort()
  })
  await page.addInitScript(() => localStorage.setItem('kc_console_token', 'synthetic-ui-fixture'))
  await page.goto(origin + '/vms')
  const button = (name, parent = page) => parent.getByRole('button', { name, exact: true })
  const filter = page.getByLabel('实例状态')
  const drawer = page.locator('.vm-drawer')
  const row = page.locator('.vm-row')
  await button('web-01').waitFor()
  delayList = true
  const delayed = page.waitForRequest(origin + '/api/v1/vms')
  await button('刷新').click()
  await delayed
  await filter.selectOption('__recycled')
  await button('archive-01').waitFor()
  const stale = page.waitForResponse(origin + '/api/v1/vms')
  releaseList()
  delayList = false
  await stale
  await page.waitForLoadState('networkidle')
  assert.equal(await row.count(), 3)
  assert.match(await row.nth(0).innerText(), /剩余 2 天/)
  assert.match(await row.nth(1).innerText(), /已到期/)
  assert.match(await row.nth(2).innerText(), /期限未知/)
  assert.equal(await button('恢复', row.nth(0)).isEnabled(), true)
  assert.equal(await button('恢复', row.nth(1)).isDisabled(), true)
  assert.equal(await button('恢复', row.nth(2)).isDisabled(), true)
  for (const width of [1366, 1024, 390, 320]) {
    await page.setViewportSize({ width, height: 860 })
    assert.equal(await page.evaluate(() => document.body.scrollWidth <= innerWidth), true, `overflow at ${width}`)
    if (screenshots) await page.screenshot({ path: resolve(screenshots, `vms-${width}.png`), fullPage: true })
  }
  await button('archive-01').click()
  await button('恢复', drawer).waitFor()
  assert.equal(await drawer.locator('.vd-actions button').count(), 1)
  assert.match(await drawer.innerText(), /已停止/)
  await button('关闭', drawer).click()
  await page.setViewportSize({ width: 1366, height: 860 })
  for (const state of ['失败', '已取消', '结果未知', '完成']) {
    await button('恢复', row.first()).click()
    assert.equal(await drawer.count(), 0)
    await button('恢复', page.locator('.modal')).click()
    await page.locator(state === '完成' ? '.toast.ok' : '.toast.err').filter({ hasText: `恢复${state}` }).waitFor()
    if (state !== '完成') assert.equal(await page.locator('.toast.ok').count(), 0)
  }
  assert.equal(restores, 4)
  await filter.selectOption('')
  await button('带宽').click()
  await page.getByText('正在读取带宽策略…').waitFor()
  assert.equal(await button('提交').isDisabled(), true)
  await button('变配').click()
  releasePolicy()
  await page.waitForLoadState('networkidle')
  await page.getByText('在线变配 · web-01').waitFor()
  assert.equal(await page.getByPlaceholder('vCPU 核数').inputValue(), '2')
  await button('带宽').click()
  await button('重试').click()
  const max = page.getByPlaceholder('上限 Kbps')
  await max.fill('3000')
  await button('提交').click()
  await page.locator('.toast.ok').filter({ hasText: '端口带宽调整完成' }).waitFor()
  assert.deepEqual(savedPolicy, { ...policy, max_kbps: 3000 })
  await button('重装').click()
  const image = page.getByLabel('重装镜像')
  assert.equal(await button('提交').isDisabled(), true)
  assert.deepEqual(await image.locator('option').evaluateAll(options => options.map(o => o.value)),
    ['', images[0].id, images[2].id])
  await image.selectOption(images[2].id)
  await button('提交').click()
  const modal = page.locator('.modal')
  await modal.waitFor()
  assert.match(await modal.innerText(), /debian-12.*33333333/)
  await button('我知道风险，重装', modal).click()
  await page.locator('p.err').filter({ hasText: '系统盘仍有快照' }).waitFor()
  assert.deepEqual(reinstalls, [{ image_id: images[2].id }])
  assert.deepEqual(errors, [])
  console.log('PASS VM filters, stale responses, retention, drawer, task outcomes, bandwidth, reinstall and responsive layout')

  await page.goto(origin + '/volumes')
  const select = button('快照')
  await select.first().click()
  await page.getByText('加载中…', { exact: true }).waitFor()
  await select.nth(1).click()
  await page.getByText('current-snapshot').waitFor()
  const delayedSnapshots = page.waitForResponse(origin + '/api/v1/volumes/a/snapshots')
  releaseSnapshots()
  await delayedSnapshots
  await page.waitForLoadState('networkidle')
  assert.equal(await page.getByText('old-snapshot').count(), 0)
  await page.getByText('current-snapshot').waitFor()
  const input = page.getByLabel('快照名称')
  await input.fill('   ')
  await input.press('Enter')
  assert.equal(await button('创建快照').isDisabled(), true)
  await input.fill('  before  ')
  await input.evaluate(el => {
    for (let i = 0; i < 2; i++) el.dispatchEvent(new KeyboardEvent('keyup', { key: 'Enter', bubbles: true }))
  })
  await page.locator('p.err').filter({ hasText: '尚未关机' }).waitFor()
  assert.deepEqual(creates, [{ name: 'before' }])
  for (const state of ['已取消', '结果未知']) {
    await button('删除').click()
    await button('删除快照', modal).click()
    await page.locator('p.err').filter({ hasText: state }).waitFor()
    assert.equal(await page.locator('.toast.ok').count(), 0)
  }
  assert.equal(deletes, 2)
  for (const width of [1366, 390, 320]) {
    await page.setViewportSize({ width, height: 844 })
    assert.equal(await page.evaluate(() => document.body.scrollWidth <= innerWidth), true, `volume overflow at ${width}`)
    if (screenshots) await page.screenshot({ path: resolve(screenshots, `volumes-${width}.png`), fullPage: true })
  }
  assert.deepEqual(errors, [])
  console.log('PASS volume switching, stale snapshots, empty names, duplicate submissions, task outcomes and responsive layout')
} finally {
  await browser.close()
}
