// Usage: node tools/validate_image_market.mjs <playwright-core/index.mjs> <web-dist> [screenshot-dir]
import assert from 'node:assert/strict'
import { resolve } from 'node:path'
import { pathToFileURL } from 'node:url'

const [modulePath, dist, screenshots] = process.argv.slice(2)
if (!modulePath || !dist) throw new Error('Pass the Playwright entry point and built console directory')
const { chromium } = await import(pathToFileURL(resolve(modulePath)).href)
const browser = await chromium.launch({ channel: 'chrome', headless: true })
const origin = 'http://127.0.0.1:5173'
const now = new Date().toISOString()
const sources = [
  { id: 's1', name: 'aliyun-ubuntu-releases', platform: true, description: '第三方镜像源', priority: 10, image_count: 7, checksum_count: 7 },
  { id: 's2', name: 'regional-mirror', platform: false, priority: 30, image_count: 6, checksum_count: 5,
    sync_state: 'failed', sync_task_id: 'old-sync', sync_updated_at: now, sync_error_code: 'image_sync_empty' },
  { id: 's3', name: 'ubuntu-cloud-24.04', platform: true, kind: 'overseas', priority: 5, image_count: 2, checksum_count: 2, description: 'Ubuntu 24.04 云镜像' },
  { id: 's4', name: 'rocky-cloud-9', platform: true, kind: 'overseas', priority: 8, image_count: 12, checksum_count: 12, description: 'Rocky Linux 9 官方云镜像' },
  { id: 's5', name: 'custom-' + 'a'.repeat(56), platform: false, kind: 'custom', state: 'disabled', priority: 90 },
].map(s => ({ kind: 'domestic', state: 'active', last_synced_at: now, ...s }))
const config = { base_url: 'https://mirror.example.com/22.04/', domain_allowlist: ['mirror.example.com'], egress_bytes_limit: 2 ** 33 }
const nodes = ['core-sh-01', 'core-hk-02', 'stale-node', 'offline-node'].map((hostname, i) => ({
  hostname, id: 'node-' + i, schedulable: true, stale: i === 2, state: i === 3 ? 'offline' : 'online',
}))
const images = [
  ['ubuntu-24.04.2-live-server-amd64.iso', '24.04.2', 'iso'],
  ['debian-12-genericcloud-amd64.qcow2', '12', 'qcow2'],
  ['windows-server-2022.vhd', '2022', 'vhd'],
  ['rocky-9-generic-cloud.raw', '9.5', 'raw'],
  ['almalinux-9-cloud.qcow2', '9.5', 'qcow2'],
  ['fedora-cloud-41.qcow2', '41', 'qcow2'],
  ['alpine-3.21-server.iso', '3.21', 'iso'],
  ['ubuntu-22.04.5-live-server-arm64.iso', '22.04.5', 'iso'],
  ['centos-stream-9.qcow2', '9', 'qcow2'],
  ['archlinux-latest.qcow2', 'latest', 'qcow2'],
  ['custom-' + 'a'.repeat(111) + '.qcow2', '1.0', 'qcow2'],
  ['opensuse-cloud.qcow2', '15.6', 'qcow2'],
  ['extra-image.iso', '2', 'iso'],
].map(([name, version, format], i) => ({
  id: 'remote-' + i, name, version, format, arch: i === 7 ? 'aarch64' : 'x86_64',
  source_id: sources[i % 2].id, source_name: sources[i % 2].name,
  size_bytes: i === 4 ? undefined : (i + 1) * 345678901, sha256: i === 3 ? undefined : 'a'.repeat(64),
}))
const local = ['available', 'failed', 'verifying'].map((pull_state, i) => ({
  ...images[i + 4], pull_state, id: 'local-' + i, remote_image_id: images[i + 4].id, os_type: 'linux',
  error_code: i === 1 ? 'image_not_available' : undefined, node_id: 'node-1', updated_at: now, size_bytes: 1600000000,
}))
const pulls = [], errors = [], syncCalls = []
let empty = false, remoteError = false, releaseQuery
const gate = new Promise(r => { releaseQuery = r })
try {
  const page = await browser.newPage({ viewport: { width: 1366, height: 860 }, serviceWorkers: 'block' })
  page.setDefaultTimeout(5000)
  page.on('pageerror', e => errors.push(e.message))
  await page.route('**/*', async route => {
    const req = route.request(), url = new URL(req.url()), path = url.pathname
    if (url.origin !== origin) return route.abort()
    if (path === '/images' || path === '/vms') return route.fulfill({ path: resolve(dist, 'index.html') })
    if (/^\/assets\/[\w.-]+$/.test(path)) return route.fulfill({ path: resolve(dist, path.slice(1)) })
    const send = (json, status = 200) => route.fulfill({ status, json })
    if (path === '/api/v1/auth/me') return send({ username: 'demo' })
    if (path === '/api/v1/node-overviews') return send({ items: nodes })
    if (path === '/api/v1/image-sources' && req.method() === 'POST') {
      sources.push({ ...req.postDataJSON(), id: 'new', platform: false, state: 'active' })
      return send({ id: 'new' }, 201)
    }
    if (path === '/api/v1/image-sources') return send({ items: sources })
    if (path === '/api/v1/image-sources/s2' && req.method() === 'GET') return send({ ...sources[1], ...config })
    if (path === '/api/v1/image-sources/s2' && req.method() === 'PUT') {
      Object.assign(sources[1], req.postDataJSON())
      return route.fulfill({ status: 204 })
    }
    if (path.endsWith('/sync')) {
      syncCalls.push(path)
      const src = sources.find(s => s.id === path.split('/').at(-2))
      if (src.id === 's4') return send({ error: { code: 'image_source_not_found' } }, 404)
      const state = ['cancelled', 'unknown', 'succeeded'][syncCalls.length - 1] || 'pending'
      if (state === 'succeeded') empty = false
      Object.assign(src, { sync_task_id: 'sync-' + syncCalls.length, sync_updated_at: now, sync_state: state, sync_error_code: '' })
      return send({ task_id: src.sync_task_id, state: 'pending' }, 202)
    }
    if (path === '/api/v1/remote-images') {
      const q = url.searchParams, text = q.get('q')?.toLowerCase() || ''
      if (text === 'ubuntu') await gate
      if (remoteError) return send({ error: { code: 'internal' } }, 503)
      const start = Number(q.get('offset')), limit = Number(q.get('limit')) || 500
      const rows = empty ? [] : images.filter(r =>
        ['source_id', 'arch', 'format'].every(key => !q.get(key) || r[key] === q.get(key)) &&
        `${r.name} ${r.version} ${r.source_name}`.includes(text))
      return send({ items: rows.slice(start, start + limit), total: rows.length })
    }
    if (path === '/api/v1/local-images') {
      const state = url.searchParams.get('state')
      return send({ items: local.filter(i => !state || i.pull_state === state) })
    }
    if (path === '/api/v1/local-images/pull') {
      const body = req.postDataJSON()
      pulls.push(body)
      if (pulls.length === 2) return send({ error: { code: 'capacity_unavailable' } }, 409)
      return send({ task_id: 'pull-' + pulls.length }, 202)
    }
    if (path === '/api/v1/vms' || path === '/api/v1/legacy/vms') return send({ items: [] })
    errors.push('Unexpected request ' + req.method() + ' ' + path)
    return route.abort()
  })
  await page.addInitScript(() => localStorage.setItem('kc_console_token', 'synthetic-image-market'))
  await page.goto(origin + '/images')
  const button = (name, root = page) => root.getByRole('button', { name, exact: true })
  const tab = name => page.locator('.views button').filter({ hasText: name })
  const row = name => page.locator('tbody tr').filter({ hasText: name })
  const dialog = page.getByRole('dialog')
  const dimensions = async (view, widths) => {
    for (const width of widths) {
      await page.setViewportSize({ width, height: 860 })
      const overflow = await page.evaluate(() => {
        const list = [...document.querySelectorAll('.market button, .market td, .market th, .market dialog, .market nav')]
        return list.filter(el => el.scrollWidth > el.clientWidth + 2).map(el => el.innerText)
      })
      assert.deepEqual(overflow, [], `${view} at ${width}: ${overflow}`)
      assert.ok(await page.evaluate(() => document.body.scrollWidth <= innerWidth), `${view} overflow at ${width}`)
      if (screenshots) await page.screenshot({ path: resolve(screenshots, `market-${view}-${width}.png`), fullPage: true })
    }
  }
  await row('debian').waitFor()
  assert.equal(await page.locator('tbody tr').count(), 12)
  assert.ok(await row('rocky').getByRole('checkbox').isDisabled())
  await dimensions('remote', [1366, 1100, 1024, 900, 768, 390, 320])
  await page.setViewportSize({ width: 1366, height: 860 })
  await button('查看', row('debian')).click()
  assert.equal(await dialog.locator('pre').innerText(), 'a'.repeat(64))
  await page.keyboard.press('Escape')
  await row('almalinux').getByTitle('下载到其他节点').click()
  assert.ok(await button('确认下载 (1)', dialog).isDisabled())
  assert.equal(await dialog.getByLabel('目标节点').locator('option[value="node-1"]').count(), 0)
  await dialog.getByLabel('目标节点').selectOption('node-0')
  assert.ok(await button('确认下载 (1)', dialog).isEnabled())
  await button('取消', dialog).click()
  nodes[0].stale = true
  await button('刷新镜像市场').click()
  await page.waitForLoadState('networkidle')
  await row('almalinux').getByTitle('下载到其他节点').click()
  await dialog.getByText('暂无其他在线且可调度的节点。').waitFor()
  assert.ok(await button('确认下载 (1)', dialog).isDisabled())
  await button('取消', dialog).click()
  nodes[0].stale = false
  await button('刷新镜像市场').click()
  await page.waitForLoadState('networkidle')
  await page.getByLabel('全选本页可下载镜像').check()
  assert.equal(await page.locator('tbody input:checked').count(), 11)
  await button('下一页').click()
  await row('extra-image').waitFor()
  assert.equal(await page.locator('tbody input:checked').count(), 0)
  await button('上一页').click()
  await row('debian').waitFor()
  const search = page.getByLabel('搜索远程镜像')
  const slow = page.waitForRequest(req => req.url().includes('q=ubuntu'))
  await search.fill('ubuntu')
  await slow
  await search.fill('debian')
  await page.locator('table[aria-busy="false"]').waitFor()
  const stale = page.waitForResponse(res => res.url().includes('q=ubuntu'))
  releaseQuery()
  await stale
  await page.waitForLoadState('networkidle')
  assert.equal(await page.locator('tbody tr').count(), 1)
  await row('debian').getByRole('checkbox').check()
  await page.getByLabel('架构', { exact: true }).selectOption('aarch64')
  await page.getByText('没有符合条件的结果').waitFor()
  assert.ok(await button('批量下载').isDisabled())
  await button('清空筛选').click()
  await row('debian').waitFor()
  await page.getByLabel('格式', { exact: true }).selectOption('iso')
  await page.getByLabel('镜像来源').selectOption('s2')
  await page.locator('table[aria-busy="false"]').waitFor()
  assert.equal(await page.locator('tbody tr').count(), 1)
  await row('arm64').waitFor()
  await button('清空筛选').click()
  await row('debian').waitFor()
  for (const name of ['ubuntu-24', 'debian', 'windows']) await row(name).getByRole('checkbox').check()
  await button('批量下载 (3)').click()
  assert.equal(await dialog.getByLabel('目标节点').locator('option').count(), 3)
  await dialog.getByLabel('目标节点').selectOption('node-0')
  await dimensions('download', [1366, 320])
  await button('确认下载 (3)', dialog).click()
  await dialog.getByText(/节点容量不足/).waitFor()
  assert.deepEqual(pulls.map(p => p.os_type), ['linux', 'linux', 'windows'])
  assert.ok(pulls.every(p => p.node_id === 'node-0' && p.platform === false))
  await button('重试失败项', dialog).click()
  await dialog.waitFor({ state: 'hidden' })
  assert.deepEqual(pulls[3], pulls[1])
  await row('fedora').waitFor()
  await dimensions('local', [1366, 1024, 390, 320])
  await button('重试', row('fedora')).click()
  assert.equal(await dialog.getByLabel('目标节点').inputValue(), 'node-1')
  await button('确认下载 (1)', dialog).click()
  await dialog.waitFor({ state: 'hidden' })
  assert.equal(pulls[4].remote_image_id, local[1].remote_image_id)
  await tab('镜像源').click()
  await row('regional').getByText('未找到支持的镜像文件').waitFor()
  await row('regional').getByText('5 / 6').waitFor()
  await dimensions('sources', [1366, 1100, 1024, 900, 768, 390, 320])
  assert.equal(await button('停用', row('aliyun')).count(), 0)
  assert.equal(await button('编辑镜像源', row('aliyun')).count(), 0)
  await page.getByLabel('同步结果').selectOption('failed')
  assert.equal(await page.locator('tbody tr').count(), 1)
  await button('清空筛选').click()
  await button('编辑镜像源', row('regional')).click()
  assert.equal(await dialog.getByLabel('目录地址').inputValue(), config.base_url)
  assert.ok(await dialog.getByLabel('目录地址').getAttribute('readonly') !== null)
  assert.equal(await dialog.getByLabel(/单文件上限/).inputValue(), '8')
  await dialog.getByLabel('允许下载的域名').fill('invalid.example.com')
  await button('保存修改', dialog).click()
  await dialog.getByText(/必须包含 mirror.example.com/).waitFor()
  await dialog.getByLabel('允许下载的域名').fill('mirror.example.com，cdn.example.com')
  await dialog.getByLabel(/优先级/).fill('0')
  await dialog.getByLabel('备注').fill('Updated')
  await dialog.getByLabel(/单文件上限/).fill('4')
  await dimensions('edit', [320, 1366])
  await button('保存修改', dialog).click()
  await dialog.waitFor({ state: 'hidden' })
  assert.equal(sources[1].description, 'Updated')
  assert.equal(sources[1].priority, 0)
  assert.equal(sources[1].egress_bytes_limit, 2 ** 32)
  assert.deepEqual(sources[1].domain_allowlist, ['mirror.example.com', 'cdn.example.com'])
  await button('添加镜像源').click()
  await dialog.getByLabel('源名称').fill('new-mirror')
  await dialog.getByLabel('目录地址').fill('https://other.example.com/images')
  await dialog.getByLabel('目录地址').blur()
  await dialog.getByLabel('目录地址').fill('https://mirror.example.com/images/22.04')
  await dialog.getByLabel(/优先级/).fill('0')
  await dialog.getByLabel('备注').fill('test mirror')
  await dimensions('form', [320, 1366])
  await button('添加镜像源', dialog).click()
  await row('new-mirror').waitFor()
  assert.equal(sources.at(-1).description, 'test mirror')
  assert.equal(sources.at(-1).priority, 0)
  assert.equal(sources.at(-1).base_url, 'https://mirror.example.com/images/22.04/')
  assert.deepEqual(sources.at(-1).domain_allowlist, ['mirror.example.com'])
  await button('停用', row('regional')).click()
  await button('停用', page.locator('.modal-mask')).click()
  await button('启用', row('regional')).waitFor()
  await button('启用', row('regional')).click()
  for (const [name, state] of [['aliyun', '已取消'], ['regional', '结果未知']]) {
    await button('同步', row(name)).click()
    await page.locator('.toast.err').filter({ hasText: '同步' + state }).waitFor()
  }
  assert.equal(await page.locator('.toast.ok').filter({ hasText: '同步完成' }).count(), 0)
  remoteError = true
  await tab('远程镜像').click()
  await button('刷新镜像市场').click()
  await button('重新加载').waitFor()
  empty = true
  remoteError = false
  await button('重新加载').click()
  await button('同步目录').waitFor()
  await dimensions('empty', [1366, 320])
  await button('同步目录').click()
  await row('almalinux').waitFor()
  await tab('镜像源').click()
  await page.getByLabel('镜像源类型').selectOption('overseas')
  await page.getByLabel('全选本页可同步源').check()
  await button('批量同步 (2)').click()
  await page.locator('.toast.err').filter({ hasText: '提交失败 1/2' }).waitFor()
  await button('同步中', row('ubuntu-cloud')).waitFor()
  assert.equal(syncCalls.length, 5)
  await page.reload()
  assert.ok(await button('同步中', row('ubuntu-cloud')).isDisabled())
  assert.ok(await row('ubuntu-cloud').getByRole('checkbox').isDisabled())
  sources[2].sync_state = 'succeeded'
  await row('ubuntu-cloud').getByText('同步成功').waitFor()
  assert.equal(syncCalls.length, 5)
  await tab('远程镜像').click()
  await row('almalinux').getByText('创建虚拟机').click()
  await page.waitForFunction(() => document.querySelector('select[aria-label="本地镜像"]')?.value === 'local-0')
  assert.deepEqual(errors, [])
  console.log('PASS image market: layout, digest, filters, pagination, batch retry, edit sources, sync recovery, partial failure, VM selection')
} finally {
  await browser.close()
}
