<template>
  <h1>端口转发（单 IP NAT）</h1>
  <p class="muted">映射由控制面存储并下发事件，Agent 侧 nftables 全量收敛（与 TC 限速分层共存，互不破坏）。</p>

  <div class="card" style="max-width:760px;">
    <div class="label">新建映射</div>
    <div class="form-row">
      <select v-model="form.vm_id" style="min-width:220px">
        <option value="">选择虚拟机</option>
        <option v-for="v in vms" :key="v.id" :value="v.id">{{ v.name }}（{{ v.state }}）</option>
      </select>
      <select v-model="form.protocol" style="width:90px">
        <option value="tcp">tcp</option>
        <option value="udp">udp</option>
      </select>
      <input v-model.number="form.external_port" type="number" min="1" max="65535" placeholder="外部端口" style="width:110px" />
      <input v-model.number="form.internal_port" type="number" min="1" max="65535" placeholder="内部端口" style="width:110px" />
      <input v-model="form.public_ip_id" placeholder="公网 IP ID（uuid，由运维登记）" style="width:300px" />
      <button class="btn" :disabled="creating || !form.vm_id || !form.public_ip_id" @click="create">创建</button>
    </div>
    <p class="warn-text">公网 IP 目前由运维在平台侧登记（public_ips）；端口占用将返回 resource_conflict。</p>
    <p class="err" v-if="err">{{ err }}</p>
  </div>

  <h2>映射列表</h2>
  <table v-if="rows.length">
    <thead><tr><th>虚拟机</th><th>公网地址</th><th>协议</th><th>外部端口</th><th>内部端口</th><th>状态</th></tr></thead>
    <tbody>
      <tr v-for="r in rows" :key="r.id">
        <td class="mono">{{ vmName(r.vm_id) }}</td>
        <td class="mono">{{ r.public_address || '—' }}</td>
        <td><span class="tag gray">{{ r.protocol }}</span></td>
        <td class="mono">{{ r.external_port }}</td>
        <td class="mono">{{ r.internal_port }}</td>
        <td><span class="tag" :class="r.state === 'active' ? 'ok' : r.state === 'pending' ? 'gray' : 'warn'">{{ r.state }}</span></td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">选择上方虚拟机查看映射；暂无数据。</p>
</template>

<script setup>
import { ref, onMounted, watch } from 'vue'
import { api, pollTask, short } from '../api.js'

const vms = ref([]), rows = ref([])
const creating = ref(false), err = ref('')
const form = ref({ vm_id: '', protocol: 'tcp', external_port: null, internal_port: null, public_ip_id: '' })

const vmName = (id) => {
  const v = vms.value.find(x => x.id === id)
  return v ? v.name : short(id)
}

async function loadVMs() {
  vms.value = await api.list('/api/v1/vms')
}
async function loadRows() {
  if (!form.value.vm_id) { rows.value = []; return }
  rows.value = await api.list(`/api/v1/vms/${form.value.vm_id}/port-forwardings`)
}

async function create() {
  creating.value = true; err.value = ''
  try {
    const { task_id } = await api.post(`/api/v1/vms/${form.value.vm_id}/port-forwardings`, {
      public_ip_id: form.value.public_ip_id,
      protocol: form.value.protocol,
      external_port: form.value.external_port,
      internal_port: form.value.internal_port,
    })
    pollTask(task_id).then(() => loadRows())
    form.value.external_port = null
    form.value.internal_port = null
    await loadRows()
  } catch (e) {
    err.value = e.code === 'resource_conflict' ? '端口已被占用（resource_conflict）' : e.message
  } finally { creating.value = false }
}

watch(() => form.value.vm_id, loadRows)
onMounted(loadVMs)
</script>
