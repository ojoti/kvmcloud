<template>
  <h1>任务</h1>
  <p class="muted" style="margin-bottom:10px;">
    耗时的操作（如下载镜像、创建虚拟机）都在后台排队执行，这里能看到每一步的进度和失败原因，无需守着页面等。
  </p>
  <div class="form-row">
    <select v-model="stateFilter" style="width:150px">
      <option value="">全部状态</option>
      <option v-for="s in ['pending','running','succeeded','failed','cancelled']" :key="s" :value="s">{{ stateZh(s) }}</option>
    </select>
    <select v-model="kindFilter" style="width:200px">
      <option value="">全部类型</option>
      <option v-for="k in kinds" :key="k" :value="k">{{ kindZh(k) }}</option>
    </select>
    <button class="btn ghost" @click="load">刷新</button>
    <span class="muted" v-if="activeCount">进行中 {{ activeCount }} 项（每 3 秒自动刷新）</span>
  </div>

  <table v-if="tasks.length">
    <thead><tr>
      <th>任务</th><th>类型</th><th>状态</th><th>进度</th><th>关联</th><th>错误</th><th>更新时间</th>
    </tr></thead>
    <tbody>
      <tr v-for="t in tasks" :key="t.id">
        <td class="mono">{{ short(t.id) }}</td>
        <td>{{ kindZh(t.kind) }}</td>
        <td><span class="tag" :class="stateClass(t.state)">{{ stateZh(t.state) }}</span></td>
        <td><div class="progress" v-if="!done(t.state)"><i :style="{ width: t.progress + '%' }"></i></div>
          <span class="muted" v-else>—</span></td>
        <td class="mono muted">{{ related(t) }}</td>
        <td>
          <template v-if="t.error_code">
            <span class="err" style="margin:0;">{{ failText(t.error_code) }}</span>
            <span class="mono muted" style="margin-left:6px;" :title="'任务编号 ' + t.id">编号 {{ short(t.id) }}</span>
          </template>
          <span class="muted" v-else>—</span>
        </td>
        <td class="muted">{{ fmtTime(t.updated_at) }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无匹配任务。下载镜像、创建虚拟机等操作提交后，都会在这里出现。</p>
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { api, taskDone, short } from '../api.js'
import { errText, vmStateZh as stateZh, taskKindZh as kindZh, fmtTime } from '../ui.js'

const kinds = ['vm.create', 'vm.bandwidth', 'vm.nat', 'vm.security', 'vm.resize',
  'vm.adopt', 'vm.scan', 'vm.migrate', 'vm.recycle', 'vm.restore', 'vm.purge',
  'volume.snapshot', 'image.pull', 'image.source.sync']
const tasks = ref([])
const stateFilter = ref(''), kindFilter = ref('')

const activeCount = computed(() => tasks.value.filter(t => !done(t.state)).length)
const done = taskDone
const stateClass = (s) => (s === 'succeeded' ? 'ok' : s === 'failed' ? 'bad'
  : s === 'running' ? 'info' : s === 'pending' ? 'gray' : 'warn')
const failText = (c) => errText({ code: c, message: c }, '任务失败')
const related = (t) => t.vm_id ? 'vm ' + short(t.vm_id)
  : t.volume_id ? 'vol ' + short(t.volume_id)
  : t.image_id ? 'img ' + short(t.image_id) : '—'

async function load() {
  const q = new URLSearchParams()
  if (stateFilter.value) q.set('state', stateFilter.value)
  if (kindFilter.value) q.set('kind', kindFilter.value)
  tasks.value = await api.list('/api/v1/tasks?' + q.toString())
  schedule()
}
let timer = null
function schedule() {
  clearTimeout(timer)
  if (activeCount.value) timer = setTimeout(load, 3000)
}

onMounted(load)
onUnmounted(() => clearTimeout(timer))
</script>
