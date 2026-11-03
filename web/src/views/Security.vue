<template>
  <h1>分布式安全组</h1>
  <p class="muted">规则由控制面全量下发，Agent 转换为 nftables（与 NAT 分链共存）；默认策略：无规则 = 放行。</p>

  <div class="card" style="max-width:640px;">
    <div class="label">绑定安全组到虚拟机（全量替换语义；变更后需保存下发）</div>
    <div class="form-row">
      <select v-model="vmId" style="min-width:240px">
        <option value="">选择虚拟机</option>
        <option v-for="v in vms" :key="v.id" :value="v.id">{{ v.name }}（{{ stateZh(v.state) }}）</option>
      </select>
      <button class="btn ghost" @click="loadBindings" :disabled="!vmId">重新读取</button>
    </div>
    <p class="muted" v-if="vmId">
      {{ loaded ? '当前绑定：' + (bound.length ? bound.map(g => g.name).join('、') : '无') : '已自动读取当前绑定' }}
    </p>
    <div class="form-row">
      <button class="btn warn" :disabled="!dirty || saving" @click="save" style="background:transparent;color:var(--warn);border:1px solid var(--warn);">
        {{ saving ? '保存中…' : (dirty ? '保存变更' : '已同步') }}
      </button>
      <span class="muted" v-if="dirty">所选与当前绑定不一致，点击下发（幂等键已携带）。</span>
    </div>
    <p class="err" v-if="err">{{ err }}</p>
  </div>

  <!-- 新建安全组 -->
  <div class="card" style="max-width:640px;margin-top:16px;">
    <div class="label">新建安全组（initial_rules：入 22/ICMP，可留空只建空组）</div>
    <div class="form-row">
      <input v-model="newForm.name" placeholder="组名 如 web-sg" style="width:160px" @keyup.enter="createGroup" />
      <input v-model="newForm.desc" placeholder="描述（可选）" style="min-width:240px" />
      <button class="btn" :disabled="creating || !newForm.name" @click="createGroup">{{ creating ? '创建中…' : '创建组' }}</button>
    </div>
    <p class="err" v-if="newErr">{{ newErr }}</p>
    <p class="muted">规则目前由控制面预置（默认组含 SSH/ICMP 入向）；per-rule 管理接口随后续版本开放。</p>
  </div>

  <h2>安全组与规则</h2>
  <div v-for="g in sortedGroups" :key="g.id" style="margin-bottom:14px;">
    <div class="card" style="padding:12px 16px;">
      <strong>{{ g.name }}</strong>
      <span class="tag gray" style="margin-left:10px;">{{ ruleCount(g.id) }} 条规则</span>
      <span class="mono muted" style="margin-left:10px;">{{ short(g.id) }} · v{{ g.version || '—' }}</span>
      <label v-if="vmId" style="float:right;font-size:13px;cursor:pointer;">
        <input type="checkbox" :value="g.id" v-model="picked" /> 绑定到所选 VM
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
  <p v-if="!groups.length" class="muted">暂无安全组。上方「新建安全组」创建首次需要的组。</p>
</template>

<script setup>
import { ref, computed, onMounted, watch } from 'vue'
import { api, pollTask, short } from '../api.js'
import { toastOk, toastErr, errText, vmStateZh as stateZh } from '../ui.js'

const groups = ref([]), rules = ref([]), vms = ref([])
const vmId = ref(''), bound = ref([]), loaded = ref(false), picked = ref([])
const saving = ref(false), err = ref('')
const creating = ref(false), newErr = ref('')
const newForm = ref({ name: '', desc: '' })

const sortedGroups = computed(() =>
  [...groups.value].sort((a, b) => (a.name === 'default' ? -1 : b.name === 'default' ? 1 : 0)))
const ruleCount = (gid) => rules.value.filter(r => r.group_id === gid).length
const rulesFor = (gid) => rules.value.filter(r => r.group_id === gid)
// 保存按钮联动：与当前绑定的集合差异
const dirty = computed(() => {
  if (!loaded.value) return false
  const now = [...picked.value].sort().join(',')
  const cur = bound.value.map(g => g.id).sort().join(',')
  return now !== cur
})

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
  } catch (e) { err.value = errText(e, '读取绑定失败'); toastErr(err.value) }
}
// 选中 VM 即自动读取绑定
watch(vmId, () => {
  loaded.value = false; bound.value = []; picked.value = []
  if (vmId.value) loadBindings()
})

async function save() {
  saving.value = true; err.value = ''
  try {
    const { task_id } = await api.put(`/api/v1/vms/${vmId.value}/security-groups`,
      { security_group_ids: picked.value })
    toastOk('绑定变更已下发')
    pollTask(task_id).then(() => { loadBindings(); load() })
      .catch((e) => toastErr('绑定下发失败：' + errText(e, '任务失败')))
  } catch (e) { err.value = errText(e, '保存失败'); toastErr(err.value) } finally { saving.value = false }
}

async function createGroup() {
  creating.value = true; newErr.value = ''
  try {
    const body = { name: newForm.value.name }
    if (newForm.value.desc) body.description = newForm.value.desc
    await api.post('/api/v1/security-groups', body)
    toastOk(`安全组「${newForm.value.name}」已创建`)
    newForm.value = { name: '', desc: '' }
    await load()
  } catch (e) { newErr.value = errText(e, '创建失败'); toastErr(newErr.value) } finally { creating.value = false }
}

onMounted(load)
</script>
