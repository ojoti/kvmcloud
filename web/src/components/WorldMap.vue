<template>
  <div class="worldmap-wrap">
    <svg class="worldmap" viewBox="0 0 800 400" fill="none">
      <defs>
        <radialGradient id="wmGlobe" cx="50%" cy="45%" r="60%">
          <stop offset="0%" stop-color="#f8fbff" />
          <stop offset="70%" stop-color="#eaf4ff" />
          <stop offset="100%" stop-color="#daeafb" />
        </radialGradient>
        <filter id="wmGlow" x="-50%" y="-50%" width="200%" height="200%">
          <feGaussianBlur stdDeviation="3" result="b" />
          <feMerge><feMergeNode in="b" /><feMergeNode in="SourceGraphic" /></feMerge>
        </filter>
      </defs>

      <!-- 海洋（球面感渐变） -->
      <rect class="wm-ocean" x="0" y="0" width="800" height="400" rx="12" fill="url(#wmGlobe)" />
      <!-- 经纬网格 -->
      <g class="wm-grid">
        <line v-for="i in 7" :key="'v'+i" :x1="i*100" y1="0" :x2="i*100" y2="400" />
        <line v-for="i in 3" :key="'h'+i" x1="0" :y1="i*100" x2="800" :y2="i*100" />
        <line x1="0" y1="200" x2="800" y2="200" class="wm-equator" />
      </g>

      <!-- 陆地：真实世界轮廓栅格（world-atlas land-110m 等距圆柱采样） -->
      <g class="wm-land">
        <rect v-for="(d, i) in landRects" :key="i"
              :x="d[0]" :y="d[1]" :width="d[2]" :height="d[3]" rx="1" />
      </g>

      <!-- 节点：点击选中，展开该节点下的 VM -->
      <g class="wm-nodes">
        <g v-for="p in plotted" :key="p.key" class="wm-node"
           :class="[p.cls, { selected: selectedNode === p.key }]"
           :transform="`translate(${p.x},${p.y})`"
           @mouseenter="hover = p.key" @mouseleave="hover = ''"
           @click="$emit('select-node', p.key)">
          <circle class="halo" :r="p.r + 6" />
          <circle class="dot" :r="p.r" />
          <!-- 该节点下 VM 状态环：running / stopped / error 三段 -->
          <circle v-if="p.vmTotal" class="vm-ring"
                  :r="p.r + 3.5" :stroke-dasharray="p.ring" stroke-dashoffset="0"
                  transform="rotate(-90)" />
          <!-- VM 小点：绕节点环形分布 -->
          <circle v-for="(v, vi) in p.vms.slice(0, 12)" :key="v.id"
                  class="vm-dot" :class="v.state"
                  :cx="vmOffset(vi, p.vms.length).x" :cy="vmOffset(vi, p.vms.length).y" r="2.6" />
        </g>
      </g>
    </svg>

    <!-- 悬浮提示 -->
    <div v-if="hoverPlotted" class="wm-tip-text"
         :style="{ left: tipLeft, top: tipTop }">
      <div class="tt-host mono">{{ hoverPlotted.hostname }}</div>
      <div class="tt-region">{{ hoverPlotted.regionZh }} · {{ hoverPlotted.stateZh }}</div>
      <div class="tt-line">
        vCPU <b>{{ Math.round(hoverPlotted.util.cpu * 100) }}%</b>
        · 内存 <b>{{ Math.round(hoverPlotted.util.memory * 100) }}%</b>
        · 磁盘 <b>{{ Math.round(hoverPlotted.util.disk * 100) }}%</b>
        · 带宽 <b>{{ Math.round(hoverPlotted.util.bandwidth * 100) }}%</b>
      </div>
      <div class="tt-line">
        虚拟机 <b>{{ hoverPlotted.vmTotal }}</b> 台
        <template v-if="hoverPlotted.vmRunning">（运行 {{ hoverPlotted.vmRunning }}）</template>
        <span class="tt-hint">· 点击查看</span>
      </div>
    </div>

    <!-- 未定位节点侧栏 -->
    <div v-if="unlocated.length" class="wm-unlocated">
      <div class="wu-title">未设置位置（{{ unlocated.length }}）</div>
      <button v-for="n in unlocated" :key="n.key" class="wu-item"
              :class="{ selected: selectedNode === n.key }"
              @click="$emit('select-node', n.key)">
        {{ n.hostname }}<span v-if="n.vmTotal"> · {{ n.vmTotal }} 台</span>
      </button>
    </div>
  </div>
</template>

<script setup>
import { ref, computed } from 'vue'
import { wmClass } from '../api.js'
import { onlineStateZh, regionZh, regionXY } from '../ui.js'
import { LAND_BANDS } from '../landBands.js'

const props = defineProps({
  // nodes: [{ key, hostname, region, status, watermarks:{cpu,memory,disk,bandwidth}, vms:[] }]
  nodes: { type: Array, default: () => [] },
  selectedNode: { type: String, default: '' },
})
defineEmits(['select-node'])

const hover = ref('')

// 陆地栅格数据（真实 world-atlas 轮廓，见 src/landBands.js）
// 展开成矩形带：[x, y, w, h]（高度 6px，覆盖相邻两行之间）
const landRects = computed(() => {
  const out = []
  for (const [y, runs] of LAND_BANDS) {
    for (const [a, b] of runs) out.push([a, y - 3, b - a, 6])
  }
  return out
})

// VM 绕节点分布（最多 12 个；超过则只显示前 12）
function vmOffset(i, total) {
  const n = Math.min(total, 12)
  if (n <= 1) return { x: 0, y: -8 }
  const radius = 10 + Math.min(n, 12) * 0.55
  const angle = (i / n) * Math.PI * 2 - Math.PI / 2
  return { x: Math.cos(angle) * radius, y: Math.sin(angle) * radius }
}

const plotted = computed(() => props.nodes.map(n => {
  const xy = regionXY(n.region)
  const u = n.watermarks || {}
  const vms = n.vms || []
  const running = vms.filter(v => v.state === 'running').length
  const stopped = vms.filter(v => v.state === 'stopped').length
  const other = vms.length - running - stopped
  const circumference = 2 * Math.PI * (4 + Math.min(Math.max(
    u.cpu || 0, u.memory || 0, u.disk || 0, u.bandwidth || 0) * 10, 10) + 3.5)
  return {
    key: n.key,
    x: xy ? xy.x : -999,       // 无坐标的不画在地图上（走侧栏）
    y: xy ? xy.y : -999,
    located: !!xy,
    r: 4 + Math.min(Math.max(u.cpu || 0, u.memory || 0, u.disk || 0, u.bandwidth || 0) * 10, 10),
    cls: wmClass(Math.max(u.cpu || 0, u.memory || 0, u.disk || 0, u.bandwidth || 0)),
    hostname: n.hostname,
    regionZh: regionZh(n.region) || '位置未设置',
    stateZh: onlineStateZh(n.status),
    vmTotal: vms.length,
    vmRunning: running,
    vms,
    ring: vms.length
      ? `${(running / vms.length) * circumference} ${circumference}`
      : null,
    util: {
      cpu: u.cpu || 0, memory: u.memory || 0,
      disk: u.disk || 0, bandwidth: u.bandwidth || 0,
    },
  }
}))

// 已定位/未定位分离
const located = computed(() => plotted.value.filter(p => p.located))
const unlocated = computed(() => plotted.value.filter(p => !p.located))

const hoverPlotted = computed(() => plotted.value.find(p => p.key === hover.value) || null)

const tipLeft = computed(() => {
  const p = hoverPlotted.value
  if (!p) return 0
  const pct = Math.min(Math.max((p.x / 800) * 100, 6), 68)
  return pct + '%'
})
const tipTop = computed(() => {
  const p = hoverPlotted.value
  if (!p) return 0
  const pct = Math.min(Math.max((p.y / 400) * 100, 8), 82)
  return pct + '%'
})
</script>
