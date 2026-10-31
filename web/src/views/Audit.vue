<template>
  <h1>审计日志</h1>
  <p class="muted">写操作在事务内追加（append-only，触发器拒绝篡改）；仅展示脱敏元数据。</p>

  <table v-if="logs.length">
    <thead><tr><th>时间</th><th>操作者</th><th>动作</th><th>资源</th><th>结果</th><th>请求 ID</th><th>元数据</th></tr></thead>
    <tbody>
      <tr v-for="l in logs" :key="l.id">
        <td class="muted">{{ new Date(l.created_at).toLocaleString() }}</td>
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
  <p v-else class="muted">暂无审计记录。</p>

  <div class="form-row" style="margin-top:16px;" v-if="logs.length === pageSize">
    <button class="btn ghost" @click="older">加载更早（before 游标）</button>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api, short } from '../api.js'

const pageSize = 50
const logs = ref([])
const cursor = ref('')

const jsonOneLine = (m) => (m ? JSON.stringify(m) : '—')

async function load(reset = true) {
  const q = new URLSearchParams({ limit: String(pageSize) })
  if (!reset && cursor.value) q.set('before', cursor.value)
  const d = await api.get('/api/v1/audit-logs?' + q.toString())
  const items = (d && d.items) || []
  logs.value = reset ? items : logs.value.concat(items)
  if (items.length) cursor.value = items[items.length - 1].created_at
}
function older() { load(false) }

onMounted(() => load())
</script>
