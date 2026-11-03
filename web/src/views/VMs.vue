<template>
  <h1>虚拟机</h1>

  <!-- ==================== 创建 VM ==================== -->
  <div class="card" style="max-width:980px;">
    <div class="label">创建 VM（四维超开事务：配额/池/节点原子校验扣减；异步任务交付）</div>
    <div class="form-row">
      <input v-model="form.name" placeholder="名称 如 web-01" style="width:140px" />
      <input v-model.number="form.vcpus" type="number" min="1" max="4096" placeholder="vCPU" style="width:80px" />
      <input v-model.number="form.memory_mib" type="number" min="128" placeholder="内存 MiB" style="width:110px" />
      <input v-model.number="form.root_disk_gib" type="number" min="1" placeholder="根盘 GiB" style="width:110px" />
      <input v-model.number="form.bandwidth.min_kbps" type="number" min="0" placeholder="保障 Kbps" style="width:110px" />
      <input v-model.number="form.bandwidth.max_kbps" type="number" min="1" placeholder="上限 Kbps" style="width:110px" />
      <input v-model.number="form.bandwidth.priority" type="number" min="0" max="100" placeholder="优先级" style="width:90px" title=">50 需抢占优待授权" />
    </div>
    <div class="form-row">
      <label style="font-size:13px;display:flex;align-items:center;gap:6px;">
        <input type="radio" value="local" v-model="imageMode" /> 本地已有镜像
      </label>
      <select v-model="form.image_id" :disabled="imageMode !== 'local'" style="min-width:260px">
        <option value="">选择本地镜像（available）</option>
        <option v-for="l in localImages" :key="l.id" :value="l.id">{{ l.name }}（{{ fmtBytes(l.size_bytes || 0) }}）</option>
      </select>
      <label style="font-size:13px;display:flex;align-items:center;gap:6px;">
        <input type="radio" value="remote" v-model="imageMode" /> 远端按需拉取
      </label>
      <select v-model="form.image_source_name" :disabled="imageMode !== 'remote'" style="min-width:260px">
        <option value="">选择远端镜像</option>
        <option v-for="r in remoteImages" :key="r.id" :value="r.name">{{ r.name }}（{{ r.version }} · {{ r.arch }}）</option>
      </select>
      <select v-model="form.image_os_type" :disabled="imageMode !== 'remote'" style="width:120px">
        <option value="linux">OS: linux</option>
        <option value="windows">OS: windows</option>
      </select>
    </div>
    <div class="form-row">
      <input v-model="form.network_id" placeholder="网络 ID" style="width:300px"
        title="默认为安装器种子的平台网络" />
      <button class="btn" :disabled="creating" @click="create">{{ creating ? '创建中…' : '创建' }}</button>
      <span class="muted">幂等键自动携带；重复提交安全。</span>
    </div>
    <div class="banner warn" v-if="imageMode === 'remote' && form.image_source_name"
      style="margin:8px 0;padding:8px 12px;">
      该镜像本地不存在时将<b>异步拉取</b>（下载 → SHA-256 校验 → 转换 → 注入），请求立即返回任务 ID，
      虚拟机会在镜像就绪后自动创建。可在「镜像市场」或「任务」页跟踪进度。
    </div>
    <p class="err" v-if="err">{{ err }}</p>
    <div v-if="activeTask" style="margin-top:8px;">
      <div class="label">任务 {{ short(activeTask.id) }} · {{ activeTask.kind }} · {{ stateZh(activeTask.state) }}</div>
      <div class="progress" style="max-width:420px;"><i :style="{ width: (activeTask.progress || 5) + '%' }"></i></div>
      <p class="err" v-if="activeTask.state === 'failed'">失败：{{ failText(activeTask.error_code) }}<span class="mono" style="margin-left:8px;">{{ short(activeTask.id) }}</span></p>
      <p class="muted succeeded-hint" v-if="activeTask.state === 'succeeded'">创建完成，已刷新列表。</p>
    </div>
  </div>

  <!-- ==================== 列表筛选条 ==================== -->
  <h2>实例列表</h2>
  <div class="filter-bar">
    <input v-model="q" placeholder="搜索名称 / IP / ID" style="width:200px" />
    <select v-model="stateFilter" style="width:120px">
      <option value="">全部状态</option>
      <option v-for="s in allStates" :key="s" :value="s">{{ stateZh(s) }}</option>
      <option value="__recycled">回收站</option>
    </select>
    <span class="muted">共 {{ filtered.length }} 台</span>
    <button class="btn ghost" style="margin-left:auto;padding:3px 10px;" @click="load" title="立即刷新">刷新</button>
  </div>

  <table v-if="paged.length">
    <thead><tr>
      <th>名称</th><th>规格</th><th>IP</th><th>节点</th><th>镜像</th><th>状态</th><th>创建时间</th><th>操作</th>
    </tr></thead>
    <tbody>
      <tr v-for="v in paged" :key="v.id">
        <td>{{ v.name }} <span class="mono muted">{{ short(v.id) }}</span></td>
        <td class="mono">{{ v.vcpus }}c / {{ mibToGib(v.memory_mib) }}GiB / {{ v.root_disk_gib }}GiB</td>
        <td class="mono">{{ v.private_ipv4 || '—' }}</td>
        <td class="mono muted">{{ short(v.node_id) }}</td>
        <td class="mono muted">{{ v.image_source_name || '—' }}</td>
        <td><span class="tag" :class="stateClass(v.state)">{{ stateZh(v.state) }}</span>
          <span v-if="v.deleted_at" class="tag bad" :title="'删除于 ' + fmtTime(v.deleted_at)">回收站 {{ recycleLeft(v) }}</span>
        </td>
        <td class="muted">{{ fmtTime(v.created_at) }}</td>
        <td style="white-space:nowrap;">
          <template v-if="v.capabilities">
            <template v-if="v.capabilities.power">
              <button v-if="v.state === 'stopped'" class="btn ghost" @click="power(v, 'start')">开机</button>
              <button v-if="v.state === 'running'" class="btn ghost" @click="power(v, 'stop')">关机</button>
              <button v-if="v.state === 'running'" class="btn ghost" @click="power(v, 'reboot')">重启</button>
            </template>
            <button v-if="v.capabilities.reset_password" class="btn ghost" @click="resetPwd(v)">重置密码</button>
            <button v-if="v.capabilities.reinstall" class="btn ghost" @click="openReinstall(v)">重装</button>
            <button v-if="v.capabilities.resize" class="btn ghost" @click="openResize(v)">变配</button>
            <button v-if="v.capabilities.migrate" class="btn ghost" @click="openMigrate(v)">迁移</button>
            <button v-if="v.capabilities.bandwidth" class="btn ghost" @click="openBandwidth(v)">带宽</button>
            <button v-if="v.capabilities.restore" class="btn ghost" @click="restore(v)">恢复</button>
            <button v-if="v.capabilities.delete" class="btn ghost" @click="del(v)">删除</button>
          </template>
        </td>
      </tr>
    </tbody>
  </table>
  <p v-else-if="loadFailed" class="err">列表加载失败，请检查控制面可达后点击「刷新」重试。</p>
  <p v-else class="muted">暂无匹配实例。上方表单创建（202 异步交付）。</p>
  <div class="pager" v-if="filtered.length > PAGE">
    <button class="btn ghost" :disabled="page === 0" @click="page--">上一页</button>
    <span class="muted">第 {{ page + 1 }} / {{ Math.ceil(filtered.length / PAGE) }} 页</span>
    <button class="btn ghost" :disabled="(page + 1) * PAGE >= filtered.length" @click="page++">下一页</button>
  </div>

  <!-- ==================== 操作面板 ==================== -->
  <div v-if="op" class="card" style="margin-top:20px; max-width:640px;">
    <div class="label">{{ opTitle }} — {{ op.vm.name }}</div>

    <div class="form-row" v-if="op.kind === 'resize'">
      <input v-model.number="op.form.vcpus" type="number" min="1" placeholder="vCPU" style="width:90px" />
      <input v-model.number="op.form.memory_mib" type="number" min="128" placeholder="内存 MiB" style="width:120px" />
      <input v-model.number="op.form.root_disk_gib" type="number" min="1" placeholder="根盘 GiB（只增不减）" style="width:150px" />
      <span class="muted">已回填当前规格；只改需要变的那一项即可。</span>
    </div>

    <div class="form-row" v-if="op.kind === 'migrate'">
      <input v-model="op.form.target_node_id" placeholder="目标节点 ID（留空自动调度）" style="width:300px" />
    </div>

    <div class="form-row" v-if="op.kind === 'bandwidth'">
      <input v-model.number="op.form.min_kbps" type="number" min="0" placeholder="保障 Kbps" style="width:120px" />
      <input v-model.number="op.form.max_kbps" type="number" min="1" placeholder="上限 Kbps" style="width:120px" />
      <input v-model.number="op.form.priority" type="number" min="0" max="100" placeholder="优先级" style="width:100px" />
      <span class="muted">已回填当前带宽。</span>
    </div>

    <div class="form-row" v-if="op.kind === 'reinstall'">
      <select v-model="op.form.image_id" style="min-width:280px">
        <option value="">选择本地镜像（available）</option>
        <option v-for="l in localImages" :key="l.id" :value="l.id">{{ l.name }}</option>
      </select>
      <span class="warn-text">重装保留 IP 与账本；系统盘将被新镜像<b>完全覆盖</b>（数据不可恢复）。</span>
    </div>

    <div class="form-row">
      <button class="btn" :class="{ ok: false }" :disabled="busy" @click="submit">{{ busy ? '提交中…' : '提交' }}</button>
      <button class="btn ghost" @click="op = null">取消</button>
    </div>
    <p class="err" v-if="opErr">{{ opErr }}</p>
    <div v-if="opTask" style="margin-top:6px;">
      <div class="label">任务 {{ short(opTask.id) }} · {{ opTask.kind }} · {{ stateZh(opTask.state) }}</div>
      <div class="progress" style="max-width:380px;"><i :style="{ width: (opTask.progress || 5) + '%' }"></i></div>
      <p class="err" v-if="opTask.state === 'failed'">失败：{{ failText(opTask.error_code) }}<span class="mono" style="margin-left:8px;">{{ short(opTask.id) }}</span></p>
    </div>
    <p class="muted" v-if="op.kind === 'resize'">变配由 Agent 热插拔执行；根盘缩不支持。失败自动回退账本。</p>
    <p class="muted" v-if="op.kind === 'migrate'">迁移为状态机任务；源节点账本即时释放，失败自动回滚。</p>
    <p class="muted" v-if="op.kind === 'reinstall'">重装任务仅在 stopped 态可提交。</p>
  </div>

  <!-- 重置密码：一次性展示 -->
  <div v-if="newPassword" class="card" style="margin-top:20px; max-width:560px; border-color: var(--warn);">
    <div class="label">新密码（仅本次展示，请立即保存）— {{ newPassword.name }}</div>
    <div class="form-row" style="align-items:center;">
      <span class="mono" style="font-size:15px;">{{ newPassword.password }}</span>
      <button class="btn ghost" @click="copyNewPassword">复制</button>
    </div>
    <p class="muted">注入完成前旧密码仍有效；任务完成后以新密码登录。</p>
  </div>

  <!-- ==================== 经典模式数据（public schema，只读） ==================== -->
  <details class="folding">
    <summary>经典模式数据（旧版 public schema，只读保留）</summary>
    <table v-if="legacyVms.length">
      <thead><tr><th>名称</th><th>规格</th><th>节点</th><th>状态</th><th>创建时间</th></tr></thead>
      <tbody>
        <tr v-for="v in legacyVms" :key="v.id">
          <td>{{ v.name }}</td>
          <td class="mono">{{ v.vcpus }}c / {{ mibToGib(v.mem_mb) }}GiB / {{ v.disk_gb }}GiB</td>
          <td class="mono muted">{{ short(v.node_id) }}</td>
          <td><span class="tag" :class="v.status === 'running' ? 'ok' : v.status === 'error' ? 'bad' : 'gray'">{{ v.status }}</span></td>
          <td class="muted">{{ fmtTime(v.created_at) }}</td>
        </tr>
      </tbody>
    </table>
    <p v-else class="muted">无经典模式数据。</p>
  </details>
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { api, pollTask, fmtBytes, short, copyText, DEFAULT_NETWORK_ID } from '../api.js'
import {
  toastOk, toastErr, confirmDialog, errText,
  vmStateZh as stateZh, vmStateClass as stateClass, mibToGib, fmtTime,
} from '../ui.js'

const vms = ref([]), localImages = ref([]), remoteImages = ref([]), legacyVms = ref([])
const imageMode = ref('local')
const creating = ref(false), busy = ref(false)
const err = ref(''), opErr = ref('')
const activeTask = ref(null)
const op = ref(null)
const opTask = ref(null)
const newPassword = ref(null)
const loadFailed = ref(false)
const q = ref(''), stateFilter = ref(''), page = ref(0)
const PAGE = 20
const form = ref({
  name: '', vcpus: 2, memory_mib: 2048, root_disk_gib: 40,
  bandwidth: { min_kbps: 0, max_kbps: 10000, priority: 50 },
  image_id: '', image_source_name: '', image_os_type: 'linux',
  network_id: DEFAULT_NETWORK_ID,
})

// ---- 失败原因翻译 + request_id 引导 ----
const failText = (c) => errText({ code: c, message: c }, '任务失败')

const allStates = computed(() => {
  const s = new Set(vms.value.map(v => v.state).filter(Boolean))
  return [...s].sort()
})

const filtered = computed(() => {
  let list = vms.value
  if (stateFilter.value === '__recycled') list = list.filter(v => v.deleted_at)
  else if (stateFilter.value) list = list.filter(v => v.state === stateFilter.value)
  const kw = q.value.trim().toLowerCase()
  if (kw) list = list.filter(v =>
    (v.name || '').toLowerCase().includes(kw) ||
    (v.private_ipv4 || '').includes(kw) ||
    (v.id || '').toLowerCase().includes(kw))
  return list
})
const paged = computed(() => filtered.value.slice(page.value * PAGE, (page.value + 1) * PAGE))
watch([q, stateFilter], () => { page.value = 0 })

// 回收站剩余天数（7 天物理清理；deleted_at 为 7 天后时刻或删除时刻均兼容）
function recycleLeft(v) {
  if (!v.deleted_at) return ''
  const purge = new Date(v.purge_at || v.deleted_at)
  const base = isNaN(purge.getTime()) ? new Date(v.deleted_at).getTime() + 7 * 864e5 : purge.getTime()
  const days = Math.max(0, Math.ceil((base - Date.now()) / 864e5))
  return `${days}天`
}

// ---- 电源 / 重置密码 / 回收站恢复（capabilities 驱动） ----
async function power(v, action) {
  err.value = ''
  try {
    const resp = await api.post(`/api/v1/vms/${v.id}/actions/${action}`, {})
    toastOk(`${v.name} ${action === 'start' ? '开机' : action === 'stop' ? '关机' : '重启'}指令已下发`)
    pollTask(resp.task_id).then(() => { load(); toastOk(`${v.name} 电源操作完成`) })
      .catch((e) => toastErr(`${v.name} ${action} 失败：${errText(e, '任务失败')}`))
  } catch (e) {
    err.value = errText(e, '电源操作失败')
    toastErr(err.value)
  }
}
async function resetPwd(v) {
  const go = await confirmDialog({
    title: '重置 root 密码？', body: `虚拟机 ${v.name} 的 root 密码将重置为新密码（仅展示一次），操作不可撤销。`,
    danger: true, okText: '重置密码',
  })
  if (!go) return
  err.value = ''
  try {
    const resp = await api.post(`/api/v1/vms/${v.id}/reset-password`, {})
    newPassword.value = { name: v.name, password: resp.password }
    toastOk('密码已下发，正在注入实例')
    pollTask(resp.task_id).then(() => { load(); toastOk(`${v.name} 密码注入完成`) })
      .catch((e) => toastErr(`${v.name} 密码注入失败：${errText(e, '任务失败')}`))
  } catch (e) { err.value = errText(e, '重置密码失败'); toastErr(err.value) }
}
function copyNewPassword() { copyText(newPassword.value.password); toastOk('已复制到剪贴板') }
async function restore(v) {
  const go = await confirmDialog({
    title: '从回收站恢复？', body: `恢复 ${v.name} 到删除前状态（缺省停机，IP 尽量保留）。`,
    okText: '恢复',
  })
  if (!go) return
  err.value = ''
  try {
    const resp = await api.post(`/api/v1/vms/${v.id}/restore`, {})
    toastOk(`${v.name} 恢复任务已创建`)
    pollTask(resp.task_id).then(() => { load(); toastOk(`${v.name} 已恢复`) })
      .catch((e) => toastErr(`${v.name} 恢复失败：${errText(e, '任务失败')}`))
    await load()
  } catch (e) { err.value = errText(e, '恢复失败'); toastErr(err.value) }
}

async function load() {
  try {
    const [vs, li, ri, lv] = await Promise.all([
      api.list('/api/v1/vms'),
      api.list('/api/v1/local-images?state=available'),
      api.list('/api/v1/remote-images'),
      api.list('/api/v1/legacy/vms').catch(() => []),
    ])
    vms.value = vs; localImages.value = li; remoteImages.value = ri; legacyVms.value = lv
    loadFailed.value = false
  } catch (e) {
    loadFailed.value = true
  }
}

async function create() {
  creating.value = true; err.value = ''; activeTask.value = null
  try {
    const body = {
      name: form.value.name,
      network_id: form.value.network_id,
      vcpus: form.value.vcpus,
      memory_mib: form.value.memory_mib,
      root_disk_gib: form.value.root_disk_gib,
      bandwidth: { ...form.value.bandwidth },
    }
    if (imageMode.value === 'local') body.image_id = form.value.image_id
    else { body.image_source_name = form.value.image_source_name; body.image_os_type = form.value.image_os_type }
    const resp = await api.post('/api/v1/vms', body)
    form.value.name = ''
    if (resp && resp.task_id) {
      toastOk(resp.image_pull_required ? '镜像拉取 + 创建任务已提交，可在下方或任务页跟踪' : '创建任务已提交')
      pollTask(resp.task_id, (t) => { activeTask.value = t })
        .then((t) => {
          load()
          if (t && t.state === 'succeeded') toastOk('虚拟机创建完成')
          else if (t && t.state === 'failed') toastErr('虚拟机创建失败：' + failText(t.error_code))
        })
        .catch(() => {})
    }
  } catch (e) {
    err.value = errText(e, '创建失败')
    toastErr(err.value)
  } finally { creating.value = false }
}

function openResize(v) {
  op.value = { kind: 'resize', vm: v, form: { vcpus: v.vcpus, memory_mib: v.memory_mib, root_disk_gib: v.root_disk_gib } }
  opErr.value = ''; opTask.value = null
}
function openMigrate(v) {
  op.value = { kind: 'migrate', vm: v, form: { target_node_id: '' } }
  opErr.value = ''; opTask.value = null
}
function openBandwidth(v) {
  const bw = v.bandwidth || {}
  // 回填当前值，避免"只想改一项却覆盖全部"。
  op.value = { kind: 'bandwidth', vm: v, form: {
    min_kbps: bw.min_kbps ?? 0, max_kbps: bw.max_kbps ?? 10000, priority: bw.priority ?? 50 } }
  opErr.value = ''; opTask.value = null
}
function openReinstall(v) {
  op.value = { kind: 'reinstall', vm: v, form: { image_id: '' } }
  opErr.value = ''; opTask.value = null
}
// 重装的二次确认在 submit 时弹出（danger 级）。

const opTitle = () => ({ resize: '在线变配', migrate: '热迁移', bandwidth: '端口带宽调整', reinstall: '重装系统' }[op.value.kind] || '')

async function submit() {
  if (op.value.kind === 'reinstall') {
    if (!op.value.form.image_id) { opErr.value = '请选择镜像'; return }
    const go = await confirmDialog({
      title: '确认重装系统？（数据全部丢失）',
      body: `${op.value.vm.name} 的系统盘将被镜像「${(localImages.value.find(i => i.id === op.value.form.image_id) || {}).name || op.value.form.image_id}」完全覆盖。\n所有系统盘数据不可恢复；重装期间实例停机；IP 与账本保留。`,
      danger: true, okText: '我知道风险，重装',
    })
    if (!go) return
  }
  busy.value = true; opErr.value = ''
  const vmId = op.value.vm.id
  try {
    let resp
    if (op.value.kind === 'resize') resp = await api.post(`/api/v1/vms/${vmId}/resize`, op.value.form)
    if (op.value.kind === 'migrate') {
      const body = {}
      if (op.value.form.target_node_id) body.target_node_id = op.value.form.target_node_id
      resp = await api.post(`/api/v1/vms/${vmId}/migrate`, body)
    }
    if (op.value.kind === 'bandwidth') resp = await api.put(`/api/v1/vms/${vmId}/bandwidth`, { bandwidth: op.value.form })
    if (op.value.kind === 'reinstall') resp = await api.post(`/api/v1/vms/${vmId}/reinstall`, { image_id: op.value.form.image_id })
    // 面板保持打开，跟随任务终态（失败时用户能直接看到原因，不再被甩到任务页找 error_code）。
    if (resp && resp.task_id) {
      opTask.value = resp
      pollTask(resp.task_id, (t) => { opTask.value = t })
        .then((t) => {
          load()
          if (t && t.state === 'succeeded') { toastOk(`「${opTitle()}」完成`); op.value = null; opTask.value = null }
          else if (t && t.state === 'failed') toastErr(`「${opTitle()}」任务失败：${failText(t.error_code)}`)
          else if (t && t.state === 'cancelled') toastErr(`「${opTitle()}」任务已取消`)
        })
        .catch((e) => toastErr(`${opTitle()}查询失败：${errText(e)}`))
    }
    await load()
  } catch (e) {
    opErr.value = errText(e, opTitle() + '提交失败')
    toastErr(opErr.value)
  } finally { busy.value = false }
}

async function del(v) {
  const go = await confirmDialog({
    title: '删除并移入回收站？',
    body: `${v.name} 将停止并移入回收站；回收站可恢复，保留 7 天后物理清理（数据彻底删除）。`,
    danger: true, okText: '删除到回收站',
  })
  if (!go) return
  try {
    const resp = await api.del(`/api/v1/vms/${v.id}`)
    toastOk(`${v.name} 删除任务已提交，已移入回收站`)
    if (resp && resp.task_id) pollTask(resp.task_id).then(() => load())
      .catch((e) => toastErr(`${v.name} 删除失败：${errText(e, '任务失败')}`))
    await load()
  } catch (e) {
    err.value = errText(e, '删除失败')
    toastErr(err.value)
  }
}

let timer = null
onMounted(() => {
  load()
  timer = setInterval(load, 5000)
})
onUnmounted(() => clearInterval(timer))
</script>
