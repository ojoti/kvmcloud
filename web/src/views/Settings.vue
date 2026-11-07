<template>
  <h1>系统设置</h1>
  <p class="muted" style="margin-bottom:12px;">
    控制台访问域名与 HTTPS 证书。证书保存后立即热生效（无需重启服务）；
    也可在主控 <span class="mono">/etc/cloud/control.env</span> 配置
    <span class="mono">CONTROL_TLS_CERT / CONTROL_TLS_KEY</span>（部署配置优先，配置后网页上传会被拒绝）。
  </p>

  <!-- ==================== 当前状态 ==================== -->
  <div class="card" style="max-width:760px;">
    <div class="label" style="margin-bottom:10px;">当前状态</div>
    <p v-if="loading" class="muted">加载中…</p>
    <template v-else>
      <p class="muted" style="margin-bottom:6px;">
        内置 HTTPS：
        <span class="tag" :class="tls.https_enabled ? 'ok' : ''">{{ tls.https_enabled ? '已启用' : '未启用' }}</span>
        <span v-if="tls.https_addr" class="mono" style="margin-left:8px;">{{ tls.https_addr }}</span>
        <span class="tag" style="margin-left:8px;">来源：{{ modeZh(tls.mode) }}</span>
      </p>
      <p class="muted" style="margin-bottom:6px;" v-if="tls.cert_domain">
        证书域名 <span class="mono">{{ tls.cert_domain }}</span>
        <span style="margin-left:8px;">签发者 <span class="mono">{{ tls.issuer || '—' }}</span></span>
        <span style="margin-left:8px;">
          有效期至 <span class="mono">{{ fmtDate(tls.not_after) }}</span>
          <span :class="tls.days_left <= 14 ? 'warn-text' : ''" style="margin-left:6px;">（剩 {{ tls.days_left }} 天）</span>
        </span>
      </p>
      <p class="muted" style="margin-bottom:6px;" v-if="tls.domain">访问域名：<span class="mono">{{ tls.domain }}</span></p>
      <p class="muted" v-if="!tls.https_enabled && tls.hint">{{ tls.hint }}</p>
      <p class="muted" v-if="tls.https_enabled">
        访问入口：<span class="mono">https://{{ tls.domain || tls.cert_domain || '你的域名' }}{{ tls.https_addr === ':443' ? '' : tls.https_addr }}</span>
        （原 <span class="mono">http://IP:8080</span> 仍可用）
      </p>
    </template>
    <div class="form-row" style="margin-top:10px;">
      <button class="btn ghost" style="padding:3px 10px;" @click="load">刷新</button>
    </div>
  </div>

  <!-- ==================== 上传证书 ==================== -->
  <div class="card" style="max-width:760px; margin-top:16px;">
    <div class="label" style="margin-bottom:10px;">上传证书（保存即热生效）</div>
    <div class="form-row">
      <input v-model="domain" placeholder="访问域名，如 panel.example.com（可留空）"
             style="min-width:340px" spellcheck="false" autocomplete="off" />
    </div>
    <div class="form-row">
      <textarea v-model="certPem" rows="5" placeholder="证书 PEM（fullchain，含中间链）"
                class="mono" style="min-width:340px;width:100%;font-size:12px;" spellcheck="false"></textarea>
    </div>
    <div class="form-row">
      <label class="btn ghost" style="cursor:pointer;">
        选择证书文件<input type="file" accept=".pem,.crt,.cer" style="display:none" @change="e => readFile(e, 'cert')" />
      </label>
      <span class="muted" v-if="certFile">已读取 {{ certFile }}</span>
    </div>
    <div class="form-row">
      <textarea v-model="keyPem" rows="4" placeholder="私钥 PEM（与证书配对）"
                class="mono" style="min-width:340px;width:100%;font-size:12px;" spellcheck="false"></textarea>
    </div>
    <div class="form-row">
      <label class="btn ghost" style="cursor:pointer;">
        选择私钥文件<input type="file" accept=".pem,.key" style="display:none" @change="e => readFile(e, 'key')" />
      </label>
      <span class="muted" v-if="keyFile">已读取 {{ keyFile }}</span>
    </div>
    <div class="form-row">
      <button class="btn" :disabled="saving || !certPem || !keyPem" @click="save">
        {{ saving ? '保存中…' : '保存并生效' }}
      </button>
      <span class="muted">私钥只保存在主控服务器（数据目录 tls/，权限 0600），不入数据库、不再回显。</span>
    </div>
    <p class="err" v-if="err">{{ err }}</p>
    <p class="muted" v-if="err && err.includes('tls_env_mode')">
      当前证书由 control.env 配置（CONTROL_TLS_CERT/CONTROL_TLS_KEY）；请直接修改该文件后重启服务。
    </p>
    <p class="warn-text" v-if="!isHttps">
      当前页面走 HTTP 明文：私钥会以明文经过网络，建议先经 SSH 隧道（ssh -L 8080:127.0.0.1:8080 root@主控IP）
      或改用 control.env 方式配置证书。
    </p>
  </div>

  <!-- ==================== 节点网络（NAT 模式） ==================== -->
  <div class="card" style="max-width:760px; margin-top:16px;">
    <div class="label" style="margin-bottom:10px;">节点网络（NAT 模式）</div>
    <p class="muted" style="font-size:13px;margin-top:0;">
      主机带公网 IP 时，用 NAT 模式把公网端口转发到虚拟机。
      保存后公网 IP 自动登记，端口转发页即可直接选用。
    </p>
    <div class="form-row">
      <select v-model="netNodeId" style="min-width:240px;" @change="loadNodeNetwork">
        <option value="">选择计算节点…</option>
        <option v-for="n in nodes" :key="n.id" :value="n.id">
          {{ n.hostname }}（{{ n.state || '—' }}）
        </option>
      </select>
      <button class="btn ghost" style="padding:3px 10px;" @click="loadNodes">刷新节点</button>
    </div>
    <template v-if="netNodeId">
      <div class="form-row">
        <label class="muted" style="display:flex;align-items:center;gap:6px;">
          <input type="radio" value="nat" v-model="netForm.mode" /> NAT（主机带公网 IP）
        </label>
        <label class="muted" style="display:flex;align-items:center;gap:6px;">
          <input type="radio" value="bridge" v-model="netForm.mode" /> 桥接（VM 直持地址）
        </label>
      </div>
      <div class="form-row">
        <input v-model="netForm.public_ip" placeholder="主机公网 IP，如 38.55.252.16"
               style="width:260px" spellcheck="false" />
        <input v-if="netForm.mode === 'nat'" v-model="netForm.wan_iface"
               placeholder="WAN 网卡，如 eth0" style="width:160px" spellcheck="false" />
      </div>
      <div class="form-row">
        <input v-model="netForm.description" placeholder="备注（可选，如 主出口）"
               style="width:320px" />
        <button class="btn" :disabled="savingNet" @click="saveNodeNetwork">
          {{ savingNet ? '保存中…' : '保存网络配置' }}
        </button>
      </div>
      <p class="muted" style="font-size:12px;">
        NAT 模式需主机开启 <span class="mono">net.ipv4.ip_forward=1</span>（安装器已配置，Agent 启动时也会自检）。
        WAN 网卡是主机承载该公网地址的网卡，可执行 <span class="mono">ip route get 1.1.1.1</span> 查看。
      </p>
      <div v-if="nodePublicIPs.length" style="margin-top:8px;">
        <div class="label" style="margin-bottom:6px;">该节点已登记的公网 IP</div>
        <p v-for="ip in nodePublicIPs" :key="ip.id" class="muted mono" style="font-size:12px;margin:2px 0;">
          {{ ip.address }}
          <span class="tag" :class="ip.state === 'active' ? 'ok' : 'bad'" style="margin-left:6px;">{{ ip.state }}</span>
          <span v-if="ip.description" style="margin-left:8px;">{{ ip.description }}</span>
        </p>
      </div>
      <p class="err" v-if="netErr">{{ netErr }}</p>
    </template>
    <p v-else class="muted" style="font-size:13px;">先接入一个计算节点，再配置它的 NAT 出口。</p>
  </div>

  <!-- ==================== API 对接密钥 ==================== -->
  <div class="card" style="max-width:760px; margin-top:16px;">
    <div class="label" style="margin-bottom:10px;">API 对接密钥</div>
    <p class="muted" style="font-size:13px;margin-top:0;">
      供外部系统（计费/监控/CMDB 等）调用 API 的 256 位密钥。请求头使用
      <span class="mono">Authorization: Bearer kc_...</span>。
      密钥只显示一次，库里只存摘要。
    </p>

    <!-- 新签发的密钥（仅显示一次） -->
    <div v-if="newKey" class="card" style="background:var(--panel-2);margin-bottom:12px;">
      <div class="label" style="color:var(--warn);">⚠ 请立即复制保存，关闭后无法再次查看</div>
      <pre class="code" style="margin:8px 0;word-break:break-all;">{{ newKey }}</pre>
      <div class="form-row" style="margin:0;">
        <button class="btn" @click="copyKey">一键复制</button>
        <button class="btn ghost" @click="newKey = ''">我已保存</button>
        <span class="muted" v-if="copied">已复制 ✓</span>
      </div>
    </div>

    <div class="form-row" style="margin-top:0;">
      <input v-model="keyName" placeholder="密钥名称，如 计费系统" style="width:200px" />
      <input v-model.number="keyTtlDays" type="number" min="1" max="730" placeholder="有效天数"
             style="width:110px" title="默认 365 天，最长 730 天" />
      <button class="btn" :disabled="creatingKey || !keyName.trim()" @click="createKey">
        {{ creatingKey ? '签发中…' : '签发密钥' }}
      </button>
      <button class="btn ghost" style="padding:3px 10px;" @click="loadKeys">刷新</button>
    </div>
    <p class="muted" style="font-size:12px;">
      默认授予只读权限（虚拟机/云盘/镜像/节点/计费/审计查询）；管理类权限不对接密钥开放。
    </p>

    <table v-if="keys.length" style="margin-top:8px;">
      <thead><tr>
        <th>名称</th><th>权限</th><th>有效期</th><th>最近使用</th><th>状态</th><th>操作</th>
      </tr></thead>
      <tbody>
        <tr v-for="k in keys" :key="k.id">
          <td>{{ k.name || '—' }}</td>
          <td class="mono" style="font-size:11px;">{{ scopeText(k.scopes) }}</td>
          <td class="mono" style="font-size:12px;">{{ fmtDate(k.expires_at) }}</td>
          <td class="mono" style="font-size:12px;">{{ k.last_used_at ? fmtDate(k.last_used_at) : '从未' }}</td>
          <td>
            <span class="tag" :class="k.revoked_at ? 'bad' : (isExpired(k) ? 'warn' : 'ok')">
              {{ k.revoked_at ? '已撤销' : (isExpired(k) ? '已过期' : '有效') }}
            </span>
          </td>
          <td>
            <button class="btn ghost" style="padding:2px 8px;font-size:12px;"
                    :disabled="!!k.revoked_at" @click="revokeKey(k)">撤销</button>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-else class="muted" style="font-size:13px;">还没有对接密钥。</p>
    <p class="err" v-if="keyErr">{{ keyErr }}</p>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api } from '../api.js'
import { toastOk, toastErr, errText, confirmDialog } from '../ui.js'

const loading = ref(true)
const tls = ref({})
const domain = ref('')
const certPem = ref('')
const keyPem = ref('')
const certFile = ref('')
const keyFile = ref('')
const saving = ref(false)
const err = ref('')
const isHttps = window.location.protocol === 'https:'

// ---- 节点网络（NAT） ----
const nodes = ref([])
const netNodeId = ref('')
const netForm = ref({ mode: 'nat', public_ip: '', wan_iface: '', description: '' })
const nodePublicIPs = ref([])
const savingNet = ref(false)
const netErr = ref('')

async function loadNodes() {
  try {
    // schedulable=1：排除 seed 的控制面占位节点（control-plane 不跑虚拟机，
    // 把公网 IP 登记到它上面会导致 NAT 转发下发不到真实主机）。
    const d = await api.list('/api/v1/node-overviews?schedulable=1')
    nodes.value = d && d.items ? d.items : (d || [])
    // 已选节点在新列表里不存在（例如被移除）时清空，避免后续请求打到错误节点。
    if (netNodeId.value && !nodes.value.some(n => n.id === netNodeId.value)) {
      netNodeId.value = ''
      nodePublicIPs.value = []
    }
    if (!netNodeId.value && nodes.value.length) {
      netNodeId.value = nodes.value[0].id
      await loadNodeNetwork()
    }
  } catch (e) {
    netErr.value = errText(e, '节点列表加载失败')
  }
}

async function loadNodeNetwork() {
  if (!netNodeId.value) return
  netErr.value = ''
  try {
    const d = await api.get(`/api/v1/nodes/${netNodeId.value}/network`)
    netForm.value = {
      mode: d.mode || 'nat',
      public_ip: d.public_ip || '',
      wan_iface: d.wan_iface || '',
      description: '',
    }
    // 备注回填：取该节点第一条已登记 IP 的描述
    const first = (d.public_ips || [])[0]
    if (first) netForm.value.description = first.description || ''
    nodePublicIPs.value = d.public_ips || []
  } catch (e) {
    netErr.value = errText(e, '网络配置加载失败')
  }
}

async function saveNodeNetwork() {
  savingNet.value = true
  netErr.value = ''
  try {
    const body = {
      mode: netForm.value.mode,
      public_ip: (netForm.value.public_ip || '').trim(),
      wan_iface: (netForm.value.wan_iface || '').trim(),
      description: (netForm.value.description || '').trim(),
    }
    const res = await api.put(`/api/v1/nodes/${netNodeId.value}/network`, body)
    if (res.registered) {
      toastOk(`网络配置已保存，公网 IP ${res.public_ip} 已登记`)
    } else {
      toastOk('网络配置已保存')
    }
    await loadNodeNetwork()
  } catch (e) {
    netErr.value = errText(e, '保存失败')
    toastErr(netErr.value)
  } finally {
    savingNet.value = false
  }
}

// ---- API 对接密钥 ----
const keys = ref([])
const keyName = ref('')
const keyTtlDays = ref(365)
const newKey = ref('')
const creatingKey = ref(false)
const keyErr = ref('')
const copied = ref(false)

const isExpired = k => k.expires_at && new Date(k.expires_at) < new Date()

// scopeText 兼容三种形态：正常数组、后端误给 Postgres 数组字面量字符串、
// 缺失/其他类型。渲染函数里绝不能假设是数组——一旦抛异常整个页面白屏
// （v0.9.4 的对接密钥黑屏就是 .join 打在字符串上）。
function scopeText(v) {
  if (Array.isArray(v)) return v.join(' ')
  if (typeof v === 'string') {
    const s = v.trim().replace(/^\{|\}$/g, '')
    return s ? s.split(',').map(x => x.replace(/^"|"$/g, '').trim()).filter(Boolean).join(' ') : ''
  }
  return '—'
}

async function loadKeys() {
  try {
    const d = await api.list('/api/v1/api-keys')
    keys.value = d && d.items ? d.items : (d || [])
  } catch (e) {
    keyErr.value = errText(e, '密钥列表加载失败')
  }
}

async function createKey() {
  creatingKey.value = true
  keyErr.value = ''
  copied.value = false
  try {
    const days = Math.min(Math.max(Number(keyTtlDays.value) || 365, 1), 730)
    const res = await api.post('/api/v1/api-keys', {
      name: keyName.value.trim(), ttl_hours: days * 24,
    })
    newKey.value = res.key
    keyName.value = ''
    await loadKeys()
    toastOk('密钥已签发，请立即复制')
  } catch (e) {
    keyErr.value = errText(e, '签发失败')
    toastErr(keyErr.value)
  } finally {
    creatingKey.value = false
  }
}

async function copyKey() {
  try {
    await navigator.clipboard.writeText(newKey.value)
    copied.value = true
  } catch {
    toastErr('复制失败，请手动选择文本复制')
  }
}

async function revokeKey(k) {
  const go = await confirmDialog({
    title: '撤销对接密钥？',
    body: `撤销后「${k.name || k.id}」立即失效，调用方会收到 401。此操作不可恢复。`,
    danger: true, okText: '撤销',
  })
  if (!go) return
  try {
    await api.del(`/api/v1/api-keys/${k.id}`)
    toastOk('密钥已撤销')
    await loadKeys()
  } catch (e) {
    toastErr(errText(e, '撤销失败'))
  }
}

const modeZh = m => ({ none: '未配置', env: 'control.env', upload: '网页上传' }[m] || m || '—')
const fmtDate = s => (s ? new Date(s).toLocaleDateString('zh-CN', { year: 'numeric', month: '2-digit', day: '2-digit' }) : '—')

async function load() {
  loading.value = true
  try {
    tls.value = await api.get('/api/v1/settings/tls')
    if (tls.value.domain && !domain.value) domain.value = tls.value.domain
  } catch (e) {
    toastErr(errText(e, 'TLS 状态加载失败'))
  } finally {
    loading.value = false
  }
}

// readFile 文件选择 → FileReader 读入文本框（证书/私钥一般几十 KB 内）。
function readFile(ev, kind) {
  const f = ev.target.files && ev.target.files[0]
  if (!f) return
  const r = new FileReader()
  r.onload = () => {
    if (kind === 'cert') { certPem.value = String(r.result); certFile.value = f.name }
    else { keyPem.value = String(r.result); keyFile.value = f.name }
  }
  r.readAsText(f)
  ev.target.value = ''
}

async function save() {
  saving.value = true
  err.value = ''
  try {
    const st = await api.put('/api/v1/settings/tls', {
      domain: domain.value.trim(),
      cert_pem: certPem.value,
      key_pem: keyPem.value,
    })
    Object.assign(tls.value, st, { https_enabled: true })
    certPem.value = ''
    keyPem.value = ''
    certFile.value = ''
    keyFile.value = ''
    toastOk('证书已保存并热生效（无需重启）')
  } catch (e) {
    err.value = errText(e, '保存失败')
    toastErr(err.value)
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  load()
  loadKeys()
  loadNodes()
})
</script>
