<template>
  <h1>节点</h1>

  <div class="form-row">
    <button class="btn" @click="openEnroll">接入新节点</button>
    <span class="muted">Pull 模式：生成一次性 Join Token，到目标机执行安装命令自动注册（API 不接收任何 SSH 凭证）。</span>
  </div>

  <table v-if="nodes.length">
    <thead><tr>
      <th>主机名</th><th>状态</th><th>物理 (vCPU/内存/磁盘/带宽)</th><th>已分配</th><th>超开比</th><th>四维水位</th><th>调优</th>
    </tr></thead>
    <tbody>
      <tr v-for="n in nodes" :key="n.id">
        <td class="mono">{{ n.hostname }}</td>
        <td><span class="tag" :class="n.status === 'online' ? 'ok' : 'bad'">{{ n.status }}</span></td>
        <td class="mono">{{ n.physical_vcpus }}c / {{ mibToGib(n.physical_mem_mb) }}GiB / {{ n.physical_disk_gb }}GiB / {{ fmtKbps(n.physical_nic_bandwidth_kbps) }}</td>
        <td class="mono">{{ n.allocated_vcpus }}c / {{ mibToGib(n.allocated_mem_mb) }}GiB / {{ n.allocated_disk_gb }}GiB / {{ fmtKbps(n.allocated_min_kbps) }}</td>
        <td class="mono">{{ n.cpu_overcommit_ratio }}/{{ n.mem_overcommit_ratio }}/{{ n.disk_overcommit_ratio }}/{{ n.bw_overcommit_ratio }}</td>
        <td><span class="mono">{{ pct(n.watermarks.cpu) }} · {{ pct(n.watermarks.mem) }} · {{ pct(n.watermarks.disk) }} · {{ pct(n.watermarks.bw) }}</span></td>
        <td><button class="btn ghost" @click="edit(n)">调优</button></td>
      </tr>
    </tbody>
  </table>
  <p v-else-if="loadFailed" class="err">节点列表加载失败：控制面不可达或令牌失效，请检查后「刷新」。</p>
  <p v-else-if="nodesLoaded" class="muted">尚未接入任何节点：点击「接入新节点」，把生成的安装命令在目标机上以 root 执行即可自动注册。</p>
  <p v-else class="muted">节点数据加载中…</p>
  <div class="form-row" v-if="nodes.length">
    <button class="btn ghost" style="padding:3px 10px;" @click="load">刷新</button>
  </div>

  <!-- ==================== 接入向导 ==================== -->
  <div v-if="enroll" class="card" style="margin-top:20px; max-width:760px;">
    <template v-if="!enrollResult">
      <div class="label">选择集群并生成一次性 Join Token（10 分钟有效、单次使用，可与 Agent 证书 SPKI 指纹绑定）</div>
      <div class="form-row">
        <input v-model="enrollCluster" placeholder="集群 ID（uuid）" style="width:300px" />
        <input v-model="enrollSpki" placeholder="期望 Agent 证书 SPKI SHA-256（可选）" style="width:300px" />
        <button class="btn" :disabled="enrolling || !enrollCluster" @click="generate">{{ enrolling ? '生成中…' : '生成安装命令' }}</button>
        <button class="btn ghost" @click="enroll = false">关闭</button>
      </div>
      <p class="muted">集群 ID 见主控数据库 kvmcloud_core.clusters；单机部署可填控制面占位集群。</p>
      <p class="err" v-if="enrollErr">{{ enrollErr }}</p>
      <p class="muted" v-if="enrollErr && enrollErr.includes('installer_not_configured')">
        主控未配置 INSTALLER_URL / INSTALLER_SHA256（见 control.env）。
      </p>
    </template>
    <template v-else>
      <div class="label">
        到目标机以 root 执行（两步式：下载 → sha256 校验 → 安装注册）·
        Token 有效期 <span :class="left <= 120 ? 'countdown-red' : ''">{{ hhmmss(left) }}</span>
      </div>
      <pre class="code">{{ enrollResult.install_command }}</pre>
      <div class="form-row">
        <button class="btn" @click="copyCmd">一键复制</button>
        <span class="muted" v-if="copied">已复制 ✓</span>
        <span class="muted">node_id: <span class="mono">{{ enrollResult.node_id }}</span></span>
        <button class="btn ghost" @click="regenerate">重新生成</button>
      </div>
      <p class="warn-text">令牌仅展示一次，关闭后不可找回；过期或已消费需重新生成。</p>
    </template>
  </div>

  <!-- ==================== 超开比调优 ==================== -->
  <div v-if="editing" class="card" style="margin-top:20px; max-width:560px;">
    <div class="label">超开比调优 — {{ editing.hostname }}</div>
    <div class="form-row">
      <input v-model.number="form.cpu" type="number" step="0.1" min="1" placeholder="CPU 比" />
      <input v-model.number="form.mem" type="number" step="0.1" min="1" placeholder="内存比" />
      <input v-model.number="form.disk" type="number" step="0.1" min="1" placeholder="磁盘比" />
      <input v-model.number="form.bw" type="number" step="0.1" min="1" placeholder="带宽比" />
      <button class="btn" :disabled="saving" @click="save">{{ saving ? '保存中…' : '保存' }}</button>
    </div>
    <p class="err" v-if="error">{{ error }}</p>
    <p class="muted">调整后立即影响新放置校验；已分配量不回溯。</p>
  </div>
</template>

<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import { api, pct, fmtKbps, copyText, secondsLeft, hhmmss } from '../api.js'
import { toastOk, toastErr, errText, mibToGib } from '../ui.js'

const nodes = ref([])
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
