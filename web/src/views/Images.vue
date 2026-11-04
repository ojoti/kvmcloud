<template>
  <h1>镜像市场</h1>
  <div class="banner warn" style="margin-bottom:16px;">
    <b>温馨提示：</b>本平台自带的系统镜像均来自
    <b>各大高校/云厂商的公开镜像站或官方发布站</b>（如阿里云、清华大学等），
    镜像文件由这些第三方网站提供和维护，<b>与本平台无关</b>。我们已内置官方校验值，
    下载完成后会自动比对，确保文件完整无损坏。
  </div>

  <!-- ==================== 三步上手 ==================== -->
  <div class="card" style="max-width:920px;margin-bottom:20px;">
    <div class="label" style="margin-bottom:8px;">如何用镜像装一台新服务器？只需 3 步：</div>
    <div class="form-row" style="gap:6px;align-items:center;margin:0;">
      <span class="tag info">① 选择镜像源</span>
      <span class="muted">→</span>
      <span class="tag info">② 同步并挑选系统</span>
      <span class="muted">→</span>
      <span class="tag info">③ 拉取到本地</span>
    </div>
    <p class="muted" style="margin:10px 0 0;">
      完成后，在「虚拟机」页面创建新机器时就能选用这个系统了。整个过程平台自动下载和校验，您只需点几下按钮。
    </p>
  </div>

  <p class="muted" style="margin-bottom:16px;">
    打个比方：<b>镜像</b>就是操作系统的"安装光盘"，<b>镜像源</b>就是存放这些"光盘"的"仓库"。
    我们从仓库把需要的系统取回本地，才能用它来创建虚拟机。
  </p>

  <!-- ==================== 镜像源 ==================== -->
  <h2>第一步：镜像源（系统安装盘的"下载仓库"）</h2>
  <div class="card" style="max-width:920px;">
    <div class="label">添加自己的镜像仓库（一般用不到；平台已内置常用国内源，直接点右侧表格里的「同步」即可）</div>
    <div class="form-row">
      <input v-model="srcForm.name" placeholder="仓库名称，如 my-mirror" style="width:170px" />
      <select v-model="srcForm.kind" style="width:150px" title="国内源=国内服务器，速度快；海外源=国外服务器；自定义=其他网站">
        <option value="domestic">国内源（推荐）</option>
        <option value="overseas">海外源</option>
        <option value="custom">自定义源</option>
      </select>
      <input v-model="srcForm.base_url" placeholder="仓库网址 https://mirror.example.com/path/" style="min-width:260px" />
      <input v-model="srcForm.egress_bytes_limit" type="number" min="1" placeholder="单个文件最大（字节）" style="width:170px" title="防止误下载超大文件，一般保持默认即可" />
      <input v-model.number="srcForm.priority" type="number" min="0" max="1000" placeholder="优先级（数字越小越优先）" style="width:120px" title="数字越小，越优先使用" />
      <button class="btn" :disabled="creating" @click="createSource">{{ creating ? '添加中…' : '添加' }}</button>
    </div>
    <div class="form-row" v-if="srcForm.kind === 'custom'">
      <input v-model="srcForm.domainsText" placeholder="允许下载的网站域名（安全保护），逗号分隔，如 mirrors.example.com" style="min-width:420px" />
    </div>
    <div class="form-row">
      <input v-model="srcForm.description" placeholder="备注说明（可选）" style="min-width:460px" />
    </div>
    <p class="err" v-if="srcErr">{{ srcErr }}</p>
  </div>

  <table v-if="sources.length" style="margin-top:16px;">
    <thead><tr><th>仓库名称</th><th>类型</th><th>优先级</th><th>状态</th><th>最近同步</th><th>操作</th></tr></thead>
    <tbody>
      <tr v-for="s in sources" :key="s.id">
        <td>
          <span class="tag gray" title="来自第三方公开网站，与本平台无关">第三方</span> {{ s.name }}
          <div class="muted" style="max-width:420px;white-space:normal;margin-top:2px;" v-if="s.description">{{ s.description }}</div>
        </td>
        <td><span class="tag" :class="kindClass(s.kind)">{{ kindLabel(s.kind) }}</span></td>
        <td class="mono">{{ s.priority }}</td>
        <td><span class="tag" :class="s.state === 'active' ? 'ok' : 'gray'">{{ s.state === 'active' ? '启用中' : '已停用' }}</span></td>
        <td class="muted">{{ s.last_synced_at ? fmtTime(s.last_synced_at) : '从未同步' }}</td>
        <td>
          <button class="btn ghost" :disabled="syncingId === s.id" @click="sync(s)">
            {{ syncingId === s.id ? '同步中…' : '同步' }}
          </button>
          <button class="btn ghost" @click="toggle(s)">{{ s.state === 'active' ? '停用' : '启用' }}</button>
          <button class="btn ghost" @click="del(s)">删除</button>
        </td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">
    暂无镜像仓库。新装平台会自动内置常用国内源（阿里云、清华、中科大等），如果没有，点上方「添加」即可。
  </p>

  <!-- ==================== 远端镜像 ==================== -->
  <h2>第二步：选择要用的系统（仓库里的"安装盘"清单）</h2>
  <p class="muted" style="margin-top:-6px;">先点上方某个仓库的「同步」，这里就会列出该仓库提供哪些系统。勾选想要的，再点「拉取选中」下载到本地。</p>
  <div class="form-row">
    <select v-model="remoteFilter" style="width:220px">
      <option value="">全部仓库</option>
      <option v-for="s in sources" :key="s.id" :value="s.id">{{ s.name }}</option>
    </select>
    <select v-model="remoteArch" style="width:160px" title="普通服务器选 x86_64；ARM 服务器选 aarch64，不确定就用 x86_64">
      <option value="">全部架构</option>
      <option value="x86_64">x86_64（普通服务器）</option>
      <option value="aarch64">aarch64（ARM 服务器）</option>
    </select>
    <select v-model="pullOs" style="width:170px" title="装 Linux 系统选 linux；装 Windows 选 windows">
      <option value="linux">系统类型：Linux</option>
      <option value="windows">系统类型：Windows</option>
    </select>
    <button class="btn" :disabled="!selectedRemote.length || pulling" @click="pullSelected">
      {{ pulling ? '下载中…' : '下载选中（' + selectedRemote.length + ' 个）' }}
    </button>
  </div>
  <table v-if="remoteImages.length">
    <thead><tr><th style="width:32px;"></th><th>系统名称</th><th>版本</th><th>架构</th><th>格式</th><th>大小</th><th>校验值（SHA-256）</th></tr></thead>
    <tbody>
      <tr v-for="r in remoteImages" :key="r.id">
        <td><input type="checkbox" :value="r.id" v-model="selectedRemote" /></td>
        <td>{{ r.name }}</td>
        <td class="mono">{{ r.version }}</td>
        <td class="mono">{{ r.arch }}</td>
        <td><span class="tag gray">{{ fmtFormat(r.format) }}</span></td>
        <td class="mono">{{ r.size_bytes ? fmtBytes(r.size_bytes) : '未知' }}</td>
        <td class="mono muted">{{ r.sha256 ? r.sha256.slice(0, 16) + '…' : '源未提供（拉取时平台仍会做传输校验）' }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">列表是空的：请先到上方第一步，点某个仓库的「同步」按钮。</p>

  <!-- ==================== 本地镜像 ==================== -->
  <h2>第三步：本地镜像库（已下载好、可直接开机的系统）</h2>
  <table v-if="localImages.length">
    <thead><tr><th>系统名称</th><th>类型</th><th>进度</th><th>大小</th><th>错误</th><th>更新时间</th></tr></thead>
    <tbody>
      <tr v-for="l in localImages" :key="l.id">
        <td>{{ l.name }}</td>
        <td>{{ l.os_type === 'windows' ? 'Windows' : 'Linux' }}</td>
        <td>
          <span class="tag" :class="pullStateClass(l.pull_state)">{{ pullStateLabel(l.pull_state) }}</span>
          <span class="muted" v-if="downloading(l.pull_state)">（页面每 3 秒自动刷新）</span>
        </td>
        <td class="mono">{{ l.size_bytes ? fmtBytes(l.size_bytes) : '—' }}</td>
        <td class="mono muted">{{ l.error_code || '—' }}</td>
        <td class="muted">{{ fmtTime(l.updated_at || l.created_at) }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">
    还没有下载任何系统。到第二步勾选需要的系统，点「下载选中」即可（如 Ubuntu 约 1~2 GB，需要几分钟，请耐心等待）。
    下载完成后，就可以在「虚拟机」页面用它创建新机器了。
  </p>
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
// 英文枚举 → 中文标签（小白可读；值本身仍按接口原样提交）
const kindLabel = (k) => ({ domestic: '国内源', overseas: '海外源', custom: '自定义源' }[k] || k)
const pullStateLabel = (s) => ({
  pending: '排队中', downloading: '下载中', verifying: '校验中',
  converting: '格式转换中', injecting: '初始化中', available: '可用',
  failed: '失败', retired: '已下架',
}[s] || s)
const fmtFormat = (f) => ({ iso: 'ISO 安装盘', qcow2: '虚拟磁盘', raw: '虚拟磁盘', vhd: '虚拟磁盘' }[f] || f)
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
    toastOk(`镜像仓库「${body.name}」已添加`)
    srcForm.value = { name: '', kind: 'custom', base_url: '', egress_bytes_limit: 17179869184, priority: 100, domainsText: '' }
    await loadSources()
  } catch (e) { srcErr.value = errText(e, '添加失败'); toastErr(srcErr.value) } finally { creating.value = false }
}

async function sync(s) {
  srcErr.value = ''
  try {
    const { task_id } = await api.post(`/api/v1/image-sources/${s.id}/sync`)
    syncingId.value = s.id
    toastOk(`「${s.name}」同步已开始，请稍候…`)
    pollTask(task_id).then(t => {
      syncingId.value = ''
      if (t.state === 'failed') {
        srcErr.value = `同步失败：${errText({ code: t.error_code, message: t.error_code }, '任务失败')}`
        toastErr(srcErr.value)
      } else {
        toastOk(`「${s.name}」同步完成！下方第二步已列出可用的系统`)
      }
      loadSources(); loadRemote()
    })
  } catch (e) { srcErr.value = errText(e, '同步提交失败'); toastErr(srcErr.value); syncingId.value = '' }
}

async function toggle(s) {
  srcErr.value = ''
  try {
    await api.put(`/api/v1/image-sources/${s.id}`, { state: s.state === 'active' ? 'disabled' : 'active' })
    toastOk(`「${s.name}」已${s.state === 'active' ? '停用' : '启用'}`)
    await loadSources()
  } catch (e) { srcErr.value = errText(e, '操作失败'); toastErr(srcErr.value) }
}

async function del(s) {
  const go = await confirmDialog({
    title: '删除该镜像仓库？',
    body: `「${s.name}」删除后：已有的记录会保留，但不再从它下载系统；之后重新添加即可恢复使用。`,
    danger: true, okText: '删除',
  })
  if (!go) return
  try { await api.del(`/api/v1/image-sources/${s.id}`); toastOk(`「${s.name}」已删除`); await loadSources() }
  catch (e) { srcErr.value = errText(e, '操作失败'); toastErr(srcErr.value) }
}

async function pullSelected() {
  pulling.value = true; srcErr.value = ''
  const names = selectedRemote.value.map(id => {
    const r = remoteImages.value.find(x => x.id === id)
    return r ? r.name : id.slice(0, 8)
  })
  const go = await confirmDialog({
    title: '开始下载选中的系统？',
    body: `准备下载 ${names.length} 个系统：\n${names.join('、')}\n\n平台会自动完成：下载 → 完整性校验 → 格式转换${pullOs.value === 'windows' ? '（Windows 安装驱动注入，耗时更久）' : ''}。\n每个系统约需几分钟，期间本页面每 3 秒自动刷新进度，也可到「任务」页查看。`,
    okText: '开始下载',
  })
  if (!go) { pulling.value = false; return }
  try {
    for (const id of selectedRemote.value) {
      const { task_id } = await api.post('/api/v1/local-images/pull',
        { remote_image_id: id, os_type: pullOs.value, platform: false })
      pollTask(task_id).then(t => {
        loadLocal()
        if (t.state === 'succeeded') toastOk('下载完成！现在可以在「虚拟机」页面创建新机器了')
        else if (t.state === 'failed') toastErr('下载失败：' + errText({ code: t.error_code, message: t.error_code }, '任务失败'))
      }) // 终态刷新（并行轮询各自收敛）
    }
    selectedRemote.value = []
    await loadLocal()
  } catch (e) { srcErr.value = errText(e, '下载提交失败'); toastErr(srcErr.value) } finally { pulling.value = false }
}

// remoteFilter / remoteArch 联动重拉
import { watch } from 'vue'
watch([remoteFilter, remoteArch], () => { loadRemote() })

onMounted(async () => {
  await Promise.all([loadSources(), loadRemote(), loadLocal()])
})
onUnmounted(() => clearTimeout(pollTimer))
</script>
