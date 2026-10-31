<template>
  <h1>云盘与快照</h1>

  <h2>云盘</h2>
  <table v-if="volumes.length">
    <thead><tr><th>名称</th><th>角色</th><th>后端</th><th>大小</th><th>状态</th><th>节点</th><th>操作</th></tr></thead>
    <tbody>
      <tr v-for="v in volumes" :key="v.id">
        <td>{{ v.name }} <span class="mono muted">{{ short(v.id) }}</span></td>
        <td><span class="tag" :class="v.role === 'root' ? 'info' : 'gray'">{{ v.role }}</span></td>
        <td class="mono">{{ v.backend }}</td>
        <td class="mono">{{ v.size_gib }} GiB</td>
        <td><span class="tag" :class="volClass(v.state)">{{ v.state }}</span></td>
        <td class="mono muted">{{ short(v.node_id) }}</td>
        <td><button class="btn ghost" @click="selectVolume(v)">快照</button></td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无云盘。VM 根盘随创建自动生成（qcow2 / rbd）。</p>

  <div v-if="selected" class="card" style="margin-top:20px; max-width:640px;">
    <div class="label">创建快照 — {{ selected.name }}（crash 一致性；API 仅记录元数据，Agent 执行 qemu-img/RBD）</div>
    <div class="form-row">
      <input v-model="snapName" placeholder="快照名称 如 before-upgrade" style="width:220px" />
      <button class="btn" :disabled="creating || !snapName" @click="createSnapshot">创建快照</button>
    </div>
    <p class="err" v-if="err">{{ err }}</p>
  </div>

  <template v-if="selected">
    <h2>快照列表 — {{ selected.name }}</h2>
    <table v-if="snapshots.length">
      <thead><tr><th>快照</th><th>一致性</th><th>状态</th><th>保留量</th><th>创建时间</th></tr></thead>
      <tbody>
        <tr v-for="s in snapshots" :key="s.id">
          <td>{{ s.name }} <span class="mono muted">{{ short(s.id) }}</span></td>
          <td class="mono">{{ s.consistency }}</td>
          <td><span class="tag" :class="snapClass(s.state)">{{ s.state }}</span></td>
          <td class="mono">{{ fmtBytes(s.retained_bytes || 0) }}</td>
          <td class="muted">{{ new Date(s.created_at).toLocaleString() }}</td>
        </tr>
      </tbody>
    </table>
    <p v-else class="muted">暂无快照。</p>
  </template>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, pollTask, fmtBytes, short } from '../api.js'

const volumes = ref([]), snapshots = ref([])
const selected = ref(null), snapName = ref(''), creating = ref(false), err = ref('')

const volClass = (s) => ({ available: 'ok', attached: 'info', creating: 'gray',
  snapshotting: 'warn', error: 'bad' }[s] || 'gray')
const snapClass = (s) => ({ available: 'ok', creating: 'gray', deleting: 'warn', error: 'bad' }[s] || 'gray')

async function loadVolumes() {
  volumes.value = await api.list('/api/v1/volumes')
}
async function loadSnapshots() {
  if (!selected.value) return
  snapshots.value = await api.list(`/api/v1/volumes/${selected.value.id}/snapshots`)
  schedule()
}
let timer = null
function schedule() {
  clearTimeout(timer)
  if (snapshots.value.some(s => s.state === 'creating')) timer = setTimeout(loadSnapshots, 3000)
}

function selectVolume(v) { selected.value = v; snapName.value = ''; err.value = ''; loadSnapshots() }

async function createSnapshot() {
  creating.value = true; err.value = ''
  try {
    const { task_id, snapshot_id } = await api.post(`/api/v1/volumes/${selected.value.id}/snapshots`, { name: snapName.value })
    pollTask(task_id).then(t => {
      if (t.state === 'failed') err.value = `快照任务失败（${t.error_code || 'unknown'}）`
      loadSnapshots()
    })
    err.value = ''
    snapName.value = ''
    await loadSnapshots()
  } catch (e) { err.value = e.message } finally { creating.value = false }
}

onMounted(loadVolumes)
onUnmounted(() => clearTimeout(timer))
</script>
