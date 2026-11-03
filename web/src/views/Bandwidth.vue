<template>
  <h1>端口带宽策略</h1>
  <table v-if="policies.length">
    <thead><tr>
      <th>策略</th><th>VNIC</th><th>方向</th><th>保障 (min)</th><th>上限 (max)</th><th>当前 ceil</th><th>优先级</th><th>状态</th><th>共享池</th><th>操作</th>
    </tr></thead>
    <tbody>
      <tr v-for="p in policies" :key="p.id">
        <td class="mono">{{ short(p.id) }}</td>
        <td class="mono">{{ short(p.vnic_id) }}</td>
        <td>{{ p.direction }}</td>
        <td class="mono">{{ fmtKbps(p.min_kbps) }}</td>
        <td class="mono">{{ fmtKbps(p.max_kbps) }}</td>
        <td class="mono" :class="p.current_ceil_kbps > p.min_kbps ? '' : 'muted'">{{ fmtKbps(p.current_ceil_kbps ?? p.min_kbps) }}</td>
        <td class="mono">{{ p.priority }}</td>
        <td><span class="tag" :class="p.state === 'borrowing' ? 'warn' : 'ok'">{{ p.state }}</span></td>
        <td class="mono">{{ p.shared_pool_id ? short(p.shared_pool_id) : '—' }}</td>
        <td>
          <button class="btn ghost" @click="borrow(p)">借用</button>
          <button class="btn ghost" @click="release(p)" :disabled="p.state !== 'borrowing'">回收</button>
        </td>
      </tr>
    </tbody>
  </table>
  <p v-else-if="policiesLoaded" class="muted">暂无策略：创建 VM 时带 min_kbps/shared_pool_id 自动生成。</p>
  <p v-else class="muted">策略数据加载中…</p>

  <div v-if="borrowing" class="card" style="margin-top:20px; max-width:480px;">
    <div class="label">借用请求 — {{ short(borrowing.id) }}（池余量不足时自动抢占低优先级）</div>
    <div class="form-row">
      <input v-model.number="borrowKbps" type="number" min="1" placeholder="请求 Kbps" />
      <button class="btn" :disabled="busy" @click="doBorrow">{{ busy ? '提交中…' : '提交' }}</button>
    </div>
    <p class="err" v-if="error">{{ error }}</p>
  </div>

  <h2>借用/抢占事件</h2>
  <table v-if="events.length">
    <thead><tr><th>时间</th><th>策略</th><th>请求</th><th>授予</th><th>结果</th></tr></thead>
    <tbody>
      <tr v-for="e in events" :key="e.id">
        <td class="muted">{{ fmtTime(e.created_at) }}</td>
        <td class="mono">{{ short(e.policy_id) }}</td>
        <td class="mono">{{ fmtKbps(e.requested_kbps) }}</td>
        <td class="mono">{{ fmtKbps(e.granted_kbps) }}</td>
        <td><span class="tag" :class="e.reason === 'granted' ? 'ok' : e.reason === 'preempted' ? 'warn' : 'bad'">{{ e.reason }}</span></td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无事件。</p>

  <!-- ==================== VM 带宽监控（新架构只读指标） ==================== -->
  <h2>VM 带宽监控</h2>
  <div class="form-row">
    <select v-model="metricVm" style="min-width:260px">
      <option value="">选择虚拟机</option>
      <option v-for="v in vmOptions" :key="v.id" :value="v.id">{{ v.name }}（{{ stateZh(v.state) }}）</option>
    </select>
    <span class="tag warn" v-if="metrics && metrics.stale">数据延迟（stale）</span>
    <span class="muted" v-if="metrics">采集于 {{ fmtTime(metrics.collected_at) }} · 10s 自动刷新</span>
    <span class="muted" v-if="metricsVmName">实例：{{ metricsVmName }}</span>
  </div>
  <div v-if="metricVm && metrics && metrics.samples && metrics.samples.length" class="card" style="max-width:720px;">
    <svg class="sparkline" width="100%" height="140" viewBox="0 0 640 140" preserveAspectRatio="none">
      <polyline :points="line('egress_kbps')" fill="none" stroke="#38bdf8" stroke-width="2" />
      <polyline :points="line('ingress_kbps')" fill="none" stroke="#a78bfa" stroke-width="2" />
      <line v-if="thY() >= 0" :x1="0" :y1="thY()" :x2="640" :y2="thY()"
        stroke="#facc15" stroke-dasharray="4 4" stroke-width="1" />
    </svg>
    <div class="muted" style="margin-top:6px;">
      <span class="tag info">出向 egress</span> <span class="tag purple">入向 ingress</span>
      <span v-if="thY() >= 0" class="tag warn">上限阈值（max_kbps）</span>
      · 峰值出向 {{ fmtKbps(peak('egress_kbps')) }}
    </div>
  </div>
  <p v-else-if="metricVm" class="muted">
    暂无指标数据（metrics_unavailable / invalid_metrics）：带宽指标由 Agent 采集上报 Redis，
    数据管道尚未在本版本实现，接口与图表已就绪。
  </p>
  <p v-else class="muted">选择虚拟机查看实时曲线。</p>
</template>

<script setup>
import { ref, watch, computed, onMounted, onUnmounted } from 'vue'
import { api, fmtKbps, short } from '../api.js'
import { toastErr, errText, vmStateZh as stateZh, fmtTime } from '../ui.js'

const policies = ref([]), events = ref([])
const policiesLoaded = ref(false)
const borrowing = ref(null), borrowKbps = ref(0), busy = ref(false), error = ref('')
const vmOptions = ref([]), metricVm = ref(''), metrics = ref(null)

// 曲线自动刷新（10s；无指标时空转，不请求）
let metricTimer = null
const metricsVmName = computed(() => {
  const v = vmOptions.value.find(x => x.id === metricVm.value)
  return v ? v.name : ''
})

async function load() {
  try {
    const [ps, es] = await Promise.all([api.get('/api/v1/policies'), api.get('/api/v1/events')])
    policies.value = ps || []; events.value = es || []
    policiesLoaded.value = true
  } catch (e) {
    toastErr('带宽策略加载失败：' + errText(e))
  }
}

// ---- 带宽指标 ----
async function loadVmOptions() {
  vmOptions.value = await api.list('/api/v1/vms')
}
async function loadMetrics() {
  if (!metricVm.value) { metrics.value = null; return }
  try {
    metrics.value = await api.get(`/api/v1/vms/${metricVm.value}/bandwidth-metrics`)
  } catch { metrics.value = null } // metrics_unavailable → 空态
}
watch(metricVm, () => { loadMetrics() })
function peak(key) {
  const s = (metrics.value && metrics.value.samples) || []
  return s.reduce((m, x) => Math.max(m, Number(x[key]) || 0), 0)
}
// 归一化双曲线：y = 130 - value/peak*120（顶部留 10px）
function line(key) {
  const s = (metrics.value && metrics.value.samples) || []
  const max = Math.max(peak(key), 1)
  return s.map((x, i) => {
    const px = s.length > 1 ? (i / (s.length - 1)) * 640 : 320
    const py = 130 - ((Number(x[key]) || 0) / max) * 120
    return `${px.toFixed(1)},${py.toFixed(1)}`
  }).join(' ')
}
function thresholdValue() {
  const v = vmOptions.value.find(x => x.id === metricVm.value)
  return v ? v.max_kbps : 0
}
function thresholdY() {
  const th = thresholdValue()
  if (!th) return -1
  const s = (metrics.value && metrics.value.samples) || []
  const max = Math.max(peak('egress_kbps'), peak('ingress_kbps'), th)
  return 130 - (th / max) * 120
}
const thY = thresholdY

function borrow(p) { borrowing.value = p; borrowKbps.value = p.max_kbps - p.min_kbps; error.value = '' }
async function doBorrow() {
  busy.value = true; error.value = ''
  try {
    await api.post(`/api/v1/policies/${borrowing.value.id}/borrow`, { requested_kbps: borrowKbps.value })
    borrowing.value = null
    toastOk('借用请求已受理')
    await load()
  } catch (e) {
    error.value = e.data && e.data.code === 'insufficient_bandwidth' ? `抢占后仍不足：${e.message}` : errText(e, '借用失败')
    toastErr(error.value)
  } finally { busy.value = false }
}
async function release(p) {
  try { await api.post(`/api/v1/policies/${p.id}/release`); toastOk('已回收借用'); await load() }
  catch (e) { error.value = errText(e, '回收失败'); toastErr(error.value) }
}
onMounted(() => {
  load(); loadVmOptions()
  metricTimer = setInterval(() => { if (metricVm.value) loadMetrics() }, 10000)
})
onUnmounted(() => clearInterval(metricTimer))
</script>
