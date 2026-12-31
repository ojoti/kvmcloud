<template>
  <h1>云盘与快照</h1>
  <h2>云盘</h2>
  <p v-if="volumesLoading" class="muted">正在加载云盘…</p>
  <p v-else-if="volumesError" class="err" role="alert">
    {{ volumesError }} <button class="btn ghost" @click="loadVolumes">重试</button>
  </p>
  <table v-else-if="volumes.length" class="volume-list">
    <thead><tr><th>名称</th><th>角色</th><th>存储后端</th><th>大小</th><th>状态</th><th>所在节点</th><th>操作</th></tr></thead>
    <tbody>
      <tr v-for="v in volumes" :key="v.id" :class="{ selected: isSelected(v) }">
        <td class="name">{{ v.name }} <span class="mono muted">{{ short(v.id) }}</span></td>
        <td><span class="tag" :class="v.role === 'root' ? 'info' : 'gray'">{{ v.role === 'root' ? '系统盘' : '数据盘' }}</span></td>
        <td class="mono">{{ backendZh(v.backend) }}</td>
        <td class="mono">{{ v.size_gib }} GiB</td>
        <td><span class="tag" :class="volClass(v.state)">{{ volumeStateZh(v.state) }}</span></td>
        <td class="mono muted"><span class="compact-label">节点 </span>{{ short(v.node_id) }}</td>
        <td><button class="btn" :class="{ ghost: !isSelected(v) }" :aria-pressed="!!isSelected(v)" @click="selectVolume(v)">快照</button></td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无云盘</p>

  <template v-if="selected">
    <h2 class="snapshot-title">{{ selected.name }} 的快照 <span class="mono muted">{{ short(selected.id) }}</span></h2>
    <p v-if="selected.role === 'root' && selected.backend === 'qcow2'" class="muted">系统盘快照仅可在关机时创建或删除。</p>
    <div class="form-row snapshot-form">
      <input v-model="snapName" aria-label="快照名称" placeholder="快照名称" maxlength="64" @keyup.enter="createSnapshot" />
      <button class="btn" :disabled="busy || !snapName.trim()" @click="createSnapshot">{{ creating ? '创建中…' : '创建快照' }}</button>
    </div>
    <p class="err" v-if="err" role="alert">{{ err }}</p>
    <p v-if="loadError" class="err" role="alert">{{ loadError }} <button class="btn ghost" @click="loadSnapshots">重试</button></p>
    <p v-else-if="loading" class="muted">加载中…</p>
    <table v-else-if="snapshots.length" class="snapshot-list">
      <thead><tr><th>快照</th><th>状态</th><th>占用空间</th><th>创建时间</th><th>操作</th></tr></thead>
      <tbody>
        <tr v-for="s in snapshots" :key="s.id">
          <td class="name">{{ s.name }} <span class="mono muted">{{ short(s.id) }}</span></td>
          <td>
            <span class="tag" :class="snapClass(s.state)">{{ snapshotStateZh(s.state) }}</span>
            <span class="err" style="margin:0 0 0 8px;" v-if="s.state === 'error' && (s.error_code || s.error)">
              {{ failText(s.error_code || s.error) }} <span class="mono muted">编号 {{ short(s.id) }}</span>
            </span>
          </td>
          <td class="mono">{{ fmtBytes(s.retained_bytes || 0) }}</td>
          <td class="muted">{{ fmtTime(s.created_at) }}</td>
          <td>
            <button v-if="s.state !== 'deleting'" class="btn ghost" :disabled="busy" @click="delSnapshot(s)">删除</button>
            <span class="muted" v-else>删除中…</span>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-else class="muted">暂无快照</p>
  </template>
</template>

<script setup>
import { computed, ref, onMounted, onUnmounted } from 'vue'
import { api, pollTask, fmtBytes, short } from '../api.js'
import { toastOk, toastErr, confirmDialog, errText, fmtTime, volumeStateZh, snapshotStateZh, vmStateZh } from '../ui.js'

const volumes = ref([]), snapshots = ref([])
const volumesLoading = ref(true), volumesError = ref('')
const selected = ref(null), snapName = ref(''), creating = ref(false), err = ref('')
const loading = ref(false), deleting = ref(false), loadError = ref('')
const pending = computed(() => snapshots.value.some(s => s.state === 'creating' || s.state === 'deleting'))
const busy = computed(() => loading.value || !!loadError.value || creating.value || deleting.value || pending.value)

const isSelected = (v) => selected.value && selected.value.id === v.id
const backendZh = (b) => ({ local: '本地存储', rbd: '分布式存储' }[b] || b)
const volClass = (s) => ({ available: 'ok', attached: 'info', creating: 'gray',
  snapshotting: 'warn', error: 'bad' }[s] || 'gray')
const snapClass = (s) => ({ available: 'ok', creating: 'gray', deleting: 'warn', error: 'bad' }[s] || 'gray')
const failText = (c) => errText({ code: c, message: c }, '快照失败')

async function loadVolumes() {
  volumesLoading.value = true
  volumesError.value = ''
  try {
    volumes.value = await api.list('/api/v1/volumes')
  } catch (e) {
    volumesError.value = errText(e, '云盘加载失败')
  } finally { volumesLoading.value = false }
}
let timer = null, request = 0
async function loadSnapshots() {
  if (!selected.value) return
  clearTimeout(timer)
  const current = ++request
  try {
    const items = await api.list(`/api/v1/volumes/${selected.value.id}/snapshots`)
    if (current !== request) return
    snapshots.value = items
    loadError.value = ''
    if (pending.value) timer = setTimeout(loadSnapshots, 3000)
  } catch (e) {
    if (current === request) loadError.value = errText(e, '快照加载失败')
  } finally {
    if (current === request) loading.value = false
  }
}

function selectVolume(v) {
  selected.value = v
  snapshots.value = []
  snapName.value = err.value = loadError.value = ''
  loading.value = true
  loadSnapshots()
}

async function trackSnapshot(taskId, volume, action) {
  try {
    const t = await pollTask(taskId)
    if (t.state === 'succeeded') {
      toastOk(`快照${action}完成`)
    } else {
      const detail = t.state === 'failed' ? `失败：${failText(t.error_code || '任务失败')}` : vmStateZh(t.state)
      const message = `快照${action}${detail}（任务 ${short(taskId)}）`
      if (isSelected(volume)) err.value = message
      else toastErr(`${volume.name}：${message}`)
    }
  } catch (e) {
    toastErr('快照任务查询失败：' + errText(e))
  } finally {
    if (isSelected(volume)) loadSnapshots()
  }
}

async function createSnapshot() {
  if (busy.value || !snapName.value.trim()) return
  const volume = selected.value
  creating.value = true; err.value = ''
  try {
    const { task_id } = await api.post(`/api/v1/volumes/${volume.id}/snapshots`, { name: snapName.value.trim() })
    trackSnapshot(task_id, volume, '创建')
    if (!isSelected(volume)) return
    snapName.value = ''
    await loadSnapshots()
  } catch (e) {
    const msg = errText(e, '快照创建失败')
    if (isSelected(volume)) err.value = msg
    else toastErr(msg)
  } finally { creating.value = false }
}

async function delSnapshot(s) {
  if (busy.value) return
  const volume = selected.value
  const go = await confirmDialog({
    title: '删除快照？',
    body: `快照「${s.name}」删除后释放 ${fmtBytes(s.retained_bytes || 0)} 空间。此操作不可恢复。`,
    danger: true, okText: '删除快照',
  })
  if (!go || !isSelected(volume) || busy.value) return
  deleting.value = true; err.value = ''
  try {
    const resp = await api.del(`/api/v1/snapshots/${s.id}`)
    if (resp?.task_id) trackSnapshot(resp.task_id, volume, '删除')
    if (isSelected(volume)) await loadSnapshots()
  } catch (e) {
    const msg = errText(e, '删除失败')
    if (isSelected(volume)) err.value = msg
    else toastErr(msg)
  } finally { deleting.value = false }
}

onMounted(loadVolumes)
onUnmounted(() => {
  selected.value = null
  request++
  clearTimeout(timer)
})
</script>

<style scoped>
.selected { background: var(--accent-soft); }
.name, .snapshot-title { overflow-wrap: anywhere; }
.compact-label { display: none; }
.snapshot-form input { width: 240px; min-width: 0; }
td:last-child { width: 1%; white-space: nowrap; }
@media (max-width: 760px) {
  .snapshot-form { flex-wrap: nowrap; }
  .snapshot-form input { flex: 1; }
  .compact-label { display: inline; }
  table, tbody { display: block; }
  thead { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
  tr {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto auto;
    gap: 8px 12px;
    align-items: center;
    padding: 12px;
    border-bottom: 1px solid var(--border);
  }
  tr:last-child { border-bottom: none; }
  td, td:last-child { width: auto; border: 0; padding: 0; }
  td:last-child { grid-area: 1 / 3; text-align: right; }
  .volume-list td:nth-child(5) { grid-area: 1 / 2; }
  .volume-list td:nth-child(6) { grid-area: 3 / 1 / 4 / -1; }
  .snapshot-list td:nth-child(4) { grid-area: 2 / 1 / 3 / 3; }
  .snapshot-list td:nth-child(3) { text-align: right; }
}
</style>
