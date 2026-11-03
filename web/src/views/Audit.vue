<template>
  <h1>审计日志</h1>
  <p class="muted">写操作在事务内追加（append-only，触发器拒绝篡改）；仅展示脱敏元数据。</p>

  <div class="filter-bar">
    <select v-model="outcomeFilter" style="width:140px">
      <option value="">全部结果</option>
      <option value="accepted">accepted / completed</option>
      <option value="rejected">rejected（拒绝）</option>
    </select>
    <input v-model="kw" placeholder="搜索动作 / 资源 / 请求 ID" style="width:240px" />
    <button class="btn ghost" style="padding:3px 10px;" @click="copyPage">复制本页 JSON</button>
    <span class="muted">本页 {{ filtered.length }} 条</span>
  </div>

  <table v-if="filtered.length">
    <thead><tr><th>时间</th><th>操作者</th><th>动作</th><th>资源</th><th>结果</th><th>请求 ID</th><th>元数据</th></tr></thead>
    <tbody>
      <tr v-for="l in filtered" :key="l.id">
        <td class="muted">{{ fmtTime(l.created_at) }}</td>
        <td class="mono">{{ short(l.actor_id) }}</td>
        <td class="mono">{{ l.action }}</td>
        <td class="mono">{{ l.resource_type }} · {{ short(l.resource_id) }}</td>
        <td><span class="tag" :class="l.outcome === 'accepted' || l.outcome === 'completed' ? 'ok' : 'bad'">{{ l.outcome }}</span></td>
        <td class="mono muted">{{ short(l.request_id) }}</td>
        <td class="mono muted" style="max-width:280px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;"
          :title="JSON.stringify(l.metadata)">{{ jsonOneLine(l.metadata) }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else-if="loaded && logs.length" class="muted">无匹配记录（调整筛选条件）。</p>
  <p v-else class="muted">暂无审计记录。</p>

  <div class="form-row" style="margin-top:16px;" v-if="logs.length === pageSize || more">
    <button class="btn ghost" @click="older">{{ loadingMore ? '加载中…' : '加载更早（before 游标）' }}</button>
  </div>
</template>

<script setup>
import { ref, computed, onMounted } from 'vue'
import { api, short } from '../api.js'
import { toastOk, toastErr, errText, fmtTime } from '../ui.js'

const pageSize = 50
const logs = ref([])
const cursor = ref('')
const loaded = ref(false), more = ref(false), loadingMore = ref(false)
const outcomeFilter = ref(''), kw = ref('')

const filtered = computed(() => {
  let list = logs.value
  if (outcomeFilter.value === 'accepted') list = list.filter(l => l.outcome === 'accepted' || l.outcome === 'completed')
  if (outcomeFilter.value === 'rejected') list = list.filter(l => !(l.outcome === 'accepted' || l.outcome === 'completed'))
  const k = kw.value.trim().toLowerCase()
  if (k) list = list.filter(l =>
    (l.action || '').toLowerCase().includes(k) ||
    (l.resource_type || '').toLowerCase().includes(k) ||
    (l.request_id || '').toLowerCase().includes(k))
  return list
})

const jsonOneLine = (m) => (m ? JSON.stringify(m) : '—')

async function copyPage() {
  try {
    const text = logs.value.map(l => JSON.stringify({
      time: l.created_at, actor: l.actor_id, action: l.action,
      resource: `${l.resource_type}:${l.resource_id}`, outcome: l.outcome, request_id: l.request_id,
      metadata: l.metadata,
    })).join('\n')
    await navigator.clipboard.writeText(text)
    toastOk(`已复制 ${logs.value.length} 条审计记录（本页）`)
  } catch (e) { toastErr('复制失败：浏览器剪贴板权限受限，请手动选择') }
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
