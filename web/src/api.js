// API 封装：鉴权头、幂等键、统一错误处理、任务轮询与格式化助手。
const BASE = ''

// ---- 控制台令牌（新架构 coreapi Bearer；legacy 端点忽略该头） ----
const TOKEN_KEY = 'kc_console_token'
export function getToken() { return localStorage.getItem(TOKEN_KEY) || '' }
export function setToken(t) { localStorage.setItem(TOKEN_KEY, (t || '').trim()) }
export function hasToken() { return !!getToken() }

let onUnauthorized = null
export function setUnauthorizedHandler(fn) { onUnauthorized = fn }

// ---- UUID v4：crypto.randomUUID 仅在安全上下文（HTTPS / localhost）可用，
// 用 IP + http 访问控制台时为 undefined，这里逐级降级到 getRandomValues，
// 再到 Math.random，保证幂等键始终能生成。
export function uuidv4() {
  const c = typeof crypto !== 'undefined' ? crypto : null
  if (c && typeof c.randomUUID === 'function') {
    try { return c.randomUUID() } catch { /* 继续降级 */ }
  }
  const b = new Uint8Array(16)
  if (c && typeof c.getRandomValues === 'function') {
    c.getRandomValues(b)
  } else {
    for (let i = 0; i < 16; i++) b[i] = Math.floor(Math.random() * 256)
  }
  b[6] = (b[6] & 0x0f) | 0x40   // version 4
  b[8] = (b[8] & 0x3f) | 0x80   // variant 10
  const h = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('')
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`
}

// ---- 幂等键适用范围 ----
// coreapi 用幂等键做写路径重放保护；但"响应里含密钥"的一次性请求服务端会
// 显式拒绝该头（400 secret_replay_not_supported）——幂等缓存一旦命中，会把
// 会话 token / 节点安装令牌原样重放给持有同一键的请求方。
// 因此登录、登出、接入令牌签发这几条路径必须不带幂等键。
const NO_IDEMPOTENCY = [
  /^\/api\/v1\/auth\//,                 // 登录返回会话 token
  /^\/api\/v1\/nodes\/install-token$/,  // 返回节点安装令牌
]
function needsIdempotencyKey(method, url) {
  if (method === 'GET' || method === 'HEAD') return false
  return !NO_IDEMPOTENCY.some((re) => re.test(url))
}

async function req(method, url, body) {
  const headers = {}
  if (body) headers['Content-Type'] = 'application/json'
  const t = getToken()
  if (t) headers['Authorization'] = 'Bearer ' + t
  if (needsIdempotencyKey(method, url)) {
    // coreapi 写路径强制幂等键；legacy 端点忽略该头，无副作用。
    headers['Idempotency-Key'] = uuidv4()
  }
  const resp = await fetch(BASE + url, {
    method,
    headers,
    body: body ? JSON.stringify(body) : undefined,
  })
  const text = await resp.text()
  let data = null
  try { data = text ? JSON.parse(text) : null } catch { data = { raw: text } }
  if (!resp.ok) {
    if (resp.status === 401 && onUnauthorized) onUnauthorized()
    // 兼容 legacy {error:"msg"} 与 coreapi {error:{code,message,request_id}}
    // v0.9.3：优先使用 message（人可读），code 单独挂在 err.code 供分类判断。
    const e = data && data.error
    const msg = (e && (e.message || e.code)) || (typeof e === 'string' ? e : null) ||
      (data && data.message) || `HTTP ${resp.status}`
    const err = new Error(msg)
    err.status = resp.status
    err.code = e && e.code
    err.data = data
    throw err
  }
  return data
}

export const api = {
  get: (url) => req('GET', url),
  post: (url, body) => req('POST', url, body),
  put: (url, body) => req('PUT', url, body),
  del: (url) => req('DELETE', url),
  // list 兼容 legacy 裸数组与 coreapi {items:[...]} 两种返回。
  list: async (url) => {
    const d = await req('GET', url)
    return (d && d.items) || d || []
  },
}

// ---- 任务轮询：1s 起指数退避至 5s，终态返回 ----
const TASK_TERMINAL = ['succeeded', 'failed', 'cancelled', 'unknown']
export function taskDone(state) { return TASK_TERMINAL.includes(state) }
export async function pollTask(taskId, onUpdate) {
  let delay = 1000
  for (;;) {
    const t = await api.get('/api/v1/tasks/' + taskId)
    if (onUpdate) onUpdate(t)
    if (taskDone(t.state)) return t
    await new Promise(r => setTimeout(r, delay))
    delay = Math.min(delay * 2, 5000)
  }
}

// ---- 格式化 ----
export function wmClass(v) {
  if (v >= 0.95) return 'wm-bad'
  if (v >= 0.9) return 'wm-warn'
  return 'wm-ok'
}
export function pct(v) { return (v * 100).toFixed(1) + '%' }
export function fmtKbps(k) {
  if (k >= 1_000_000) return (k / 1_000_000).toFixed(1) + ' Gbps'
  if (k >= 1_000) return (k / 1_000).toFixed(0) + ' Mbps'
  return k + ' Kbps'
}
export function fmtBytes(v) {
  const n = Number(v)
  if (!isFinite(n)) return String(v)
  const units = ['B', 'KB', 'MB', 'GB', 'TB', 'PB']
  let i = 0, x = n
  while (x >= 1000 && i < units.length - 1) { x /= 1000; i++ }
  return x.toFixed(x >= 100 || i === 0 ? 0 : 1) + ' ' + units[i]
}
export function fmtMinor(amount, currency) {
  return (Number(amount) / 100).toFixed(2) + ' ' + (currency || '')
}
export const short = (id) => (id || '').slice(0, 8)
// navigator.clipboard 同样要求安全上下文；http+IP 访问时降级到 execCommand。
export async function copyText(s) {
  if (navigator.clipboard && window.isSecureContext) {
    return navigator.clipboard.writeText(s)
  }
  const ta = document.createElement('textarea')
  ta.value = s
  ta.setAttribute('readonly', '')
  ta.style.position = 'fixed'
  ta.style.top = '-1000px'
  ta.style.opacity = '0'
  document.body.appendChild(ta)
  ta.select()
  try { document.execCommand('copy') } finally { document.body.removeChild(ta) }
}
export function secondsLeft(expiresAt) {
  return Math.max(0, Math.floor((new Date(expiresAt).getTime() - Date.now()) / 1000))
}
export function hhmmss(total) {
  const m = Math.floor(total / 60), s = total % 60
  return m > 0 ? `${m}分${String(s).padStart(2, '0')}秒` : `${s}秒`
}

// ---- 平台固定种子 UUID（coredb.MigrateCore 写入，部署内稳定） ----
export const PLATFORM_TENANT_ID = '00000000-0000-0000-0000-000000000000'
export const DEFAULT_NETWORK_ID = '00000000-0000-0000-0000-000000000003'
