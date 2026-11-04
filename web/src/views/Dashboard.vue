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
        <span class="muted">点大小 = 最高水位；颜色 绿/黄/红 = 低/中/高占用</span>
      </div>
      <WorldMap v-if="nodes.length" :nodes="mapNodes" />
      <p v-else class="muted" style="padding:30px 0; text-align:center;">暂无节点 —— 接入节点后这里会显示全球分布</p>
    </div>

    <div class="ctrl-col">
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
        <span class="mono">· 虚拟机 {{ n.vm_count ?? '—' }} 台</span>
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
import { api, wmClass, pct, fmtKbps, fmtBytes } from '../api.js'
import { onlineStateZh, regionZh, regionXY } from '../ui.js'
import WorldMap from '../components/WorldMap.vue'

const nodes = ref([]), pools = ref([]), alerts = ref([])
const summary = ref({}), ctrl = ref(null)
const nodesLoaded = ref(false)
const lastRefresh = ref(null)
const online = computed(() => nodes.value.filter(n => n.status === 'online').length)
const total = computed(() => nodes.value.length)
const totalPoolCap = computed(() => pools.value.reduce((s, p) => s + p.total_capacity_kbps, 0))
const bar = (v) => Math.min(v * 100, 100) + '%'
const barPct = (v) => Math.min(Math.max(v, 0), 100) + '%'
const pctClass = (v) => (v >= 90 ? 'wm-bad' : v >= 75 ? 'wm-warn' : 'wm-ok')
// topNodes 最高水位前 3 的节点（map 卡同源数据：watermarks 四维取最大）。
const topNodes = computed(() =>
  nodes.value
    .map(n => ({
      id: n.id, hostname: n.hostname, status: n.status,
      util: Math.max(n.watermarks?.cpu || 0, n.watermarks?.mem || 0,
        n.watermarks?.disk || 0, n.watermarks?.bw || 0),
    }))
    .filter(n => n.status === 'online' && n.util > 0)
    .sort((a, b) => b.util - a.util)
    .slice(0, 3))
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

// 地图数据：区域未设置节点统一落在"数据中心"默认位（地图左下），仍悬浮可见
const mapNodes = computed(() => nodes.value)
const pinXY = regionXY

const nodeMeters = (n) => {
  const w = n.watermarks || {}
  return [
    { key: 'cpu', label: 'vCPU', v: w.cpu || 0 },
    { key: 'mem', label: '内存', v: w.mem || 0 },
    { key: 'disk', label: '磁盘', v: w.disk || 0 },
    { key: 'bw', label: '带宽', v: w.bw || 0 },
  ]
}
const refreshedAgo = computed(() => {
  if (!lastRefresh.value) return '加载中'
  const s = Math.round((Date.now() - lastRefresh.value) / 1000)
  return s < 3 ? '已刷新 · 每 4 秒自动' : `${s} 秒前刷新 · 每 4 秒自动`
})

async function refreshAll() {
  try {
    const [ns, ps, al, sum, cp] = await Promise.all([
      api.get('/api/v1/nodes'),
      api.get('/api/v1/pools'),
      api.get('/api/v1/alerts'),
      // 新架构聚合（12 模块数据面）；coreapi 未挂载时静默降级
      api.get('/api/v1/dashboard/summary').catch(() => ({})),
      // 主控自监控（v0.2.2 新增）；旧主控 404 时静默降级
      api.get('/api/v1/control-plane/status').catch(() => null),
    ])
    nodes.value = ns || []; pools.value = ps || []; alerts.value = al || []
    summary.value = sum || {}; ctrl.value = cp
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
