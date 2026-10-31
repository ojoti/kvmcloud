<template>
  <h1>分布式安全组</h1>
  <p class="muted">规则由控制面全量下发，Agent 转换为 nftables（与 NAT 分链共存）；默认策略：无规则 = 放行。</p>

  <div class="card" style="max-width:640px;">
    <div class="label">绑定安全组到虚拟机（全量替换语义；Idempotency-Key 自动携带）</div>
    <div class="form-row">
      <select v-model="vmId" style="min-width:240px">
        <option value="">选择虚拟机</option>
        <option v-for="v in vms" :key="v.id" :value="v.id">{{ v.name }}（{{ v.state }}）</option>
      </select>
      <button class="btn ghost" @click="loadBindings" :disabled="!vmId">读取当前绑定</button>
    </div>
    <p class="muted" v-if="vmId && loaded">当前绑定：{{ bound.length ? bound.map(g => g.name).join('、') : '无' }}</p>
    <div class="form-row">
      <button class="btn" :disabled="!vmId || saving" @click="save">保存绑定</button>
    </div>
    <p class="err" v-if="err">{{ err }}</p>
  </div>

  <h2>安全组与规则</h2>
  <div v-for="g in groups" :key="g.id" style="margin-bottom:14px;">
    <div class="card" style="padding:12px 16px;">
      <strong>{{ g.name }}</strong>
      <span class="tag gray" style="margin-left:10px;">{{ g.rules }} 条规则</span>
      <span class="mono muted" style="margin-left:10px;">{{ short(g.id) }} · v{{ g.version || '—' }}</span>
      <label style="float:right;font-size:13px;cursor:pointer;">
        <input type="checkbox" :value="g.id" v-model="picked" /> 绑定
      </label>
    </div>
    <table v-if="rulesFor(g.id).length" style="margin-top:6px;">
      <thead><tr><th>方向</th><th>协议</th><th>EtherType</th><th>远端 CIDR</th><th>端口</th></tr></thead>
      <tbody>
        <tr v-for="(r, i) in rulesFor(g.id)" :key="i">
          <td><span class="tag" :class="r.direction === 'ingress' ? 'info' : 'purple'">{{ r.direction }}</span></td>
          <td class="mono">{{ r.protocol }}</td>
          <td class="mono">{{ r.ethertype }}</td>
          <td class="mono">{{ r.remote_cidr }}</td>
          <td class="mono">{{ r.port_from ? (r.port_from === r.port_to ? r.port_from : r.port_from + '-' + r.port_to) : 'any' }}</td>
        </tr>
      </tbody>
    </table>
  </div>
  <p v-if="!groups.length" class="muted">暂无安全组（由运维/后续接口创建）。</p>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api, pollTask, short } from '../api.js'

const groups = ref([]), rules = ref([]), vms = ref([])
const vmId = ref(''), bound = ref([]), loaded = ref(false), picked = ref([])
const saving = ref(false), err = ref('')

const rulesFor = (gid) => rules.value.filter(r => r.group_id === gid)

async function load() {
  const [gs, vs] = await Promise.all([
    api.get('/api/v1/security-groups'),
    api.list('/api/v1/vms'),
  ])
  groups.value = (gs && gs.groups) || []
  rules.value = (gs && gs.rules) || []
  vms.value = vs
}

async function loadBindings() {
  err.value = ''; loaded.value = false
  try {
    const data = await api.get(`/api/v1/vms/${vmId.value}/security-groups`)
    bound.value = (data && data.groups) || []
    picked.value = bound.value.map(g => g.id)
    loaded.value = true
  } catch (e) { err.value = e.message }
}

async function save() {
  saving.value = true; err.value = ''
  try {
    const { task_id } = await api.put(`/api/v1/vms/${vmId.value}/security-groups`,
      { security_group_ids: picked.value })
    pollTask(task_id).then(() => loadBindings())
    err.value = ''
  } catch (e) { err.value = e.message } finally { saving.value = false }
}

onMounted(load)
</script>
