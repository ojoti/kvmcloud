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
      <button class="btn" :disabled="creating" @click="create">创建</button>
      <span class="muted">幂等键自动携带；重复提交安全。</span>
    </div>
    <div class="banner warn" v-if="imageMode === 'remote' && form.image_source_name"
      style="margin:8px 0;padding:8px 12px;">
      该镜像本地不存在时将<b>异步拉取</b>（下载 → SHA-256 校验 → 转换 → 注入），请求立即返回任务 ID，
      虚拟机会在镜像就绪后自动创建。可在「镜像市场」或「任务」页跟踪进度。
    </div>
    <p class="err" v-if="err">{{ err }}</p>
    <div v-if="activeTask" style="margin-top:8px;">
      <div class="label">任务 {{ short(activeTask.id) }} · {{ activeTask.kind }} · {{ activeTask.state }}</div>
      <div class="progress" style="max-width:420px;"><i :style="{ width: (activeTask.progress || 5) + '%' }"></i></div>
      <p class="muted" v-if="activeTask.state === 'failed'">失败：{{ activeTask.error_code }}</p>
    </div>
  </div>

  <!-- ==================== VM 列表 ==================== -->
  <h2>实例列表</h2>
  <table v-if="vms.length">
    <thead><tr>
      <th>名称</th><th>规格</th><th>IP</th><th>节点</th><th>镜像</th><th>状态</th><th>创建时间</th><th>操作</th>
    </tr></thead>
    <tbody>
      <tr v-for="v in vms" :key="v.id">
        <td>{{ v.name }} <span class="mono muted">{{ short(v.id) }}</span></td>
        <td class="mono">{{ v.vcpus }}c / {{ (v.memory_mib / 1024).toFixed(0) }}G / {{ v.root_disk_gib }}G</td>
        <td class="mono">{{ v.private_ipv4 || '—' }}</td>
        <td class="mono muted">{{ short(v.node_id) }}</td>
        <td class="mono muted">{{ v.image_source_name || '—' }}</td>
        <td><span class="tag" :class="stateClass(v.state)">{{ v.state }}</span></td>
        <td class="muted">{{ new Date(v.created_at).toLocaleString() }}</td>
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
  <p v-else class="muted">暂无实例。上方表单创建（202 异步交付）。</p>

  <!-- ==================== 操作面板 ==================== -->
  <div v-if="op" class="card" style="margin-top:20px; max-width:640px;">
    <div class="label">{{ opTitle }} — {{ op.vm.name }}</div>

    <div class="form-row" v-if="op.kind === 'resize'">
      <input v-model.number="op.form.vcpus" type="number" min="1" placeholder="vCPU" style="width:90px" />
      <input v-model.number="op.form.memory_mib" type="number" min="128" placeholder="内存 MiB" style="width:120px" />
      <input v-model.number="op.form.root_disk_gib" type="number" min="1" placeholder="根盘 GiB（只增不减）" style="width:150px" />
    </div>

    <div class="form-row" v-if="op.kind === 'migrate'">
      <input v-model="op.form.target_node_id" placeholder="目标节点 ID（留空自动调度）" style="width:300px" />
    </div>

    <div class="form-row" v-if="op.kind === 'bandwidth'">
      <input v-model.number="op.form.min_kbps" type="number" min="0" placeholder="保障 Kbps" style="width:120px" />
      <input v-model.number="op.form.max_kbps" type="number" min="1" placeholder="上限 Kbps" style="width:120px" />
      <input v-model.number="op.form.priority" type="number" min="0" max="100" placeholder="优先级" style="width:100px" />
    </div>

    <div class="form-row" v-if="op.kind === 'reinstall'">
      <select v-model="op.form.image_id" style="min-width:280px">
        <option value="">选择本地镜像（available）</option>
        <option v-for="l in localImages" :key="l.id" :value="l.id">{{ l.name }}</option>
      </select>
      <span class="muted">重装保留 IP 与账本；系统盘将被新镜像替换。</span>
    </div>

    <div class="form-row">
      <button class="btn" :disabled="busy" @click="submit">提交</button>
      <button class="btn ghost" @click="op = null">取消</button>
    </div>
    <p class="err" v-if="opErr">{{ opErr }}</p>
    <p class="muted" v-if="op.kind === 'resize'">变配由 Agent 热插拔执行；根盘缩不支持。失败自动回退账本。</p>
    <p class="muted" v-if="op.kind === 'migrate'">迁移为状态机任务；源节点账本即时释放，失败自动回滚。</p>
    <p class="muted" v-if="op.kind === 'reinstall'">重装任务仅在 stopped 态可提交。</p>
  </div>

  <!-- 重置密码：一次性展示 -->
  <div v-if="newPassword" class="card" style="margin-top:20px; max-width:560px; border-color: var(--warn);">
    <div class="label">新密码（仅本次展示，请立即保存）— {{ newPassword.name }}</div>
    <div class="form-row" style="align-items:center;">
      <span class="mono" style="font-size:15px;">{{ newPassword.password }}</span>
      <button class="btn ghost" @click="copyText(newPassword.password)">复制</button>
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
          <td class="mono">{{ v.vcpus }}c / {{ (v.mem_mb / 1024).toFixed(0) }}G / {{ v.disk_gb }}G</td>
          <td class="mono muted">{{ short(v.node_id) }}</td>
          <td><span class="tag" :class="v.status === 'running' ? 'ok' : v.status === 'error' ? 'bad' : 'gray'">{{ v.status }}</span></td>
          <td class="muted">{{ new Date(v.created_at).toLocaleString() }}</td>
        </tr>
      </tbody>
    </table>
    <p v-else class="muted">无经典模式数据。</p>
  </details>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, pollTask, fmtBytes, taskDone, short, copyText, DEFAULT_NETWORK_ID } from '../api.js'

const vms = ref([]), localImages = ref([]), remoteImages = ref([]), legacyVms = ref([])
const imageMode = ref('local')
const creating = ref(false), busy = ref(false)
const err = ref(''), opErr = ref('')
const activeTask = ref(null)
const op = ref(null)
const newPassword = ref(null)
const form = ref({
  name: '', vcpus: 2, memory_mib: 2048, root_disk_gib: 40,
  bandwidth: { min_kbps: 0, max_kbps: 10000, priority: 50 },
  image_id: '', image_source_name: '', image_os_type: 'linux',
  network_id: DEFAULT_NETWORK_ID,
})

const stateClass = (s) => ({ running: 'ok', error: 'bad', creating: 'gray',
  resizing: 'warn', migrating: 'warn', recycling: 'warn', adopting: 'info' }[s] || 'gray')

const opTitle = () => ({ resize: '在线变配', migrate: '热迁移', bandwidth: '端口带宽调整', reinstall: '重装系统' }[op.value.kind] || '')

// ---- 电源 / 重置密码 / 重装 / 回收站恢复（capabilities 驱动） ----
async function power(v, action) {
  err.value = ''
  try {
    const resp = await api.post(`/api/v1/vms/${v.id}/actions/${action}`, {})
    pollTask(resp.task_id).then(() => load()).catch(() => {})
  } catch (e) { err.value = e.message }
}
async function resetPwd(v) {
  if (!confirm(`重置 ${v.name} 的 root 密码？新密码仅展示一次。`)) return
  err.value = ''
  try {
    const resp = await api.post(`/api/v1/vms/${v.id}/reset-password`, {})
    newPassword.value = { name: v.name, password: resp.password }
    pollTask(resp.task_id).then(() => load()).catch(() => {})
  } catch (e) { err.value = e.message }
}
function openReinstall(v) {
  op.value = { kind: 'reinstall', vm: v, form: { image_id: '' } }
  opErr.value = ''
}
async function restore(v) {
  if (!confirm(`从回收站恢复 ${v.name}？恢复后回到删除前状态（缺省停机）。`)) return
  err.value = ''
  try {
    const resp = await api.post(`/api/v1/vms/${v.id}/restore`, {})
    pollTask(resp.task_id).then(() => load()).catch(() => {})
    await load()
  } catch (e) { err.value = e.message }
}

async function load() {
  const [vs, li, ri, lv] = await Promise.all([
    api.list('/api/v1/vms'),
    api.list('/api/v1/local-images?state=available'),
    api.list('/api/v1/remote-images'),
    api.list('/api/v1/legacy/vms').catch(() => []),
  ])
  vms.value = vs; localImages.value = li; remoteImages.value = ri; legacyVms.value = lv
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
      if (resp.image_pull_required) {
        err.value = ''
      }
      pollTask(resp.task_id, (t) => { activeTask.value = t })
        .then(() => load())
        .catch(() => {})
    }
  } catch (e) {
    err.value = e.code === 'quota_exceeded' ? '租户配额不足（quota_exceeded）'
      : e.code === 'capacity_unavailable' ? '节点容量不足（capacity_unavailable）'
      : e.code === 'image_source_unresolvable' ? '远端镜像不存在（image_source_unresolvable）'
      : e.message
  } finally { creating.value = false }
}

function openResize(v) {
  op.value = { kind: 'resize', vm: v, form: { vcpus: v.vcpus, memory_mib: v.memory_mib, root_disk_gib: v.root_disk_gib } }
  opErr.value = ''
}
function openMigrate(v) {
  op.value = { kind: 'migrate', vm: v, form: { target_node_id: '' } }
  opErr.value = ''
}
function openBandwidth(v) {
  op.value = { kind: 'bandwidth', vm: v, form: { min_kbps: 0, max_kbps: 10000, priority: 50 } }
  opErr.value = ''
}

async function submit() {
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
    if (op.value.kind === 'reinstall') {
      if (!op.value.form.image_id) { opErr.value = '请选择镜像'; busy.value = false; return }
      resp = await api.post(`/api/v1/vms/${vmId}/reinstall`, { image_id: op.value.form.image_id })
    }
    op.value = null
    if (resp && resp.task_id) pollTask(resp.task_id).then(() => load()).catch(() => {})
    await load()
  } catch (e) { opErr.value = e.message } finally { busy.value = false }
}

async function del(v) {
  if (!confirm(`删除 ${v.name}？进入回收站（7 天后物理清理，可恢复）。`)) return
  try {
    const resp = await api.del(`/api/v1/vms/${v.id}`)
    if (resp && resp.task_id) pollTask(resp.task_id).then(() => load()).catch(() => {})
    await load()
  } catch (e) { err.value = e.message }
}

let timer = null
onMounted(() => {
  load()
  timer = setInterval(load, 5000)
})
onUnmounted(() => clearInterval(timer))
</script>
