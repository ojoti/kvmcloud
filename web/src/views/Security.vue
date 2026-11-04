<template>
  <h1>安全组</h1>
  <p class="muted">
    安全组 = 虚拟机的门卫防火墙：决定哪些访问允许进来、哪些挡在门外。
    一个安全组是一组放行规则的集合，可同时绑到多台虚拟机；一台虚拟机也可以绑多个安全组（规则合并生效）。
  </p>

  <div class="card" style="max-width:640px;">
    <div class="label">把安全组绑到虚拟机</div>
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
      <span class="muted" v-if="dirty">勾选有变化，点击保存立即生效（可放心重复点击）。</span>
    </div>
    <p class="err" v-if="err">{{ err }}</p>
  </div>

  <!-- 新建安全组 -->
  <div class="card" style="max-width:640px;margin-top:16px;">
    <div class="label">新建安全组（新组默认自带 SSH 登录和 ping 放行规则，也可以建空组）</div>
    <div class="form-row">
      <input v-model="newForm.name" placeholder="组名 如 web-sg（网站用）" style="width:160px" @keyup.enter="createGroup" />
      <input v-model="newForm.desc" placeholder="描述（可选）" style="min-width:240px" />
      <button class="btn" :disabled="creating || !newForm.name" @click="createGroup">{{ creating ? '创建中…' : '创建组' }}</button>
    </div>
    <p class="err" v-if="newErr">{{ newErr }}</p>
    <p class="muted">组内规则目前由平台预置；逐条增删规则的能力将在后续版本开放。</p>
  </div>

  <h2>安全组与规则</h2>
  <div v-for="g in sortedGroups" :key="g.id" style="margin-bottom:14px;">
    <div class="card" style="padding:12px 16px;">
      <strong>{{ g.name }}</strong>
      <span class="tag gray" style="margin-left:10px;">{{ ruleCount(g.id) }} 条规则</span>
      <span class="mono muted" style="margin-left:10px;">{{ short(g.id) }} · v{{ g.version || '—' }}</span>
      <label v-if="vmId" style="float:right;font-size:13px;cursor:pointer;">
        <input type="checkbox" :value="g.id" v-model="picked" /> 绑定到所选虚拟机
      </label>
    </div>
    <table v-if="rulesFor(g.id).length" style="margin-top:6px;">
      <thead><tr><th>方向</th><th>协议</th><th>地址类型</th><th>来源地址段</th><th>端口</th></tr></thead>
      <tbody>
        <tr v-for="(r, i) in rulesFor(g.id)" :key="i">
          <td><span class="tag" :class="r.direction === 'ingress' ? 'info' : 'purple'">{{ r.direction === 'ingress' ? '入（放行访问进来）' : '出（允许访问出去）' }}</span></td>
          <td class="mono">{{ r.protocol }}</td>
          <td class="mono">{{ r.ethertype === 'IPv4' ? 'IPv4' : 'IPv6' }}</td>
          <td class="mono">{{ r.remote_cidr }}</td>
          <td class="mono">{{ r.port_from ? (r.port_from === r.port_to ? r.port_from : r.port_from + '-' + r.port_to) : '全部' }}</td>
        </tr>
      </tbody>
    </table>
  </div>
  <p v-if="!groups.length" class="muted">暂无安全组。先在上方「新建安全组」创建一个，再绑定到虚拟机。</p>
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
