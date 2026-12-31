<template>
  <h1>虚拟机</h1>

  <!-- ==================== 创建 VM ==================== -->
  <div class="card" style="max-width:980px;">
    <div class="label">创建虚拟机</div>
    <div class="form-row vm-spec">
      <label>实例名称<input v-model="form.name" placeholder="web-01" /></label>
      <label>vCPU 核数<input v-model.number="form.vcpus" type="number" min="1" max="4096" /></label>
      <label>内存 (MiB)<input v-model.number="form.memory_mib" type="number" min="128" /></label>
      <label>系统盘 (GiB)<input v-model.number="form.root_disk_gib" type="number" min="1" /></label>
      <label>保障带宽 (Kbps)<input v-model.number="form.bandwidth.min_kbps" type="number" min="0" /></label>
      <label>上限 (Kbps)<input v-model.number="form.bandwidth.max_kbps" type="number" min="1" /></label>
      <label>优先级<input v-model.number="form.bandwidth.priority" type="number" min="0" max="100" title="大于 50 需要平台授权" /></label>
    </div>
    <div class="form-row">
      <label style="font-size:13px;display:flex;align-items:center;gap:6px;">
        <input type="radio" value="local" v-model="imageMode" /> 本地已有镜像
      </label>
      <select v-model="form.image_id" :disabled="imageMode !== 'local'" class="image-select" aria-label="本地镜像">
        <option value="">选择本地镜像（已下载可用）</option>
        <option v-for="l in localImages" :key="l.id" :value="l.id">{{ l.name }}（{{ fmtBytes(l.size_bytes || 0) }} · {{ short(l.id) }}）</option>
      </select>
      <label style="font-size:13px;display:flex;align-items:center;gap:6px;">
        <input type="radio" value="remote" v-model="imageMode" /> 从远端下载（按需）
      </label>
      <select v-model="form.image_source_name" :disabled="imageMode !== 'remote'" class="image-select" aria-label="远端镜像">
        <option value="">选择远端镜像</option>
        <option v-for="r in remoteImages" :key="r.id" :value="r.name">{{ r.name }}（{{ r.version }} · {{ r.arch }}）</option>
      </select>
      <select v-model="form.image_os_type" :disabled="imageMode !== 'remote'" style="width:120px">
        <option value="linux">系统：Linux</option>
        <option value="windows">系统：Windows</option>
      </select>
    </div>
    <div class="form-row">
      <label class="network">网络 ID<input v-model="form.network_id" placeholder="网络 ID" /></label>
      <button class="btn" :disabled="creating" @click="create">{{ creating ? '创建中…' : '创建' }}</button>
    </div>
      <div class="banner warn" v-if="imageMode === 'remote' && form.image_source_name"
        style="margin:8px 0;padding:8px 12px;">
        该镜像本地还没有时会先<b>自动下载</b>（下载 → 校验 → 转换 → 注入），需要几分钟；创建请求先返回任务编号，
        虚拟机会在镜像就绪后自动开装。可在「镜像市场」或「任务」页看进度。
      </div>
    <p class="err" v-if="imageError">{{ imageError }} <button class="btn ghost" @click="loadCatalog">重试</button></p>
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
    <select v-model="stateFilter" aria-label="实例状态" style="width:120px">
      <option value="">全部状态</option>
      <option v-for="s in allStates" :key="s" :value="s">{{ stateZh(s) }}</option>
      <option value="__recycled">回收站</option>
    </select>
    <span v-if="!loading && !loadError" class="muted">共 {{ filtered.length }} 台</span>
    <button class="btn ghost" style="margin-left:auto;padding:3px 10px;" @click="refresh" title="立即刷新">刷新</button>
  </div>

  <p v-if="loading" class="muted">加载中…</p>
  <p v-else-if="loadError" class="err" role="alert">{{ loadError }} <button class="btn ghost" @click="load">重试</button></p>
  <table v-else-if="paged.length" class="vm-list">
    <thead><tr>
      <th>名称</th><th>规格</th><th>IP</th><th>节点</th><th>镜像</th><th>状态</th><th>{{ inRecycle ? '恢复截止时间' : '创建时间' }}</th><th>操作</th>
    </tr></thead>
    <tbody>
      <tr v-for="v in paged" :key="v.id" class="vm-row" @click="openDetail(v.id)">
        <td><button class="vm-name" @click.stop="openDetail(v.id)">{{ v.name }}</button> <span class="mono muted">{{ short(v.id) }}</span></td>
        <td class="mono">{{ v.vcpus }} 核 / {{ mibToGib(v.memory_mib) }} GiB / {{ v.root_disk_gib }} GiB</td>
        <td class="mono">{{ v.private_ipv4 || '—' }}</td>
        <td class="mono muted"><span class="compact-label">节点 </span>{{ short(v.node_id) }}</td>
        <td class="mono muted"><span class="compact-label">镜像 </span>{{ v.image_source_name || '—' }}</td>
        <td>
          <span v-if="inRecycle" class="tag" :class="canRestoreVM(v, now) ? 'warn' : 'gray'" :title="'删除于 ' + fmtTime(v.deleted_at)">{{ recycleLeft(v) }}</span>
          <span v-else class="tag" :class="stateClass(v.state)">{{ stateZh(v.state) }}</span>
        </td>
        <td class="muted"><span class="compact-label">{{ inRecycle ? '恢复截止' : '创建于' }} </span>{{ fmtTime(inRecycle ? v.purge_after : v.created_at) }}</td>
        <td @click.stop>
          <fieldset v-if="v.capabilities" class="vm-actions" :disabled="pending.has(v.id)" :aria-label="v.name + ' 操作'">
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
            <button v-if="v.state === 'deleted'" class="btn ghost" :disabled="!canRestoreVM(v, now)" @click="restore(v)">恢复</button>
            <button v-if="v.capabilities.delete" class="btn ghost" @click="del(v)">删除</button>
          </fieldset>
        </td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">{{ inRecycle && !q.trim() ? '回收站为空' : '暂无匹配实例' }}</p>
  <div class="pager" v-if="!loading && !loadError && filtered.length > PAGE">
    <button class="btn ghost" :disabled="page === 0" @click="page--">上一页</button>
    <span class="muted">第 {{ page + 1 }} / {{ Math.ceil(filtered.length / PAGE) }} 页</span>
    <button class="btn ghost" :disabled="(page + 1) * PAGE >= filtered.length" @click="page++">下一页</button>
  </div>

  <!-- ==================== 操作面板 ==================== -->
  <div v-if="op" class="card" style="margin-top:20px; max-width:640px;">
    <div class="label">{{ opTitle }} · {{ op.vm.name }}</div>

    <div class="form-row" v-if="op.kind === 'resize'">
      <input v-model.number="op.form.vcpus" type="number" min="1" placeholder="vCPU 核数" style="width:90px" />
      <input v-model.number="op.form.memory_mib" type="number" min="128" placeholder="内存（MiB）" style="width:120px" />
      <input v-model.number="op.form.root_disk_gib" type="number" min="1" placeholder="系统盘（GiB，只能扩不能缩）" style="width:170px" />
      <span class="muted">已填入当前规格，只改想调的那一项即可。</span>
    </div>

    <div class="form-row" v-if="op.kind === 'migrate'">
      <input v-model="op.form.target_node_id" placeholder="目标节点 ID（留空自动挑一台空闲的）" style="width:300px" />
    </div>

    <p class="muted" v-if="op.loading">正在读取带宽策略…</p>
    <div class="form-row" v-if="op.kind === 'bandwidth' && op.form">
      <input v-model.number="op.form.min_kbps" type="number" min="0" placeholder="保障 Kbps" style="width:120px" />
      <input v-model.number="op.form.max_kbps" type="number" min="1" placeholder="上限 Kbps" style="width:120px" />
      <input v-model.number="op.form.priority" type="number" min="0" max="100" placeholder="优先级" style="width:100px" />
      <span class="muted">已填入当前带宽，只改想调的那一项。</span>
    </div>

    <div class="form-row" v-if="op.kind === 'reinstall'">
      <template v-if="op.vm.state === 'stopped'">
        <select v-model="op.form.image_id" class="image-select" aria-label="重装镜像" :disabled="busy || !reinstallImages.length">
          <option value="">选择当前节点的镜像</option>
          <option v-for="l in reinstallImages" :key="l.id" :value="l.id">{{ l.name }}（{{ short(l.id) }}）</option>
        </select>
        <span class="warn-text">重装保留 IP 和套餐额度；系统盘将被新镜像<b>完全覆盖</b>（数据不可恢复）。</span>
        <span class="muted" v-if="!reinstallImages.length">当前节点没有可用的本地镜像。</span>
      </template>
      <template v-else>
        <span class="warn-text">重装仅允许在「已停止」状态下进行。</span>
        <button class="btn ghost" :disabled="busy" @click="power(op.vm, 'stop')">先关机</button>
        <span class="muted">关机完成后（列表状态变为「已停止」）再回到这里提交重装。</span>
      </template>
    </div>

    <div class="form-row">
      <button v-if="op.kind === 'bandwidth' && !op.form && !op.loading" class="btn" @click="openBandwidth(op.vm)">重试</button>
      <button v-else class="btn" :disabled="busy || !op.form || (op.kind === 'reinstall' && !reinstallImage)" @click="submit">{{ busy ? '执行中…' : '提交' }}</button>
      <button class="btn ghost" @click="op = null">取消</button>
    </div>
    <p class="err" v-if="opErr">{{ opErr }}</p>
    <div v-if="opTask" style="margin-top:6px;">
      <div class="label">任务 {{ short(opTask.id) }} · {{ taskKindZh(opTask.kind) }} · {{ stateZh(opTask.state) }}</div>
      <div class="progress" style="max-width:380px;"><i :style="{ width: (opTask.progress || 5) + '%' }"></i></div>
      <p class="err" v-if="opTask.state === 'failed'">失败：{{ failText(opTask.error_code) }}<span class="mono" style="margin-left:8px;">{{ short(opTask.id) }}</span></p>
    </div>
    <p class="muted" v-if="op.kind === 'resize'">CPU、内存与系统盘仅支持扩容。</p>
    <p class="muted" v-if="op.kind === 'reinstall'">重装仅允许在「已停止」状态下提交。</p>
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

  <!-- ==================== 旧版数据（兼容保留，只读） ==================== -->
  <details class="folding">
    <summary>旧版历史数据（只读保留，仅供参考）</summary>
    <table v-if="legacyVms.length">
      <thead><tr><th>名称</th><th>规格</th><th>节点</th><th>状态</th><th>创建时间</th></tr></thead>
      <tbody>
        <tr v-for="v in legacyVms" :key="v.id">
          <td>{{ v.name }}</td>
          <td class="mono">{{ v.vcpus }}核 / {{ mibToGib(v.mem_mb) }}GB / {{ v.disk_gb }}GB</td>
          <td class="mono muted">{{ short(v.node_id) }}</td>
          <td><span class="tag" :class="v.status === 'running' ? 'ok' : v.status === 'error' ? 'bad' : 'gray'">{{ v.status }}</span></td>
          <td class="muted">{{ fmtTime(v.created_at) }}</td>
        </tr>
      </tbody>
    </table>
    <p v-else class="muted">无经典模式数据。</p>
  </details>

  <!-- 虚拟机详情抽屉：点击地图/列表中的 VM 打开，含电源/重装/删除等操作 -->
  <VMDetail v-if="detailId" :vm-id="detailId" :busy="pending.has(detailId)" :now="now"
            @close="closeDetail" @action="onDetailAction" />
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useRoute } from 'vue-router'
import { api, pollTask, fmtBytes, short, copyText, DEFAULT_NETWORK_ID } from '../api.js'
import VMDetail from '../components/VMDetail.vue'
import {
  toast, toastOk, toastErr, confirmDialog, errText, canRestoreVM,
  vmStateZh as stateZh, vmStateClass as stateClass, mibToGib, fmtTime, taskKindZh,
} from '../ui.js'

const vms = ref([]), localImages = ref([]), remoteImages = ref([]), legacyVms = ref([])
const imageMode = ref('local')
const creating = ref(false), pending = ref(new Set())
const err = ref(''), opErr = ref('')
const activeTask = ref(null)
const op = ref(null)
const busy = computed(() => !!op.value && pending.value.has(op.value.vm.id))
const reinstallImages = computed(() => {
  const node = op.value?.vm.node_id
  return node ? localImages.value.filter(i => i.node_id === node && i.pull_state === 'available' && i.size_bytes > 0) : []
})
const reinstallImage = computed(() => reinstallImages.value.find(i => i.id === op.value?.form?.image_id))
const opTask = ref(null)
const newPassword = ref(null)
const loading = ref(true), loadError = ref(''), imageError = ref('')
const detailId = ref('')     // 详情抽屉当前 VM
const route = useRoute()
let marketImage = typeof route.query.image_id === 'string' ? route.query.image_id : ''
const q = ref(''), stateFilter = ref(''), page = ref(0)
const inRecycle = computed(() => stateFilter.value === '__recycled')
const now = ref(Date.now())
const allStates = ref([])
const PAGE = 20
const form = ref({
  name: '', vcpus: 2, memory_mib: 2048, root_disk_gib: 40,
  bandwidth: { min_kbps: 0, max_kbps: 10000, priority: 50 },
  image_id: '', image_source_name: '', image_os_type: 'linux',
  network_id: DEFAULT_NETWORK_ID,
})

// ---- 失败原因翻译 + request_id 引导 ----
const failText = (c) => c ? errText({ code: c, message: c }, '任务失败') : '未返回错误原因'

const filtered = computed(() => {
  let list = vms.value
  if (!inRecycle.value && stateFilter.value) list = list.filter(v => v.state === stateFilter.value)
  const kw = q.value.trim().toLowerCase()
  if (kw) list = list.filter(v =>
    (v.name || '').toLowerCase().includes(kw) ||
    (v.private_ipv4 || '').includes(kw) ||
    (v.id || '').toLowerCase().includes(kw))
  return list
})
const paged = computed(() => filtered.value.slice(page.value * PAGE, (page.value + 1) * PAGE))
watch([q, stateFilter], () => { page.value = 0 })
watch(inRecycle, () => {
  vms.value = []
  loading.value = true
  load()
})
watch(() => filtered.value.length, n => {
  page.value = Math.min(page.value, Math.max(0, Math.ceil(n / PAGE) - 1))
})

function recycleLeft(v) {
  const ms = Date.parse(v.purge_after) - now.value
  if (!Number.isFinite(ms)) return '期限未知'
  if (ms <= 0) return '已到期'
  if (ms < 3600000) return `剩余 ${Math.ceil(ms / 60000)} 分钟`
  if (ms < 86400000) return `剩余 ${Math.ceil(ms / 3600000)} 小时`
  return `剩余 ${Math.ceil(ms / 86400000)} 天`
}

// pollTask 在失败、取消和结果未知时也会正常返回。
async function trackTask(id, title, onUpdate) {
  try {
    const t = await pollTask(id, task => onUpdate?.({ ...task, id }))
    if (t.state === 'succeeded') {
      toastOk(`${title}完成`)
      return true
    }
    const reason = t.state === 'failed' ? `失败：${failText(t.error_code)}` : stateZh(t.state)
    toastErr(`${title}${reason}（任务 ${short(id)}）`)
  } catch (e) {
    toastErr(`${title}任务查询失败：${errText(e)}（任务 ${short(id)}）`)
  } finally { load() }
  return false
}

async function runAction(v, label, request, onAccepted) {
  if (pending.value.has(v.id)) return
  pending.value.add(v.id)
  const title = `${v.name} ${label}`
  try {
    const resp = await request()
    if (detailId.value === v.id) closeDetail()
    load()
    if (!resp?.task_id) {
      toast(`${title}未创建新任务`)
      return
    }
    onAccepted?.(resp)
    toast(`${title}任务已提交`)
    await trackTask(resp.task_id, title)
  } catch (e) {
    toastErr(`${title}提交失败：${errText(e)}`)
    load()
  } finally { pending.value.delete(v.id) }
}

function power(v, action) {
  const label = { start: '开机', stop: '关机', reboot: '重启' }[action]
  return runAction(v, label, () => api.post(`/api/v1/vms/${v.id}/actions/${action}`, {}))
}
async function resetPwd(v) {
  const go = await confirmDialog({
    title: '重置 root 密码？', body: `虚拟机 ${v.name} 的 root 密码将重置为新密码（仅展示一次），操作不可撤销。`,
    danger: true, okText: '重置密码',
  })
  if (!go) return
  return runAction(v, '密码注入', () => api.post(`/api/v1/vms/${v.id}/reset-password`, {}), resp => {
    newPassword.value = { name: v.name, password: resp.password }
  })
}
function copyNewPassword() { copyText(newPassword.value.password); toastOk('已复制到剪贴板') }
async function restore(v) {
  const go = await confirmDialog({
    title: '从回收站恢复？', body: `恢复 ${v.name}。删除前运行的实例将自动开机，其他实例保持关机。`,
    okText: '恢复',
  })
  if (!go) return
  if (!canRestoreVM(v)) {
    toastErr('保留期已结束或实例状态已变化')
    return load()
  }
  return runAction(v, '恢复', () => api.post(`/api/v1/vms/${v.id}/restore`, {}))
}

function openDetail(id) { detailId.value = id }
function closeDetail() { detailId.value = '' }

// 详情抽屉的操作转发：复用现有动作实现（电源/重置密码/重装/删除），
// 完成后刷新列表（用户上下文由抽屉自己维护）。
async function onDetailAction({ vm: v, action }) {
  if (action === 'start' || action === 'stop' || action === 'reboot') {
    await power(v, action)
  } else if (action === 'reset-password') {
    await resetPwd(v)
  } else if (action === 'reinstall') {
    closeDetail()
    openReinstall(v)
  } else if (action === 'delete') {
    await del(v)
  } else if (action === 'restore') {
    await restore(v)
  }
}

let request = 0, catalogRequest = 0, timer, clock, disposed = false
async function load() {
  if (disposed) return
  clearTimeout(timer)
  const current = ++request
  try {
    const items = await api.list(inRecycle.value ? '/api/v1/vms?state=deleted' : '/api/v1/vms')
    if (current !== request) return
    vms.value = items
    if (!inRecycle.value) {
      allStates.value = [...new Set([...items.map(v => v.state), stateFilter.value].filter(Boolean))].sort()
    }
    loadError.value = ''
  } catch (e) {
    if (current === request) loadError.value = errText(e, '实例加载失败')
  } finally {
    if (current === request) {
      loading.value = false
      timer = setTimeout(load, 5000)
    }
  }
}

async function loadCatalog() {
  const current = ++catalogRequest
  const [local, remote, legacy] = await Promise.allSettled([
    api.list('/api/v1/local-images?state=available'),
    api.list('/api/v1/remote-images'),
    api.list('/api/v1/legacy/vms'),
  ])
  if (current !== catalogRequest) return
  if (local.status === 'fulfilled') {
    localImages.value = local.value
    if (marketImage && !form.value.image_id && imageMode.value === 'local') {
      const match = local.value.find(i => i.id === marketImage && i.pull_state === 'available' && i.node_id && i.size_bytes > 0)
      if (match) form.value.image_id = match.id
      else toastErr('所选镜像已不可用，请重新选择。')
    }
    marketImage = ''
  }
  if (remote.status === 'fulfilled') remoteImages.value = remote.value
  if (legacy.status === 'fulfilled') legacyVms.value = legacy.value
  imageError.value = local.status === 'rejected' || remote.status === 'rejected' ? '部分镜像目录加载失败' : ''
}
function refresh() { load(); loadCatalog() }

async function create() {
  if (creating.value) return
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
      toastOk(resp.image_pull_required ? '镜像开始下载 + 创建任务已提交，可在下方或任务页跟踪' : '创建任务已提交，正在后台执行')
      activeTask.value = { ...resp, id: resp.task_id }
      trackTask(resp.task_id, `${body.name} 创建`, t => {
        if (activeTask.value?.id === resp.task_id) activeTask.value = t
      })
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
async function openBandwidth(v) {
  // 列表接口不返回 bandwidth；必须单独取 GET /vms/{id}/bandwidth 的 desired，
  // 否则表单一律回填默认值（0/10000/50），保存即把现有策略覆盖掉。
  op.value = { kind: 'bandwidth', vm: v, form: null, loading: true }
  const current = op.value
  opErr.value = ''; opTask.value = null
  try {
    const d = await api.get(`/api/v1/vms/${v.id}/bandwidth`)
    if (op.value !== current) return
    const bw = d?.desired || d
    if (bw?.min_kbps == null || bw.max_kbps == null || bw.priority == null) throw new Error('带宽策略不完整')
    current.form = { min_kbps: bw.min_kbps, max_kbps: bw.max_kbps, priority: bw.priority }
    if (bw.shared_pool_id) current.form.shared_pool_id = bw.shared_pool_id
  } catch (e) {
    if (op.value !== current) return
    if (e.code === 'bandwidth_policy_not_found') {
      current.form = { min_kbps: 0, max_kbps: 10000, priority: 50 }
    } else opErr.value = errText(e, '带宽策略加载失败')
  } finally { current.loading = false }
}
function openReinstall(v) {
  op.value = { kind: 'reinstall', vm: v, form: { image_id: '' } }
  opErr.value = ''; opTask.value = null
}
// 重装的二次确认在 submit 时弹出（danger 级）。

const opTitle = computed(() => ({ resize: '在线变配', migrate: '热迁移', bandwidth: '端口带宽调整', reinstall: '重装系统' }[op.value?.kind] || ''))

async function submit() {
  const current = op.value
  if (!current?.form || busy.value) return
  const { kind, vm, form } = current
  const title = `${vm.name} ${opTitle.value}`
  if (kind === 'reinstall') {
    if (vm.state !== 'stopped') { opErr.value = '请先关机再重装'; return }
    const image = reinstallImage.value
    if (!image) { opErr.value = '请选择当前节点的可用镜像'; return }
    const go = await confirmDialog({
      title: '确认重装系统？',
      body: `${vm.name} 的系统盘将被镜像「${image.name}」（${short(image.id)}）完全覆盖。\n所有系统盘数据不可恢复；重装期间实例停机；IP 与套餐额度保留。`,
      danger: true, okText: '我知道风险，重装',
    })
    if (!go || current !== op.value || busy.value) return
    if (reinstallImage.value?.id !== image.id) { opErr.value = '镜像已变更，请重新确认'; return }
  }
  pending.value.add(vm.id)
  opErr.value = ''; opTask.value = null
  try {
    const path = `/api/v1/vms/${vm.id}/${kind}`
    const body = kind === 'migrate' && !form.target_node_id ? {} : form
    const resp = kind === 'bandwidth' ? await api.put(path, body) : await api.post(path, body)
    load()
    if (!resp?.task_id) throw new Error('未收到任务编号')
    const update = task => { if (op.value === current) opTask.value = task }
    update({ ...resp, id: resp.task_id })
    const success = await trackTask(resp.task_id, title, update)
    if (success && op.value === current) {
      op.value = null
      opTask.value = null
    }
  } catch (e) {
    const msg = errText(e, title + '提交失败')
    if (op.value === current) opErr.value = msg
    toastErr(msg)
  } finally { pending.value.delete(vm.id) }
}

async function del(v) {
  const go = await confirmDialog({
    title: '删除并移入回收站？',
    body: `${v.name} 将停止并移入回收站；回收站可恢复，保留 7 天后物理清理（数据彻底删除）。`,
    danger: true, okText: '删除到回收站',
  })
  if (!go) return
  return runAction(v, '移入回收站', () => api.del(`/api/v1/vms/${v.id}`))
}

onMounted(() => {
  refresh()
  clock = setInterval(() => { now.value = Date.now() }, 1000)
  // 从仪表盘地图点击 VM 跳转过来：?focus=<vm_id> 直接打开详情抽屉。
  const focus = route?.query?.focus
  if (focus) detailId.value = String(focus)
})
onUnmounted(() => {
  disposed = true
  request++
  catalogRequest++
  clearTimeout(timer)
  clearInterval(clock)
})
</script>

<style scoped>
.form-row input, .form-row select { max-width: 100%; }
.vm-spec { display: grid; grid-template-columns: 1.4fr .8fr 1fr 1fr 1.15fr 1fr .8fr; }
.vm-spec label, .network {
  display: grid;
  gap: 5px;
  min-width: 0;
  color: var(--text-2);
  font-size: 12px;
}
.vm-spec input, .network input { width: 100%; min-width: 0; }
.network { width: min(100%, 340px); }
.network + button { align-self: end; }
.image-select { width: 248px; }
.vm-list, .filter-bar { border-radius: 8px; }
.vm-list th, .vm-list td { padding: 11px 9px; }
.vm-list td:first-child, .vm-list td:nth-child(5) { overflow-wrap: anywhere; }
.vm-name {
  background: none; border: 0; padding: 0; font: inherit;
  font-weight: 600; color: var(--accent); text-align: left;
  cursor: pointer; overflow-wrap: anywhere;
}
.vm-name:hover { text-decoration: underline; }
.vm-actions {
  display: flex; flex-wrap: wrap; gap: 5px;
  min-width: 56px; max-width: 250px;
  border: 0; margin: 0; padding: 0;
}
.vm-actions .btn { padding: 5px 9px; white-space: nowrap; }
.vm-list td:has(.vm-actions .btn:nth-child(2)) { width: 242px; }
.compact-label { display: none; }
@media (max-width: 1120px) {
  .vm-spec { grid-template-columns: repeat(4, minmax(0, 1fr)); }
  .vm-list, .vm-list tbody { display: block; }
  .vm-list thead { position: absolute; width: 1px; height: 1px; overflow: hidden; clip-path: inset(50%); }
  .vm-row {
    display: grid;
    grid-template-columns: minmax(0, 1fr) auto;
    align-items: center;
    gap: 8px 10px;
    padding: 14px;
    border-bottom: 1px solid var(--border);
  }
  .vm-row:last-child { border: 0; }
  .vm-list .vm-row td { border: 0; padding: 0; width: auto; overflow-wrap: anywhere; }
  .vm-row td:nth-child(6) { grid-area: 1 / 2; text-align: right; }
  .vm-row td:nth-child(3), .vm-row td:nth-child(5) { text-align: right; }
  .vm-row td:nth-child(n+7) { grid-column: 1 / -1; }
  .vm-actions { max-width: none; }
  .compact-label { display: inline; margin-right: 4px; }
}
@media (max-width: 640px) {
  .vm-spec { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .vm-spec label:first-child { grid-column: 1 / -1; }
  .image-select { width: 100%; }
  .vm-row { grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); }
  .vm-row td:nth-child(2) { grid-column: 1 / -1; }
  .vm-row td:nth-child(3) { text-align: left; }
  .vm-row td:nth-child(4) { text-align: right; }
  .vm-row td:nth-child(5) { text-align: left; grid-column: 1 / -1; }
}
@media (max-width: 360px) {
  .network input { font-size: 12px; padding-inline: 6px; }
}
</style>
