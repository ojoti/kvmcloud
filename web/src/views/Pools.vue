<template>
  <h1>共享带宽池</h1>
  <p class="muted">
    共享带宽池 = 把一大块带宽集中起来，让多台虚拟机按需借用：平时各家只用保障的那点带宽，
    空闲带宽谁忙谁借，用完归还。适合"整体流量不大、但偶尔要冲高"的场景。
  </p>
  <div class="card" style="max-width:640px;">
    <div class="label">新建共享池</div>
    <div class="form-row">
      <input v-model="form.tenant_name" placeholder="租户" style="width:110px" />
      <input v-model="form.name" placeholder="池名称" style="width:150px" />
      <input v-model.number="form.total_capacity_kbps" type="number" min="1" placeholder="总带宽（Kbps）" style="width:140px" title="例如 100000 Kbps = 100 Mbps。Kpbs ÷1000=Mbps，÷8000=MB/秒" />
      <button class="btn" :disabled="creating" @click="create">{{ creating ? '创建中…' : '创建' }}</button>
    </div>
    <p class="muted" style="margin-top:6px;">单位提示：100000 Kbps = 100 Mbps ≈ 最高每秒传输 12.5 MB。</p>
    <p class="err" v-if="error">{{ error }}</p>
  </div>

  <table v-if="pools.length" style="margin-top:20px;">
    <thead><tr><th>名称</th><th>租户</th><th>总带宽</th><th>已保底分配</th><th>当前被借用</th><th>可借余量</th></tr></thead>
    <tbody>
      <tr v-for="p in pools" :key="p.id">
        <td>{{ p.name }}</td>
        <td class="mono">{{ short(p.tenant_id) }}</td>
        <td class="mono">{{ fmtKbps(p.total_capacity_kbps) }}</td>
        <td class="mono" title="各虚拟机保底带宽之和，这部分不参与借用">{{ fmtKbps(p.allocated_min_kbps) }}</td>
        <td class="mono">{{ fmtKbps(p.current_borrowed_kbps) }}</td>
        <td class="mono">{{ fmtKbps(avail(p)) }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无共享池。上方先创建一个，之后创建虚拟机选择它即可参与借用。</p>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api, fmtKbps, short } from '../api.js'
import { toastOk, toastErr, errText } from '../ui.js'

const pools = ref([]), creating = ref(false), error = ref('')
const form = ref({ tenant_name: 'default', name: '', total_capacity_kbps: 100000 })

const avail = (p) => p.total_capacity_kbps - p.allocated_min_kbps - p.current_borrowed_kbps

async function load() { pools.value = await api.get('/api/v1/pools') || [] }
async function create() {
  creating.value = true; error.value = ''
  try {
    await api.post('/api/v1/pools', form.value)
    toastOk(`共享池「${form.value.name}」已创建`)
    form.value.name = ''
    await load()
  } catch (e) {
    error.value = errText(e, '创建失败')
    toastErr(error.value)
  } finally { creating.value = false }
}
onMounted(load)
</script>
