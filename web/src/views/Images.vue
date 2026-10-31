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
      <button class="btn" :disabled="creating" @click="createSource">添加</button>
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
        <td class="muted">{{ s.last_synced_at ? new Date(s.last_synced_at).toLocaleString() : '从未' }}</td>
        <td>
          <button class="btn ghost" @click="sync(s)">同步</button>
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
      拉取选中（{{ selectedRemote.length }}）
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
  <p v-else class="muted">暂无远端镜像：先"同步"镜像源。</p>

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
          <span class="muted" v-if="downloading(l.pull_state)">…（轮询中）</span>
        </td>
        <td class="mono">{{ l.size_bytes ? fmtBytes(l.size_bytes) : '—' }}</td>
        <td class="mono muted">{{ l.error_code || '—' }}</td>
        <td class="muted">{{ new Date(l.updated_at || l.created_at).toLocaleString() }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无本地镜像。</p>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, pollTask, fmtBytes, short, copyText } from '../api.js'

const sources = ref([]), remoteImages = ref([]), localImages = ref([])
const selectedRemote = ref([])
const remoteFilter = ref(''), remoteArch = ref(''), pullOs = ref('linux')
const creating = ref(false), pulling = ref(false)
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
    srcForm.value = { name: '', kind: 'custom', base_url: '', egress_bytes_limit: 17179869184, priority: 100, domainsText: '' }
    await loadSources()
  } catch (e) { srcErr.value = e.message } finally { creating.value = false }
}

async function sync(s) {
  srcErr.value = ''
  try {
    const { task_id } = await api.post(`/api/v1/image-sources/${s.id}/sync`)
    pollTask(task_id).then(t => {
      if (t.state === 'failed') srcErr.value = `同步任务失败（${t.error_code || 'unknown'}）`
      loadSources(); loadRemote()
    })
  } catch (e) { srcErr.value = e.message }
}

async function toggle(s) {
  srcErr.value = ''
  try {
    await api.put(`/api/v1/image-sources/${s.id}`, { state: s.state === 'active' ? 'disabled' : 'active' })
    await loadSources()
  } catch (e) { srcErr.value = e.message }
}

async function del(s) {
  if (!confirm(`禁用镜像源 ${s.name}？（软禁用，保留同步缓存与审计）`)) return
  try { await api.del(`/api/v1/image-sources/${s.id}`); await loadSources() } catch (e) { srcErr.value = e.message }
}

async function pullSelected() {
  pulling.value = true; srcErr.value = ''
  try {
    for (const id of selectedRemote.value) {
      const { task_id } = await api.post('/api/v1/local-images/pull',
        { remote_image_id: id, os_type: pullOs.value, platform: false })
      pollTask(task_id).then(() => loadLocal()) // 终态刷新（并行轮询各自收敛）
    }
    selectedRemote.value = []
    await loadLocal()
  } catch (e) { srcErr.value = e.message } finally { pulling.value = false }
}

onMounted(async () => {
  await Promise.all([loadSources(), loadRemote(), loadLocal()])
})
onUnmounted(() => clearTimeout(pollTimer))
</script>
