<template>
  <svg class="worldmap" viewBox="0 0 800 400" fill="none">
    <rect class="wm-ocean" x="0" y="0" width="800" height="400" rx="10" />
    <!-- 网格（每 100px 一条，浅） -->
    <g class="wm-grid">
      <line x1="400" y1="0" x2="400" y2="400" />
      <line x1="0" y1="200" x2="800" y2="200" />
      <line v-for="i in 7" :key="'v'+i" :x1="i*100" y1="0" :x2="i*100" y2="400" opacity="0.5" />
      <line v-for="i in 3" :key="'h'+i" x1="0" :y1="i*100" x2="800" :y2="i*100" opacity="0.5" />
    </g>
    <!-- 世界轮廓：点阵（等距圆柱 Nylon 投影采样，无文本，低细节风格） -->
    <g class="wm-dots">
      <circle v-for="(d, i) in dots" :key="i" :cx="d[0]" :cy="d[1]" r="2.2" />
    </g>
    <!-- 节点点位：颜色 = 水位，大小 = 最高占用；未设置 region 的节点落在左下角默认位 -->
    <g class="wm-nodes">
      <g v-for="(p, i) in plotted" :key="i" class="wm-node"
         :class="p.cls" :transform="`translate(${p.x},${p.y})`"
         @mouseenter="hover = i" @mouseleave="hover = -1">
        <circle class="halo" :r="p.r + 4" />
        <circle class="dot" :r="p.r" />
      </g>
    </g>
  </svg>
  <!-- 文本（HTML 层，避免 SVG 文本字体不一致） -->
  <div v-if="hover >= 0" class="wm-tip-text"
       :style="{ left: tipLeft, top: tipTop }">
    <div class="tt-host mono">{{ plotted[hover].hostname }}</div>
    <div class="tt-region">{{ plotted[hover].regionZh }}</div>
    <div class="tt-line">vCPU <b>{{ Math.round(plotted[hover].util.cpu * 100) }}%</b>
      · 内存 <b>{{ Math.round(plotted[hover].util.memory * 100) }}%</b>
      · 磁盘 <b>{{ Math.round(plotted[hover].util.disk * 100) }}%</b>
      · 带宽 <b>{{ Math.round(plotted[hover].util.bandwidth * 100) }}%</b></div>
    <div class="tt-line">虚拟机 {{ plotted[hover].vmCount }} 台 · {{ plotted[hover].stateZh }}</div>
  </div>
</template>

<script setup>
import { ref, computed } from 'vue'
import { wmClass } from '../api.js'
import { onlineStateZh, regionZh, regionXY } from '../ui.js'

const props = defineProps({ nodes: { type: Array, default: () => [] } })
const hover = ref(-1)

// 世界轮廓点阵：低细节等距圆柱投影近似（IPv4 大块陆地形状，手绘栅格，无数量表依赖）。
// 每行一条“大陆带”：[yCenter, xStart..xEnd, 步长]（viewBox 800x400）。太平洋留白。
const LAND_BANDS = [
  [22, [[300, 395], [430, 505], [555, 585]]],        // 格陵兰+北欧+俄北
  [32, [[70, 130], [185, 305], [340, 520], [560, 640]]],  // 加拿大/阿拉斯加/欧亚
  [42, [[80, 135], [200, 240], [255, 350], [360, 555], [570, 660]]],
  [52, [[90, 140], [210, 250], [270, 330], [345, 550], [575, 655]]],
  [62, [[95, 145], [215, 340], [350, 545], [585, 650]]],   // 美国/中美/欧/俄/中
  [72, [[110, 150], [225, 265], [285, 330], [345, 480], [500, 560], [585, 645]]],
  [82, [[120, 255], [340, 420], [445, 470], [555, 660]]],  // 墨西哥/北非/中东/亚
  [92, [[125, 245], [300, 350], [365, 430], [520, 620], [650, 680]]], // 中美/西非/南亚
  [102, [[130, 230], [310, 360], [380, 430], [540, 640], [655, 675]]], // 南美北/非洲/东南亚
  [112, [[140, 220], [320, 365], [395, 430], [550, 630]]],
  [122, [[150, 215], [330, 370], [560, 620]]],        // 南美/南非/印尼
  [132, [[160, 210], [340, 365], [575, 615]]],
  [142, [[170, 205], [580, 610]]],                    // 南美尖/澳洲北
  [152, [[175, 200]]],
  [190, [[590, 635]]],                                // 澳洲南
  [200, [[595, 630]]],
  [215, [[600, 625]]],                                // 新西兰方向
  [230, [[615, 630]]],
]
// 展开成点阵（步长 15px），带端点内收
const dots = computed(() => {
  const out = []
  for (const [y, bands] of LAND_BANDS) {
    for (const [a, b] of bands) {
      for (let x = a; x <= b; x += 15) out.push([x, y])
    }
  }
  return out
})

// 节点定位：占用最高维度决定点半径；水位等级决定颜色 class。
// 未设置 region → 无坐标，统一堆到左下角图例位（60,340），悬浮仍可查看。
const FALLBACK_X = 60, FALLBACK_Y = 340
const plotted = computed(() => props.nodes.map(n => {
  const xy = regionXY(n.region)
  const u = n.watermarks || {}
  const maxU = Math.max(u.cpu || 0, u.mem || 0, u.disk || 0, u.bw || 0)
  const cls = wmClass(maxU)
  return {
    x: xy ? xy.x : FALLBACK_X,
    y: xy ? xy.y : FALLBACK_Y,
    r: 4 + Math.min(maxU * 10, 10),
    cls,
    hostname: n.hostname,
    regionZh: regionZh(n.region) || '位置未设置',
    stateZh: onlineStateZh(n.status),
    vmCount: n.vm_count != null ? n.vm_count : null,
    util: {
      cpu: u.cpu || 0, mem: u.mem || 0, disk: u.disk || 0, bandwidth: u.bw || 0,
    },
  }
}))

const tipLeft = computed(() => {
  if (hover.value < 0) return 0
  const p = plotted.value[hover.value]
  // 百分比定位（地图容器等比例缩放 SVG：x/800*100%）
  const pct = Math.min(Math.max((p.x / 800) * 100, 8), 72)
  return pct + '%'
})
const tipTop = computed(() => {
  if (hover.value < 0) return 0
  const p = plotted.value[hover.value]
  const pct = Math.min(Math.max((p.y / 400) * 100, 10), 85)
  return pct + '%'
})
</script>
