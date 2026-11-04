<template>
  <h1>节点</h1>
  <p class="muted" style="margin-bottom:12px;">
    节点 = 安装了我们软件、用来跑虚拟机的物理服务器。「超开比」指允许分配出去的资源是实际物理量的多少倍
    （例如 CPU 4 倍 = 每个物理核心可分给 4 个虚拟核心），数字越大能开的机器越多，但高峰期越可能"挤"。
  </p>

  <div class="form-row">
    <button class="btn" @click="openEnroll">接入新节点</button>
    <span class="muted">生成一条安装命令，到目标服务器上执行即可自动接入（无需在网页里填 SSH 密码）。</span>
  </div>

  <table v-if="nodes.length">
    <thead><tr>
      <th>主机名</th><th>状态</th><th>位置</th><th>物理资源</th><th>已分配</th><th>超开比（CPU/内存/磁盘/带宽）</th><th>资源水位</th><th>操作</th>
    </tr></thead>
    <tbody>
      <tr v-for="n in nodes" :key="n.id">
        <td class="mono">{{ n.hostname }}</td>
        <td><span class="tag" :class="n.status === 'online' ? 'ok' : 'bad'">{{ onlineStateZh(n.status) }}</span></td>
        <td>
          <select class="region-select" :value="n.region || ''" title="节点所在大概位置；仪表盘地图按此定位"
                  @change="saveRegion(n, $event.target.value)">
            <option value="">未设置</option>
            <option v-for="r in REGION_OPTIONS" :key="r" :value="r">{{ regionZh(r) }}</option>
          </select>
        </td>
        <td class="mono" title="CPU 核数 / 内存 / 磁盘 / 网卡带宽">{{ n.physical_vcpus }}核 / {{ mibToGib(n.physical_mem_mb) }}GB / {{ n.physical_disk_gb }}GB / {{ fmtKbps(n.physical_nic_bandwidth_kbps) }}</td>
        <td class="mono" title="已分配给虚拟机的资源">{{ n.allocated_vcpus }}核 / {{ mibToGib(n.allocated_mem_mb) }}GB / {{ n.allocated_disk_gb }}GB / {{ fmtKbps(n.allocated_min_kbps) }}</td>
        <td class="mono" title="允许分配出去的倍数，1 = 不超开">{{ n.cpu_overcommit_ratio }} / {{ n.mem_overcommit_ratio }} / {{ n.disk_overcommit_ratio }} / {{ n.bw_overcommit_ratio }}</td>
        <td>
          <div class="wm-line" v-for="m in nodeMeters(n)" :key="m.key"
               :title="m.label + '：已分配 ' + m.allocated + ' / 物理×超开 ' + m.capacity">
            <span class="k">{{ m.label }}</span>
            <div class="wm-bar" :class="wmClass(m.v)"><i :style="{ width: bar(m.v) }"></i></div>
            <span class="v mono">{{ pct(m.v) }}</span>
          </div>
        </td>
        <td><button class="btn ghost" @click="edit(n)">调整超开比</button></td>
      </tr>
    </tbody>
  </table>
  <p v-else-if="loadFailed" class="err">节点列表加载失败：平台暂时不可达或登录已过期，请检查后点击「刷新」。</p>
  <p v-else-if="nodesLoaded" class="muted">尚未接入任何节点：点击「接入新节点」，把生成的安装命令在目标机上以 root 执行即可自动注册。</p>
  <p v-else class="muted">节点数据加载中…</p>
  <div class="form-row" v-if="nodes.length">
    <button class="btn ghost" style="padding:3px 10px;" @click="load">刷新</button>
  </div>

  <!-- ==================== 接入向导 ==================== -->
  <div v-if="enroll" class="card" style="margin-top:20px; max-width:760px;">
    <template v-if="!enrollResult">
      <div class="label">第 1 步：生成安装命令（10 分钟内有效、只能用一次）</div>
      <div class="form-row">
        <input v-model="enrollCluster" placeholder="集群 ID（uuid）" style="width:300px" />
        <input v-model="enrollSpki" placeholder="Agent 证书指纹校验（可选，一般留空）" style="width:300px" />
        <button class="btn" :disabled="enrolling || !enrollCluster" @click="generate">{{ enrolling ? '生成中…' : '生成安装命令' }}</button>
        <button class="btn ghost" @click="enroll = false">关闭</button>
      </div>
      <p class="muted">集群 ID 可向管理员获取（或查主控数据库 kvmcloud_core.clusters 表）；单机部署直接填默认集群即可。</p>
      <p class="err" v-if="enrollErr">{{ enrollErr }}</p>
      <p class="muted" v-if="enrollErr && enrollErr.includes('installer_not_configured')">
        主控未配置安装包下载地址（INSTALLER_URL / INSTALLER_SHA256，见 control.env）。
      </p>
    </template>
    <template v-else>
      <div class="label">
        第 2 步：登录目标服务器（root），把下面整条命令粘贴执行 ·
        剩余有效时间 <span :class="left <= 120 ? 'countdown-red' : ''">{{ hhmmss(left) }}</span>
      </div>
      <pre class="code">{{ enrollResult.install_command }}</pre>
      <div class="form-row">
        <button class="btn" @click="copyCmd">一键复制</button>
        <span class="muted" v-if="copied">已复制 ✓</span>
        <span class="muted">节点 ID: <span class="mono">{{ enrollResult.node_id }}</span></span>
        <button class="btn ghost" @click="regenerate">重新生成</button>
      </div>
      <p class="warn-text">命令只显示这一次，关闭后无法找回；过期或已执行成功后请重新生成。</p>
    </template>
  </div>

  <!-- ==================== 超开比调优 ==================== -->
  <div v-if="editing" class="card" style="margin-top:20px; max-width:560px;">
    <div class="label">调整超开比 — {{ editing.hostname }}（1 = 不超开，数字越大可开的虚拟机越多）</div>
    <div class="form-row">
      <input v-model.number="form.cpu" type="number" step="0.1" min="1" placeholder="CPU 比" title="例如 4 表示每个物理核心分给 4 个虚拟核心" />
      <input v-model.number="form.mem" type="number" step="0.1" min="1" placeholder="内存比" title="内存建议 1~1.5，超太多容易卡死" />
      <input v-model.number="form.disk" type="number" step="0.1" min="1" placeholder="磁盘比" />
      <input v-model.number="form.bw" type="number" step="0.1" min="1" placeholder="带宽比" />
      <button class="btn" :disabled="saving" @click="save">{{ saving ? '保存中…' : '保存' }}</button>
    </div>
    <p class="err" v-if="error">{{ error }}</p>
    <p class="muted">保存后立即对新创建的虚拟机生效；已经分配出去的量不受影响。</p>
  </div>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, pct, fmtKbps, copyText, secondsLeft, hhmmss, wmClass } from '../api.js'
import { toastOk, toastErr, errText, mibToGib, onlineStateZh, REGION_OPTIONS, regionZh } from '../ui.js'

const nodes = ref([])

// nodeMeters 四维水位计（数据 = legacy /nodes 的 watermarks，口径与仪表盘一致）。
function nodeMeters(n) {
  const w = n.watermarks || {}
  const fmt = (v, unit) => (v == null ? '—' : v + unit)
  return [
    { key: 'cpu', label: 'vCPU', v: w.cpu || 0, allocated: fmt(n.allocated_vcpus, '核'), capacity: fmt(n.physical_vcpus, '核×' + n.cpu_overcommit_ratio) },
    { key: 'mem', label: '内存', v: w.mem || 0, allocated: fmt(n.allocated_mem_mb, 'MB'), capacity: fmt(n.physical_mem_mb, 'MB×' + n.mem_overcommit_ratio) },
    { key: 'disk', label: '磁盘', v: w.disk || 0, allocated: fmt(n.allocated_disk_gb, 'GB'), capacity: fmt(n.physical_disk_gb, 'GB×' + n.disk_overcommit_ratio) },
    { key: 'bw', label: '带宽', v: w.bw || 0, allocated: fmt(n.allocated_min_kbps, 'Kbps'), capacity: fmt(n.physical_nic_bandwidth_kbps, 'Kbps×' + n.bw_overcommit_ratio) },
  ]
}
const bar = (v) => Math.min(v * 100, 100) + '%'
const nodesLoaded = ref(false), loadFailed = ref(false)
const editing = ref(null)
const form = ref({ cpu: 4, mem: 1.5, disk: 2, bw: 1 })
const saving = ref(false)
const error = ref('')

const enroll = ref(false), enrolling = ref(false), enrollErr = ref('')
const enrollCluster = ref(''), enrollSpki = ref('')
const enrollResult = ref(null)
const left = ref(0), copied = ref(false)
let enrollTimer = null

async function load() {
  loadFailed.value = false
  try {
    nodes.value = await api.get('/api/v1/nodes') || []
    nodesLoaded.value = true
  } catch (e) {
    loadFailed.value = true
    error.value = errText(e, '节点列表加载失败')
  }
}
function edit(n) {
  editing.value = n
  form.value = { cpu: n.cpu_overcommit_ratio, mem: n.mem_overcommit_ratio, disk: n.disk_overcommit_ratio, bw: n.bw_overcommit_ratio }
}

// ---- 位置标签：仪表盘地图按此定位；空 = 未设置 ----
async function saveRegion(n, region) {
  try {
    await api.put(`/api/v1/nodes/${n.id}/region`, { region })
    n.region = region
    toastOk(`${n.hostname} 位置已${region ? '更新为 ' + regionZh(region) : '清除'}`)
  } catch (e) {
    toastErr(errText(e, '保存位置失败'))
    await load()
  }
}
async function save() {
  saving.value = true; error.value = ''
  try {
    await api.put(`/api/v1/nodes/${editing.value.id}/ratios`, {
      cpu_overcommit_ratio: form.value.cpu,
      mem_overcommit_ratio: form.value.mem,
      disk_overcommit_ratio: form.value.disk,
      bw_overcommit_ratio: form.value.bw,
    })
    toastOk(`${editing.value.hostname} 超开比已更新`)
    editing.value = null
    await load()
  } catch (e) {
    error.value = errText(e, '保存失败')
    toastErr(error.value)
  } finally { saving.value = false }
}

// ---- 接入向导 ----
function openEnroll() { enroll.value = true; enrollResult.value = null; enrollErr.value = '' }

async function generate() {
  enrolling.value = true; enrollErr.value = ''
  try {
    const body = { cluster_id: enrollCluster.value.trim() }
    if (enrollSpki.value.trim()) body.expected_spki_sha256 = enrollSpki.value.trim()
    enrollResult.value = await api.post('/api/v1/nodes/install-token', body)
    left.value = secondsLeft(enrollResult.value.expires_at)
    copied.value = false
    clearInterval(enrollTimer)
    enrollTimer = setInterval(() => {
      left.value = secondsLeft(enrollResult.value.expires_at)
      if (left.value <= 0) clearInterval(enrollTimer)
    }, 1000)
  } catch (e) {
    enrollErr.value = errText(e, '生成失败')
    enrollErr.value += e.message || ''
    toastErr(enrollErr.value)
  } finally { enrolling.value = false }
}

function regenerate() { generate() }

async function copyCmd() {
  try {
    await copyText(enrollResult.value.install_command)
    copied.value = true
    toastOk('安装命令已复制到剪贴板')
  } catch {
    enrollErr.value = '复制失败：请手动选择命令复制（浏览器剪贴板权限受限）'
    toastErr(enrollErr.value)
  }
}

onMounted(load)
onUnmounted(() => clearInterval(enrollTimer))
</script>
