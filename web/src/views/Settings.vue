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
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { api } from '../api.js'
import { toastOk, toastErr, errText } from '../ui.js'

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

onMounted(load)
</script>
