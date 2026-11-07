<template>
  <h1>端口转发</h1>
  <p class="muted">
    虚拟机在"内网"里，外面不能直接访问。端口转发就像是门卫登记：<b>把公网 IP 的某个门口（端口），
    引到某台虚拟机的某个端口</b>。例如把公网 8022 引到机器的 22 端口，就能用「公网 IP:8022」远程登录这台机器。
  </p>

  <div class="card" style="max-width:860px;">
    <div class="label">新建转发规则</div>
    <div class="form-row">
      <select v-model="form.vm_id" style="min-width:220px">
        <option value="">选择虚拟机</option>
        <option v-for="v in vms" :key="v.id" :value="v.id">{{ v.name }}（{{ stateZh(v.state) }}）</option>
      </select>
      <select v-model="form.protocol" style="width:90px" title="不确定就选 tcp，常见的网页/SSH 都是 tcp">
        <option value="tcp">tcp</option>
        <option value="udp">udp</option>
      </select>
      <input v-model.number="form.external_port" type="number" min="1" max="65535" placeholder="公网端口" style="width:110px" title="外面访问用的端口，1~65535" />
      <input v-model.number="form.internal_port" type="number" min="1" max="65535" placeholder="虚拟机端口" style="width:110px" title="机器里服务实际监听的端口" />
      <select v-model="form.public_ip_id" style="min-width:280px" title="公网 IP 需管理员先在平台登记">
        <option value="">选择公网 IP（管理员登记）</option>
        <option v-for="ip in publicIps" :key="ip.id" :value="ip.id">
          {{ ip.address || short(ip.id) }}{{ ip.description ? ' · ' + ip.description : '' }}
        </option>
      </select>
      <button class="btn" :disabled="creating || !form.vm_id || !form.public_ip_id
        || !form.external_port || !form.internal_port" @click="create">{{ creating ? '创建中…' : '创建' }}</button>
    </div>
    <p class="warn-text" v-if="!publicIps.length">
      还没有可选的公网 IP。请到
      <RouterLink to="/settings" style="text-decoration:underline;">系统设置 → 节点网络</RouterLink>
      为承载公网 IP 的节点填写 NAT 配置并保存（会自动登记公网 IP），然后回到本页。
      如端口已被其他规则占用，创建时会提示。
    </p>
    <p class="err" v-if="err">{{ err }}</p>
  </div>

  <h2>转发规则列表{{ form.vm_id ? ' — ' + vmName(form.vm_id) : '' }}</h2>
  <table v-if="rows.length">
    <thead><tr><th>虚拟机</th><th>公网地址</th><th>协议</th><th>公网端口</th><th>虚拟机端口</th><th>状态</th><th>操作</th></tr></thead>
    <tbody>
      <tr v-for="r in rows" :key="r.id">
        <td class="mono">{{ vmName(r.vm_id) }}</td>
        <td class="mono">{{ r.public_address || '—' }}</td>
        <td><span class="tag gray">{{ r.protocol }}</span></td>
        <td class="mono">{{ r.external_port }}</td>
        <td class="mono">→ {{ r.internal_port }}</td>
        <td><span class="tag" :class="r.state === 'active' ? 'ok' : r.state === 'pending' ? 'gray' : 'warn'">{{ natStateZh(r.state) }}</span></td>
        <td><button class="btn ghost" @click="del(r)">删除</button></td>
      </tr>
    </tbody>
  </table>
  <p v-else-if="form.vm_id" class="muted">该虚拟机暂无映射。</p>
  <p v-else class="muted">选择虚拟机查看映射（选中即自动加载）。</p>
</template>

<script setup>
import { ref, onMounted, watch } from 'vue'
import { api, pollTask, short } from '../api.js'
import { toastOk, toastErr, confirmDialog, errText, vmStateZh as stateZh, natStateZh } from '../ui.js'

const vms = ref([]), rows = ref([]), publicIps = ref([])
const creating = ref(false), err = ref('')
const form = ref({ vm_id: '', protocol: 'tcp', external_port: null, internal_port: null, public_ip_id: '' })

const vmName = (id) => {
  const v = vms.value.find(x => x.id === id)
  return v ? v.name : short(id)
}

async function loadVMs() {
  vms.value = await api.list('/api/v1/vms')
}
async function loadPublicIps() {
  // 公网 IP 列表：接口缺失或为空时静默降级（保持手填入口语义）
  try {
    publicIps.value = await api.list('/api/v1/public-ips')
  } catch { publicIps.value = [] }
}
async function loadRows() {
  if (!form.value.vm_id) { rows.value = []; return }
  try {
    rows.value = await api.list(`/api/v1/vms/${form.value.vm_id}/port-forwardings`)
  } catch (e) { rows.value = []; err.value = errText(e, '读取映射失败') }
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
    toastOk('映射创建任务已提交')
    pollTask(task_id).then(() => { loadRows(); toastOk('映射已生效') })
      .catch((e) => toastErr('映射下发失败：' + errText(e, '任务失败')))
    form.value.external_port = null
    form.value.internal_port = null
    await loadRows()
  } catch (e) {
    err.value = e.code === 'resource_conflict' ? '这个公网端口已被其他转发规则占用，换一个端口试试' : errText(e, '创建失败')
    toastErr(err.value)
  } finally { creating.value = false }
}

async function del(r) {
  const go = await confirmDialog({
    title: '删除转发规则？',
    body: `删除后，通过「公网 IP:${r.external_port}」访问 ${vmName(r.vm_id)} 的方式立即失效。`,
    danger: true, okText: '删除',
  })
  if (!go) return
  try {
    await api.del(`/api/v1/vms/${r.vm_id}/port-forwardings/${r.id}`)
    toastOk('转发规则已删除')
    await loadRows()
  } catch (e) {
    err.value = errText(e, '删除失败')
    toastErr(err.value)
  }
}

watch(() => form.value.vm_id, loadRows)
onMounted(() => { loadVMs(); loadPublicIps() })
</script>
