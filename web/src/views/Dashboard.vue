<template>
  <div class="form-row" style="align-items:baseline; margin-bottom:14px;">
    <h1 style="margin:0;">仪表盘</h1>
    <span class="muted">{{ refreshedAgo }}</span>
    <button class="btn ghost" style="margin-left:auto; padding:3px 10px;" @click="refreshAll" title="立即刷新">刷新</button>
  </div>

  <!-- 行 1：平台概要卡（原 5 张，去重去噪后顺延虚拟机异常口径） -->
  <div class="cards">
    <div class="card"><div class="label">在线节点</div><div class="value">{{ online }}<span class="muted">/{{ total }}</span></div><div class="sub">已连接并正常工作的物理服务器</div></div>
    <div class="card"><div class="label">虚拟机（活跃）</div><div class="value">{{ vmCount('active') }}</div><div class="sub">总计 {{ vmCount('total') }} 台 · 异常 {{ vmCount('error') }} 台</div></div>
    <div class="card"><div class="label">流量包余量</div><div class="value">{{ fmtBytes(summary.traffic ? summary.traffic.remaining_bytes : 0) }}</div><div class="sub">所有未过期流量包剩余之和</div></div>
    <div class="card"><div class="label">共享带宽池</div><div class="value">{{ pools.length }}</div><div class="sub">总容量 {{ fmtKbps(totalPoolCap) }}</div></div>
    <div class="card"><div class="label">水位告警</div><div class="value">{{ alerts.length }}</div><div class="sub">任一资源用到 90% 以上时提醒</div></div>
  </div>

  <!-- 行 2：全球节点大地图 + 右列（主控占用 + 水位 Top3） -->
  <div class="dash-row">
    <div class="card map-card">
      <div class="dash-card-head">
        <span>节点分布 · 全球</span>
        <span class="muted">点大小 = 最高水位；绿/黄/红 = 低/中/高占用；小点 = 虚拟机</span>
      </div>
      <WorldMap v-if="nodes.length" :nodes="mapNodes" :selected-node="selectedNode"
                @select-node="selectNode" />
      <p v-else class="muted" style="padding:30px 0; text-align:center;">暂无节点 —— 接入节点后这里会显示全球分布</p>
    </div>

    <div class="ctrl-col">
    <!-- 选中节点：虚拟机清单（点击地图节点后出现） -->
    <div v-if="selectedNodeData" class="card ctrl-card">
      <div class="dash-card-head">
        <span class="mono">{{ selectedNodeData.hostname }}</span>
        <button class="btn ghost" style="padding:2px 8px;font-size:12px;" @click="selectedNode = ''">收起</button>
      </div>
      <div class="muted" style="font-size:12px;margin-bottom:6px;">
        {{ regionZh(selectedNodeData.region) || '位置未设置' }} ·
        {{ onlineStateZh(selectedNodeData.status) }} ·
        虚拟机 {{ selectedNodeData.vms.length }} 台
      </div>
      <div v-if="selectedNodeData.vms.length" class="vm-mini-list">
        <button v-for="v in selectedNodeData.vms" :key="v.id" class="vm-mini"
                :class="v.state" @click="openVM(v.id)">
          <span class="vm-dot-inline" :class="v.state"></span>
          <span class="mono vm-name">{{ v.name }}</span>
          <span class="muted mono vm-spec">{{ v.vcpus }}c / {{ v.memory_mib }}MB</span>
          <span class="tag" :class="v.state === 'running' ? 'ok' : v.state === 'error' ? 'bad' : 'warn'">
            {{ vmStateZh(v.state) }}
          </span>
        </button>
      </div>
      <p v-else class="muted" style="font-size:13px;">该节点暂无虚拟机</p>
    </div>

    <div class="card ctrl-card">
      <div class="dash-card-head">
        <span>主控占用</span>
        <span class="tag" :class="ctrlOk ? 'ok' : 'warn'">{{ ctrlOk ? '正常' : '有限数据' }}</span>
      </div>
      <template v-if="ctrl">
        <div class="ctrl-meters">
          <div class="meter">
            <div class="meter-label">进程 CPU</div>
            <div class="wm-bar" :class="pctClass(ctrl.process.cpu_percent)"><i :style="{ width: barPct(ctrl.process.cpu_percent) }"></i></div>
            <div class="meter-val mono">{{ ctrl.process.cpu_percent >= 0 ? ctrl.process.cpu_percent.toFixed(1) + '%' : '—' }}</div>
          </div>
          <div class="meter">
            <div class="meter-label">进程内存 RSS</div>
            <div class="wm-bar" :class="rssClass"><i :style="{ width: rssBar }"></i></div>
            <div class="meter-val mono">{{ ctrl.process.rss_mb >= 0 ? ctrl.process.rss_mb + ' MB' : '—' }}</div>
          </div>
        </div>
        <dl class="ctrl-stats">
          <div><dt>Go 堆</dt><dd class="mono">{{ ctrl.go_heap.alloc_mb }} MB / 系统占 {{ ctrl.go_heap.sys_mb }} MB</dd></div>
          <div><dt>GC 暂停</dt><dd class="mono">{{ ctrl.go_heap.gc_pause_ns_p99.toFixed(2) }} ms</dd></div>
          <div><dt>goroutine</dt><dd class="mono">{{ ctrl.process.goroutines }}</dd></div>
          <div><dt>线程 / 文件句柄</dt><dd class="mono">{{ ctrl.process.threads }} / {{ ctrl.process.open_fds >= 0 ? ctrl.process.open_fds : '—' }}</dd></div>
          <div><dt>DB 连接池</dt><dd class="mono">{{ ctrl.db_pool.in_use }} 使用 · {{ ctrl.db_pool.idle }} 空闲 · 上限 {{ ctrl.db_pool.max_open || '∞' }}</dd></div>
          <div v-if="ctrl.disk.used_percent >= 0"><dt>数据盘</dt><dd class="mono">{{ ctrl.disk.used_percent.toFixed(1) }}% 已用 · 余 {{ ctrl.disk.free_gb }} GB</dd></div>
          <div><dt>运行时长</dt><dd class="mono">{{ uptimeZh(ctrl.process.uptime_s) }}</dd></div>
          <div><dt>Go 版本</dt><dd class="mono">{{ ctrl.process.go_version }}</dd></div>
        </dl>
      </template>
      <p v-else class="muted" style="padding:20px 0;">主控自监控接口未启用（旧版本或未登录）——升级后可查看 CPU / 内存 / 连接池 / 磁盘</p>
    </div>

    <!-- 水位 Top3：最"挤"的节点优先暴露（复用概要节点数据，无额外请求） -->
    <div class="card ctrl-card">
      <div class="dash-card-head">
        <span>节点水位 Top3</span>
        <span class="muted">最"挤"的节点优先关注</span>
      </div>
      <div v-if="topNodes.length">
        <div v-for="(t, i) in topNodes" :key="t.id" class="top-node">
          <span class="rank mono">#{{ i + 1 }}</span>
          <span class="name" :title="t.hostname">{{ t.hostname }}</span>
          <div class="wm-bar" :class="wmClass(t.util)"><i :style="{ width: bar(t.util) }"></i></div>
          <span class="v mono">{{ pct(t.util) }}</span>
        </div>
      </div>
      <p v-else class="muted" style="padding:12px 0;">暂无节点数据</p>
    </div>
    </div>
  </div>

  <!-- 行 3：节点水位卡片网格（替代原表格！） -->
  <div class="dash-card-head" style="margin:22px 0 10px;">
    <h2 style="margin:0;">节点资源水位</h2>
    <span class="muted">水位 = 已分配资源占物理总量×超开比的比例；条形越满、颜色越红说明越"挤"，长期高于 80% 建议扩容或降低超开比</span>
  </div>
  <div v-if="nodes.length" class="node-grid">
    <div v-for="n in nodes" :key="n.id" class="card node-cell">
      <div class="node-cell-head">
        <span class="mono node-host" :title="n.hostname">{{ n.hostname }}</span>
        <span class="tag" :class="n.status === 'online' ? 'ok' : 'bad'">{{ onlineStateZh(n.status) }}</span>
      </div>
      <div class="node-region muted">
        <svg v-if="pinXY(n.region)" width="10" height="10" viewBox="0 0 10 10" class="pin">
          <circle cx="5" cy="4" r="3" /><rect x="4.2" y="6" width="1.6" height="3" />
        </svg>
        {{ regionZh(n.region) || '位置未设置' }}
        <span class="mono">· 虚拟机 {{ nodeVMCount(n) }} 台</span>
      </div>
      <div class="watermarks">
        <div class="meter" v-for="m in nodeMeters(n)" :key="m.key">
          <div class="meter-label">{{ m.label }}</div>
          <div class="wm-bar" :class="wmClass(m.v)"><i :style="{ width: bar(m.v) }"></i></div>
          <div class="meter-val mono">{{ pct(m.v) }}</div>
        </div>
      </div>
    </div>
  </div>
  <p v-else-if="nodesLoaded" class="muted">暂无节点：先运行安装器并接入 Agent。</p>
  <p v-else class="muted">节点数据加载中…</p>
</template>

<script setup>
import { ref, computed, onMounted, onUnmounted } from 'vue'
import { useRouter } from 'vue-router'
import { api, wmClass, pct, fmtKbps, fmtBytes } from '../api.js'
import { onlineStateZh, regionZh, regionXY } from '../ui.js'
import WorldMap from '../components/WorldMap.vue'

const router = useRouter()
const nodes = ref([]), pools = ref([]), alerts = ref([])
const summary = ref({}), ctrl = ref(null)
const overviews = ref([])      // core 节点概览（含 vm_count / utilization）
const vms = ref([])            // core 虚拟机（按 node_id 挂到地图节点）
const nodesLoaded = ref(false)
const lastRefresh = ref(null)
const selectedNode = ref('')

const online = computed(() => nodes.value.filter(n => n.status === 'online').length)
const total = computed(() => nodes.value.length)
const totalPoolCap = computed(() => pools.value.reduce((s, p) => s + p.total_capacity_kbps, 0))
const bar = (v) => Math.min(v * 100, 100) + '%'
const barPct = (v) => Math.min(Math.max(v, 0), 100) + '%'
const pctClass = (v) => (v >= 90 ? 'wm-bad' : v >= 75 ? 'wm-warn' : 'wm-ok')

// ---- 水位字段适配（v0.9.0 修复）----
// 后端 legacy /nodes 的 JSON 字段名是 cpu_watermark/mem_watermark/disk_watermark/
// bw_watermark；core /node-overviews 用 utilization{cpu,memory,disk,bandwidth}。
// 前端此前统一读 watermarks.cpu/mem/... → 恒为 0（地图点全绿、水位条全空）。
function nodeWatermarks(n) {
  const w = n.watermarks || {}
  // core 形状优先（utilization），否则 legacy 下划线字段，最后兼容旧 watermarks.*
  const u = n.utilization || {}
  return {
    cpu: u.cpu ?? w.cpu_watermark ?? w.cpu ?? 0,
    memory: u.memory ?? w.mem_watermark ?? w.mem ?? 0,
    disk: u.disk ?? w.disk_watermark ?? w.disk ?? 0,
    bandwidth: u.bandwidth ?? w.bw_watermark ?? w.bw ?? 0,
  }
}

// core 节点概览按 hostname 建索引（legacy 与 core 是两张节点表，只能靠
// hostname 关联，见 coreapi/agent_commands.go 的 AgentResolveNodeIDByHostname）。
const coreByHost = computed(() => {
  const m = new Map()
  for (const o of overviews.value) m.set(o.hostname, o)
  return m
})

// 每台 legacy 节点挂上它的核心 VM（通过 core 节点 id 关联）。
const vmsByCoreNode = computed(() => {
  const m = new Map()
  for (const v of vms.value) {
    if (!m.has(v.node_id)) m.set(v.node_id, [])
    m.get(v.node_id).push(v)
  }
  return m
})

// 地图数据：合并 legacy（region/status/水位）+ core（vl_count/utilization）
const mapNodes = computed(() => nodes.value.map(n => {
  const core = coreByHost.value.get(n.hostname)
  const vms = core ? (vmsByCoreNode.value.get(core.id) || []) : []
  return {
    key: n.id,
    hostname: n.hostname,
    region: n.region,
    status: n.status,
    watermarks: nodeWatermarks(core ? { ...n, utilization: core.utilization } : n),
    vms,
  }
}))

const selectedNodeData = computed(() => {
  if (!selectedNode.value) return null
  return mapNodes.value.find(n => n.key === selectedNode.value) || null
})

function selectNode(key) {
  selectedNode.value = selectedNode.value === key ? '' : key
}
function openVM(id) { router.push('/vms?focus=' + id) }
const vmStateZh = (s) => ({
  running: '运行中', stopped: '已关机', creating: '创建中', error: '异常',
  resizing: '变配中', migrating: '迁移中', recycling: '回收站', starting: '启动中',
}[s] || s || '—')

// 水位 Top3（map 卡同源数据：四维取最大）。
const topNodes = computed(() =>
  nodes.value
    .map(n => {
      const w = nodeWatermarks(coreByHost.value.get(n.hostname) || n)
      return {
        id: n.id, hostname: n.hostname, status: n.status,
        util: Math.max(w.cpu, w.memory, w.disk, w.bandwidth),
      }
    })
    .filter(n => n.status === 'online' && n.util > 0)
    .sort((a, b) => b.util - a.util)
    .slice(0, 3))
// 主控自监控是否拿到有效数据：模板用它区分「正常 / 有限数据」标签。
const ctrlOk = computed(() => !!(ctrl.value && ctrl.value.process && ctrl.value.process.go_version))
const rssClass = computed(() => {
  if (!ctrl.value) return 'wm-ok'
  const mb = ctrl.value.process.rss_mb, cpu = ctrl.value.process.num_cpu
  const per = cpu > 0 ? (mb * 1024 * 1024) / (cpu * 4 * 1024 * 1024 * 1024) : 0   // RSS / (核数×4GB)
  return pctClass(per * 100)
})
const rssBar = computed(() => {
  if (!ctrl.value || ctrl.value.process.rss_mb < 0) return '0%'
  const mb = ctrl.value.process.rss_mb, cpu = ctrl.value.process.num_cpu
  const per = cpu > 0 ? (mb * 1024 * 1024) / (cpu * 4 * 1024 * 1024 * 1024) : 0
  return barPct(per * 100)
})
const uptimeZh = (s) => {
  if (!s || s < 0) return '—'
  const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600)
  return d > 0 ? `${d} 天 ${h} 小时` : `${h} 小时`
}
const vmCount = (k) => (summary.value.vms ? (summary.value.vms[k === 'total' ? 'total' : k] ?? '—') : '—')
const pinXY = regionXY

const nodeMeters = (n) => {
  const core = coreByHost.value.get(n.hostname)
  const w = nodeWatermarks(core ? { ...n, utilization: core.utilization } : n)
  return [
    { key: 'cpu', label: 'vCPU', v: w.cpu },
    { key: 'mem', label: '内存', v: w.memory },
    { key: 'disk', label: '磁盘', v: w.disk },
    { key: 'bw', label: '带宽', v: w.bandwidth },
  ]
}
// 节点卡片上的虚拟机台数：core 概览优先（legacy 无该字段）。
const nodeVMCount = (n) => {
  const core = coreByHost.value.get(n.hostname)
  return core && core.vm_count != null ? core.vm_count : '—'
}
const refreshedAgo = computed(() => {
  if (!lastRefresh.value) return '加载中'
  const s = Math.round((Date.now() - lastRefresh.value) / 1000)
  return s < 3 ? '已刷新 · 每 4 秒自动' : `${s} 秒前刷新 · 每 4 秒自动`
})

async function refreshAll() {
  try {
    const [ns, ps, al, sum, cp, ov, vmList] = await Promise.all([
      api.get('/api/v1/nodes'),
      api.get('/api/v1/pools'),
      api.get('/api/v1/alerts'),
      // 新架构聚合（12 模块数据面）；coreapi 未挂载时静默降级
      api.get('/api/v1/dashboard/summary').catch(() => ({})),
      // 主控自监控（v0.2.2 新增）；旧主控 404 时静默降级
      api.get('/api/v1/control-plane/status').catch(() => null),
      // core 节点概览：vm_count + utilization（legacy 节点表没有这些字段）
      api.list('/api/v1/node-overviews').catch(() => []),
      // core 虚拟机列表：供地图按节点展示 + 点击查看详情
      api.list('/api/v1/vms').catch(() => []),
    ])
    nodes.value = ns || []; pools.value = ps || []; alerts.value = al || []
    summary.value = sum || {}; ctrl.value = cp
    overviews.value = ov || []
    vms.value = vmList || []
    nodesLoaded.value = true
    lastRefresh.value = Date.now()
  } catch (e) { console.error(e) }
}

// 4s 自动轮询（上次已完成后才排下一次，不叠加请求）
let timer = null, running = false
async function tickOnce() {
  if (running) return
  running = true
  try { await refreshAll() } finally { running = false }
}
onMounted(() => {
  tickOnce()
  timer = setInterval(tickOnce, 4000)
})
onUnmounted(() => clearInterval(timer))
</script>
