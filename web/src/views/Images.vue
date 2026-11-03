<template>
  <h1>镜像市场</h1>
  <div class="banner warn" style="margin-bottom:16px;">
    <b>第三方来源声明：</b>预置镜像源（Linux 发行版镜像 / Windows 评估版镜像）均为
    <b>第三方公开镜像站或官方发布站</b>，镜像内容、完整性与可用性由第三方提供与维护，
    <b>与本平台无关</b>。下载完成后请以官方 CHECKSUM 自行校验 SHA-256（平台内置校验仅为传输完整性）。
  </div>
  <p class="muted">镜像源管理 → 远端镜像同步 → 按需拉取到本地池（下载 → SHA-256 校验 → 转换 → 注入）。</p>

  <!-- ==================== 镜像源 ==================== -->
  <h2>镜像源</h2>
  <div class="card" style="max-width:920px;">
    <div class="label">添加自定义源（custom 源必须声明可下载域名白名单）</div>
    <div class="form-row">
      <input v-model="srcForm.name" placeholder="名称 如 my-mirror" style="width:140px" />
      <select v-model="srcForm.kind" style="width:110px">
        <option value="domestic">domestic</option>
        <option value="overseas">overseas</option>
        <option value="custom">custom</option>
      </select>
      <input v-model="srcForm.base_url" placeholder="https://mirror.example.com/path/" style="min-width:260px" />
      <input v-model="srcForm.egress_bytes_limit" type="number" min="1" placeholder="单文件上限字节" style="width:150px" />
      <input v-model.number="srcForm.priority" type="number" min="0" max="1000" placeholder="优先级" style="width:90px" />
      <button class="btn" :disabled="creating" @click="createSource">{{ creating ? '添加中…' : '添加' }}</button>
    </div>
    <div class="form-row" v-if="srcForm.kind === 'custom'">
      <input v-model="srcForm.domainsText" placeholder="域名白名单，逗号分隔 如 mirrors.example.com,cdn.example.org" style="min-width:420px" />
    </div>
    <div class="form-row">
      <input v-model="srcForm.description" placeholder="描述（可选；预置第三方源会标注与本平台无关的免责声明）" style="min-width:460px" />
    </div>
    <p class="err" v-if="srcErr">{{ srcErr }}</p>
  </div>

  <table v-if="sources.length" style="margin-top:16px;">
    <thead><tr><th>名称</th><th>类型</th><th>优先级</th><th>状态</th><th>最近同步</th><th>操作</th></tr></thead>
    <tbody>
      <tr v-for="s in sources" :key="s.id">
        <td>
          <span class="tag gray" title="第三方来源，与本平台无关">3rd</span> {{ s.name }}
          <div class="muted" style="max-width:420px;white-space:normal;margin-top:2px;" v-if="s.description">{{ s.description }}</div>
        </td>
        <td><span class="tag" :class="kindClass(s.kind)">{{ s.kind }}</span></td>
        <td class="mono">{{ s.priority }}</td>
        <td><span class="tag" :class="s.state === 'active' ? 'ok' : 'gray'">{{ s.state }}</span></td>
        <td class="muted">{{ s.last_synced_at ? fmtTime(s.last_synced_at) : '从未' }}</td>
        <td>
          <button class="btn ghost" :disabled="syncingId === s.id" @click="sync(s)">
            {{ syncingId === s.id ? '同步中…' : '同步' }}
          </button>
          <button class="btn ghost" @click="toggle(s)">{{ s.state === 'active' ? '禁用' : '启用' }}</button>
          <button class="btn ghost" @click="del(s)">删除</button>
        </td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无镜像源。平台预置源随主控首次迁移自动写入（新装生效），或上方添加自定义源。</p>

  <!-- ==================== 远端镜像 ==================== -->
  <h2>远端镜像（按需拉取）</h2>
  <div class="form-row">
    <select v-model="remoteFilter" style="width:220px">
      <option value="">全部来源</option>
      <option v-for="s in sources" :key="s.id" :value="s.id">{{ s.name }}</option>
    </select>
    <select v-model="remoteArch" style="width:120px">
      <option value="">全部架构</option>
      <option value="x86_64">x86_64</option>
      <option value="aarch64">aarch64</option>
    </select>
    <button class="btn" :disabled="!selectedRemote.length || pulling" @click="pullSelected">
      {{ pulling ? '拉取中…' : '拉取选中（' + selectedRemote.length + '）' }}
    </button>
    <select v-model="pullOs" style="width:130px" title="拉取注入路径：linux=Cloud-Init / windows=virtio 驱动">
      <option value="linux">OS: linux</option>
      <option value="windows">OS: windows</option>
    </select>
  </div>
  <table v-if="remoteImages.length">
    <thead><tr><th style="width:32px;"></th><th>名称</th><th>版本</th><th>架构</th><th>格式</th><th>大小</th><th>SHA-256</th></tr></thead>
    <tbody>
      <tr v-for="r in remoteImages" :key="r.id">
        <td><input type="checkbox" :value="r.id" v-model="selectedRemote" /></td>
        <td>{{ r.name }}</td>
        <td class="mono">{{ r.version }}</td>
        <td class="mono">{{ r.arch }}</td>
        <td><span class="tag gray">{{ r.format }}</span></td>
        <td class="mono">{{ r.size_bytes ? fmtBytes(r.size_bytes) : '—' }}</td>
        <td class="mono muted">{{ r.sha256 ? r.sha256.slice(0, 16) + '…' : '源未提供' }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无远端镜像：先「同步」镜像源。</p>

  <!-- ==================== 本地镜像 ==================== -->
  <h2>本地镜像库</h2>
  <table v-if="localImages.length">
    <thead><tr><th>名称</th><th>OS</th><th>状态</th><th>大小</th><th>错误</th><th>更新时间</th></tr></thead>
    <tbody>
      <tr v-for="l in localImages" :key="l.id">
        <td>{{ l.name }}</td>
        <td class="mono">{{ l.os_type }}</td>
        <td>
          <span class="tag" :class="pullStateClass(l.pull_state)">{{ l.pull_state }}</span>
          <span class="muted" v-if="downloading(l.pull_state)">…（3s 轮询）</span>
        </td>
        <td class="mono">{{ l.size_bytes ? fmtBytes(l.size_bytes) : '—' }}</td>
        <td class="mono muted">{{ l.error_code || '—' }}</td>
        <td class="muted">{{ fmtTime(l.updated_at || l.created_at) }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无本地镜像。选择远端镜像「按需拉取」（下载分段 / rocky 镜像约 1-2 GB，需数分钟）。</p>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, pollTask, fmtBytes } from '../api.js'
import { toastOk, toastErr, confirmDialog, errText, fmtTime } from '../ui.js'

const sources = ref([]), remoteImages = ref([]), localImages = ref([])
const selectedRemote = ref([])
const remoteFilter = ref(''), remoteArch = ref(''), pullOs = ref('linux')
const creating = ref(false), pulling = ref(false)
const syncingId = ref('') // busy 态：同一源防重复同步
const srcErr = ref('')
const srcForm = ref({ name: '', kind: 'custom', base_url: '', egress_bytes_limit: 17179869184, priority: 100, domainsText: '' })

const kindClass = (k) => (k === 'domestic' ? 'ok' : k === 'overseas' ? 'info' : 'purple')
// pending 灰 / downloading 蓝 / verifying 蓝闪 / converting 橙 / injecting 紫 / available 绿 / failed 红
const pullStateClass = (s) => ({
  available: 'ok', failed: 'bad', converting: 'warn',
  downloading: 'info', verifying: 'info', injecting: 'purple', pending: 'gray',
}[s] || 'gray')
const downloading = (s) => !['available', 'failed', 'retired'].includes(s)

async function loadSources() {
  sources.value = await api.list('/api/v1/image-sources')
}
async function loadRemote() {
  const q = new URLSearchParams()
  if (remoteFilter.value) q.set('source_id', remoteFilter.value)
  if (remoteArch.value) q.set('arch', remoteArch.value)
  remoteImages.value = await api.list('/api/v1/remote-images?' + q.toString())
}
async function loadLocal() {
  localImages.value = await api.list('/api/v1/local-images')
  scheduleLocalPoll()
}
let pollTimer = null
function scheduleLocalPoll() {
  clearTimeout(pollTimer)
  if (localImages.value.some(l => downloading(l.pull_state))) {
    pollTimer = setTimeout(loadLocal, 3000) // 非终态 3s 轮询
  }
}
watchRemoteFilter()
function watchRemoteFilter() {
  // remoteFilter/remoteArch 变更即重新拉列表（在 onMounted 前注册）
  refWatchInstalled = true
}
let refWatchInstalled = false

async function createSource() {
  creating.value = true; srcErr.value = ''
  try {
    const body = {
      name: srcForm.value.name, kind: srcForm.value.kind,
      base_url: srcForm.value.base_url,
      egress_bytes_limit: Number(srcForm.value.egress_bytes_limit) || 17179869184,
      priority: srcForm.value.priority || 100,
      domain_allowlist: (srcForm.value.domainsText || '').split(',').map(s => s.trim()).filter(Boolean),
    }
    await api.post('/api/v1/image-sources', body)
    toastOk(`镜像源「${body.name}」已添加`)
    srcForm.value = { name: '', kind: 'custom', base_url: '', egress_bytes_limit: 17179869184, priority: 100, domainsText: '' }
    await loadSources()
  } catch (e) { srcErr.value = errText(e, '添加失败'); toastErr(srcErr.value) } finally { creating.value = false }
}

async function sync(s) {
  srcErr.value = ''
  try {
    const { task_id } = await api.post(`/api/v1/image-sources/${s.id}/sync`)
    syncingId.value = s.id
    toastOk(`「${s.name}」同步任务已提交`)
    pollTask(task_id).then(t => {
      syncingId.value = ''
      if (t.state === 'failed') {
        srcErr.value = `同步任务失败：${errText({ code: t.error_code, message: t.error_code }, '任务失败')}`
        toastErr(srcErr.value)
      } else {
        toastOk(`「${s.name}」同步完成`)
      }
      loadSources(); loadRemote()
    })
  } catch (e) { srcErr.value = errText(e, '同步提交失败'); toastErr(srcErr.value); syncingId.value = '' }
}

async function toggle(s) {
  srcErr.value = ''
  try {
    await api.put(`/api/v1/image-sources/${s.id}`, { state: s.state === 'active' ? 'disabled' : 'active' })
    toastOk(`「${s.name}」已${s.state === 'active' ? '禁用' : '启用'}`)
    await loadSources()
  } catch (e) { srcErr.value = errText(e, '操作失败'); toastErr(srcErr.value) }
}

async function del(s) {
  const go = await confirmDialog({
    title: '禁用并删除该镜像源？',
    body: `「${s.name}」为软禁用（soft disable）：保留已同步的远端元数据与缓存、保留审计记录；仅从拉取候选列表移除，可重新添加恢复。`,
    danger: true, okText: '禁用',
  })
  if (!go) return
  try { await api.del(`/api/v1/image-sources/${s.id}`); toastOk(`「${s.name}」已禁用`); await loadSources() }
  catch (e) { srcErr.value = errText(e, '操作失败'); toastErr(srcErr.value) }
}

async function pullSelected() {
  pulling.value = true; srcErr.value = ''
  const names = selectedRemote.value.map(id => {
    const r = remoteImages.value.find(x => x.id === id)
    return r ? r.name : id.slice(0, 8)
  })
  const go = await confirmDialog({
    title: '按需拉取镜像到本地池？',
    body: `将下载 ${names.length} 个镜像${pullOs.value === 'linux' ? '（linux：下载 → SHA-256 传输校验 → 转换 qcow2 → Cloud-Init 注入）' : '（windows：virtio 驱动路径，耗时更长）'}：\n${names.join('、')}\n\n进度在下方本地镜像库与「任务」页可见；每个镜像需数分钟。`,
    okText: '开始拉取',
  })
  if (!go) { pulling.value = false; return }
  try {
    for (const id of selectedRemote.value) {
      const { task_id } = await api.post('/api/v1/local-images/pull',
        { remote_image_id: id, os_type: pullOs.value, platform: false })
      pollTask(task_id).then(t => {
        loadLocal()
        if (t.state === 'succeeded') toastOk('镜像拉取注入完成，可用于创建 VM')
        else if (t.state === 'failed') toastErr('镜像拉取失败：' + errText({ code: t.error_code, message: t.error_code }, '任务失败'))
      }) // 终态刷新（并行轮询各自收敛）
    }
    selectedRemote.value = []
    await loadLocal()
  } catch (e) { srcErr.value = errText(e, '拉取提交失败'); toastErr(srcErr.value) } finally { pulling.value = false }
}

// remoteFilter / remoteArch 联动重拉
import { watch } from 'vue'
watch([remoteFilter, remoteArch], () => { loadRemote() })

onMounted(async () => {
  await Promise.all([loadSources(), loadRemote(), loadLocal()])
})
onUnmounted(() => clearTimeout(pollTimer))
</script>
