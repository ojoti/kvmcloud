<template>
  <h1>资源水位告警</h1>
  <p class="muted">
    一台节点的 CPU、内存、磁盘或带宽被分配掉 90% 以上，说明快"挤满"了，这里会记下一条提醒。
    水位超高不代表已出故障，但继续开新虚拟机容易卡顿、超卖，建议尽快扩容或分流。
  </p>
  <table v-if="alerts.length">
    <thead><tr><th>时间</th><th>节点</th><th>资源</th><th>水位</th><th>已分配 / 物理总量</th><th>级别</th></tr></thead>
    <tbody>
      <tr v-for="a in alerts" :key="a.id">
        <td class="muted">{{ fmtTime(a.created_at) }}</td>
        <td class="mono">{{ short(a.node_id) }}</td>
        <td>{{ dimZh(a.dimension) }}</td>
        <td><span class="tag" :class="a.ratio >= 0.95 ? 'bad' : 'warn'">{{ pct(a.ratio) }}</span></td>
        <td class="mono">{{ a.allocated }} / {{ a.physical }}</td>
        <td><span class="tag" :class="a.severity === 'critical' ? 'bad' : 'warn'">{{ a.severity === 'critical' ? '严重（≥95%）' : '警告（≥90%）' }}</span></td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">一切正常，暂无告警。任一资源用到 90% 以上时才产生记录（同一问题 10 分钟内不重复提醒）。</p>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api, pct, short } from '../api.js'
import { fmtTime } from '../ui.js'

const alerts = ref([])
const dimZh = (d) => ({ cpu: 'CPU', mem: '内存', disk: '磁盘', bw: '带宽' }[d] || d)
onMounted(async () => { alerts.value = await api.get('/api/v1/alerts') || [] })
</script>
