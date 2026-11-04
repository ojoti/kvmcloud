<template>
  <h1>云盘与快照</h1>
  <p class="muted">
    云盘 = 虚拟机的硬盘；快照 = 在某一时刻给硬盘"拍一张照片"，改坏了可以回退。
    买下虚拟机自带的硬盘叫系统盘，后加的叫数据盘。
  </p>

  <h2>云盘</h2>
  <table v-if="volumes.length">
    <thead><tr><th>名称</th><th>角色</th><th>存储后端</th><th>大小</th><th>状态</th><th>所在节点</th><th>操作</th></tr></thead>
    <tbody>
      <tr v-for="v in volumes" :key="v.id">
        <td>{{ v.name }} <span class="mono muted">{{ short(v.id) }}</span></td>
        <td><span class="tag" :class="v.role === 'root' ? 'info' : 'gray'">{{ v.role === 'root' ? '系统盘' : '数据盘' }}</span></td>
        <td class="mono">{{ backendZh(v.backend) }}</td>
        <td class="mono">{{ v.size_gib }} GB</td>
        <td><span class="tag" :class="volClass(v.state)">{{ volumeStateZh(v.state) }}</span></td>
        <td class="mono muted">{{ short(v.node_id) }}</td>
        <td><button class="btn ghost" :class="{ 'btn': isSelected(v) }" @click="selectVolume(v)">快照</button></td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无云盘。创建虚拟机时会自动生成系统盘。</p>

  <div v-if="selected" class="card" style="margin-top:20px; max-width:640px;">
    <div class="label">创建快照 — {{ selected.name }}（保存当时磁盘的全部数据；运行中创建若遇到刚写入、尚未保存到磁盘的数据可能不在快照里）</div>
    <div class="form-row">
      <input v-model="snapName" placeholder="快照名称 如 before-upgrade（升级前备份）" style="width:220px" @keyup.enter="createSnapshot" />
      <button class="btn" :disabled="creating || !snapName" @click="createSnapshot">{{ creating ? '创建中…' : '创建快照' }}</button>
    </div>
    <p class="err" v-if="err">{{ err }}</p>
  </div>

  <template v-if="selected">
    <h2>快照列表 — {{ selected.name }}</h2>
    <table v-if="snapshots.length">
      <thead><tr><th>快照</th><th>状态</th><th>占用空间</th><th>创建时间</th><th>操作</th></tr></thead>
      <tbody>
        <tr v-for="s in snapshots" :key="s.id">
          <td>{{ s.name }} <span class="mono muted">{{ short(s.id) }}</span></td>
          <td>
            <span class="tag" :class="snapClass(s.state)">{{ snapshotStateZh(s.state) }}</span>
            <span class="err" style="margin:0 0 0 8px;" v-if="s.state === 'failed' && (s.error_code || s.error)">
              {{ failText(s.error_code || s.error) }} <span class="mono muted">编号 {{ short(s.id) }}</span>
            </span>
          </td>
          <td class="mono">{{ fmtBytes(s.retained_bytes || 0) }}</td>
          <td class="muted">{{ fmtTime(s.created_at) }}</td>
          <td>
            <button v-if="s.state !== 'deleting'" class="btn ghost" @click="delSnapshot(s)">删除</button>
            <span class="muted" v-else>删除中…</span>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-else class="muted">暂无快照。升级、改配置前先拍一个，改坏了能回退。</p>
  </template>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, pollTask, fmtBytes, short } from '../api.js'
import { toastOk, toastErr, confirmDialog, errText, fmtTime, volumeStateZh, snapshotStateZh } from '../ui.js'

const volumes = ref([]), snapshots = ref([])
const selected = ref(null), snapName = ref(''), creating = ref(false), err = ref('')

const isSelected = (v) => selected.value && selected.value.id === v.id
const backendZh = (b) => ({ local: '本地存储', rbd: '分布式存储' }[b] || b)
const volClass = (s) => ({ available: 'ok', attached: 'info', creating: 'gray',
  snapshotting: 'warn', error: 'bad' }[s] || 'gray')
const snapClass = (s) => ({ available: 'ok', creating: 'gray', deleting: 'warn', error: 'bad' }[s] || 'gray')
const failText = (c) => errText({ code: c, message: c }, '快照失败')

async function loadVolumes() {
  volumes.value = await api.list('/api/v1/volumes')
}
async function loadSnapshots() {
  if (!selected.value) return
  try {
    snapshots.value = await api.list(`/api/v1/volumes/${selected.value.id}/snapshots`)
  } catch { snapshots.value = [] }
  schedule()
}
let timer = null
function schedule() {
  clearTimeout(timer)
  if (snapshots.value.some(s => s.state === 'creating' || s.state === 'deleting')) timer = setTimeout(loadSnapshots, 3000)
}

function selectVolume(v) { selected.value = v; snapName.value = ''; err.value = ''; loadSnapshots() }

async function createSnapshot() {
  creating.value = true; err.value = ''
  try {
    const { task_id, snapshot_id } = await api.post(`/api/v1/volumes/${selected.value.id}/snapshots`, { name: snapName.value })
    toastOk('快照任务已提交')
    pollTask(task_id).then(t => {
      if (t.state === 'failed') {
        err.value = `快照任务失败：${failText(t.error_code)}` + (snapshot_id ? `（快照编号 ${short(snapshot_id)}）` : '')
        toastErr(err.value)
      } else if (t.state === 'succeeded') toastOk('快照创建完成')
      loadSnapshots()
    })
    err.value = ''
    snapName.value = ''
    await loadSnapshots()
  } catch (e) {
    err.value = errText(e, '快照创建失败')
    toastErr(err.value)
  } finally { creating.value = false }
}

async function delSnapshot(s) {
  const go = await confirmDialog({
    title: '删除快照？',
    body: `快照「${s.name}」删除后释放 ${fmtBytes(s.retained_bytes || 0)} 空间。此操作不可恢复。`,
    danger: true, okText: '删除快照',
  })
  if (!go) return
  try {
    const resp = await api.del(`/api/v1/snapshots/${s.id}`)
    toastOk('快照删除任务已提交')
    if (resp && resp.task_id) {
      pollTask(resp.task_id).then(t => {
        if (t.state === 'failed') toastErr('快照删除失败：' + failText(t.error_code))
        else toastOk('快照已删除，空间已释放')
        loadSnapshots()
      }).catch((e) => toastErr('删除查询失败：' + errText(e)))
    }
    await loadSnapshots()
  } catch (e) {
    const msg = errText(e, '删除失败')
    toastErr(msg)
  }
}

onMounted(loadVolumes)
onUnmounted(() => clearTimeout(timer))
</script>
