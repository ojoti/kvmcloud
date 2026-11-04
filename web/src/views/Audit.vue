<template>
  <h1>审计日志</h1>
  <p class="muted">谁在什么时间做了什么操作，全部留痕、无法篡改；记录经过脱敏，不包含密码等敏感内容。</p>

  <div class="filter-bar">
    <select v-model="outcomeFilter" style="width:140px">
      <option value="">全部结果</option>
      <option value="accepted">成功</option>
      <option value="rejected">被拒绝</option>
    </select>
    <input v-model="kw" placeholder="搜索操作 / 资源 / 请求编号" style="width:240px" />
    <button class="btn ghost" style="padding:3px 10px;" @click="copyPage">复制本页记录</button>
    <button class="btn ghost" style="padding:3px 10px;" :disabled="exporting" @click="exportCsv">
      {{ exporting ? '导出中…' : '导出 CSV' }}
    </button>
    <span class="muted">本页 {{ filtered.length }} 条</span>
  </div>

  <table v-if="filtered.length">
    <thead><tr><th>时间</th><th>操作者</th><th>操作</th><th>资源</th><th>结果</th><th>请求编号</th><th>详情</th></tr></thead>
    <tbody>
      <tr v-for="l in filtered" :key="l.id">
        <td class="muted">{{ fmtTime(l.created_at) }}</td>
        <td class="mono">{{ short(l.actor_id) }}</td>
        <td>{{ actionZh(l.action) }}</td>
        <td class="mono">{{ l.resource_type }} · {{ short(l.resource_id) }}</td>
        <td><span class="tag" :class="l.outcome === 'accepted' || l.outcome === 'completed' ? 'ok' : 'bad'">{{ l.outcome === 'accepted' || l.outcome === 'completed' ? '成功' : '被拒绝' }}</span></td>
        <td class="mono muted">{{ short(l.request_id) }}</td>
        <td class="mono muted" style="max-width:280px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;"
          :title="JSON.stringify(l.metadata)">{{ jsonOneLine(l.metadata) }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else-if="loaded && logs.length" class="muted">无匹配记录（调整筛选条件试试）。</p>
  <p v-else class="muted">暂无审计记录。执行过创建、删除等操作后会出现在这里。</p>

  <div class="form-row" style="margin-top:16px;" v-if="logs.length === pageSize || more">
    <button class="btn ghost" @click="older">{{ loadingMore ? '加载中…' : '加载更早的记录' }}</button>
  </div>
</template>

<script setup>
import { ref, computed, onMounted } from 'vue'
import { api, short, copyText } from '../api.js'
import { toastOk, toastErr, errText, fmtTime, auditActionZh as actionZh } from '../ui.js'

const pageSize = 50
const exportPageSize = 200
const exportHardCap = 5000 // 防失控：单次导出上限（与后端 listHardLimit 无关，纯前端保护）
const logs = ref([])
const cursor = ref('')
const loaded = ref(false), more = ref(false), loadingMore = ref(false)
const exporting = ref(false)
const outcomeFilter = ref(''), kw = ref('')

const filtered = computed(() => filterList(logs.value))

function filterList(list) {
  let out = list
  if (outcomeFilter.value === 'accepted') out = out.filter(l => l.outcome === 'accepted' || l.outcome === 'completed')
  if (outcomeFilter.value === 'rejected') out = out.filter(l => !(l.outcome === 'accepted' || l.outcome === 'completed'))
  const k = kw.value.trim().toLowerCase()
  if (k) out = out.filter(l =>
    (l.action || '').toLowerCase().includes(k) ||
    (l.resource_type || '').toLowerCase().includes(k) ||
    (l.request_id || '').toLowerCase().includes(k))
  return out
}

const jsonOneLine = (m) => (m ? JSON.stringify(m) : '—')

async function copyPage() {
  try {
    const text = logs.value.map(l => JSON.stringify({
      time: l.created_at, actor: l.actor_id, action: l.action,
      resource: `${l.resource_type}:${l.resource_id}`, outcome: l.outcome, request_id: l.request_id,
      metadata: l.metadata,
    })).join('\n')
    await copyText(text)
    toastOk(`已复制 ${logs.value.length} 条审计记录（本页）`)
  } catch (e) { toastErr('复制失败：浏览器剪贴板权限受限，请手动选择') }
}

// ---- CSV 导出：循环 keyset 游标拉全量 → 应用当前筛选 → Blob 下载 ----
// 防注入：CSV 单元格以 "=+-@ 开头时前置单引号（Excel 公式注入防护）；
// 值统一双引号包裹（内部引号翻倍），文件头带 BOM 保证 Excel 识别 UTF-8。
function csvCell(v) {
  let s = v == null ? '' : String(v)
  if (/^[=+\-@]/.test(s)) s = "'" + s
  return '"' + s.replaceAll('"', '""') + '"'
}

function csvFilename() {
  const d = new Date()
  const p = (n) => String(n).padStart(2, '0')
  return `audit-${d.getFullYear()}${p(d.getMonth() + 1)}${p(d.getDate())}-${p(d.getHours())}${p(d.getMinutes())}.csv`
}

async function exportCsv() {
  exporting.value = true
  try {
    const all = []
    let before = ''
    // keyset 循环：每页 200，直到不足一页或触达硬上限。
    for (let page = 0; page * exportPageSize < exportHardCap; page++) {
      const q = new URLSearchParams({ limit: String(exportPageSize) })
      if (before) q.set('before', before)
      const d = await api.get('/api/v1/audit-logs?' + q.toString())
      const items = (d && d.items) || []
      all.push(...items)
      if (items.length < exportPageSize) break
      before = items[items.length - 1].created_at
    }
    const rows = filterList(all)
    const header = ['时间', '操作者', '操作', '资源类型', '资源ID', '结果', '请求编号', '详情']
    const lines = [header.map(csvCell).join(',')]
    for (const l of rows) {
      lines.push([
        l.created_at || '', l.actor_id || '', actionZh(l.action), l.resource_type || '',
        l.resource_id || '', l.outcome === 'accepted' || l.outcome === 'completed' ? '成功' : '被拒绝',
        l.request_id || '', jsonOneLine(l.metadata),
      ].map(csvCell).join(','))
    }
    const blob = new Blob(['\uFEFF' + lines.join('\r\n')], { type: 'text/csv;charset=utf-8' })
    const link = document.createElement('a')
    link.href = URL.createObjectURL(blob)
    link.download = csvFilename()
    document.body.appendChild(link)
    link.click()
    document.body.removeChild(link)
    URL.revokeObjectURL(link.href)
    const capped = all.length >= exportHardCap ? `（已达上限 ${exportHardCap} 条，如需更多请缩小时间范围）` : ''
    toastOk(`已导出 ${rows.length} 条审计记录${capped}`)
  } catch (e) {
    toastErr('导出失败：' + errText(e))
  } finally {
    exporting.value = false
  }
}

async function load(reset = true) {
  const q = new URLSearchParams({ limit: String(pageSize) })
  if (!reset && cursor.value) q.set('before', cursor.value)
  try {
    const d = await api.get('/api/v1/audit-logs?' + q.toString())
    const items = (d && d.items) || []
    logs.value = reset ? items : logs.value.concat(items)
    if (items.length) cursor.value = items[items.length - 1].created_at
    more.value = items.length === pageSize
    loaded.value = true
  } catch (e) { toastErr('审计加载失败：' + errText(e)) }
}
function older() { loadingMore.value = true; load(false).finally(() => { loadingMore.value = false }) }

onMounted(() => load())
</script>
