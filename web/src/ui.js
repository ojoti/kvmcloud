// UI 基础座：toast 通知、全局确认弹层、任务错误码翻译、差异确认。
// 自建轻量实现（未引入第三方库），供全部页面复用。
import { reactive } from 'vue'

// ---- toast：右上角堆叠，成功绿/失败红/信息蓝，自动消失 ----
const toasts = reactive([])
let toastSeq = 0
export function toastState() { return toasts }
export function toast(msg, type = 'info', ms = 4200) {
  const id = ++toastSeq
  toasts.push({ id, msg, type })
  setTimeout(() => {
    const i = toasts.findIndex(t => t.id === id)
    if (i >= 0) toasts.splice(i, 1)
  }, ms)
}
export const toastOk = (m, ms) => toast(m, 'ok', ms)
export const toastErr = (m, ms) => toast(m, 'err', ms || 6500)

// ---- 全局确认弹层（Promise 化）：支持 danger 强调 + 后果说明 ----
export const confirmState = reactive({ open: false, title: '', body: '', danger: false, okText: '确认' })
let confirmResolve = null
export function confirmDialog({ title = '请确认', body = '', danger = false, okText = '确认' } = {}) {
  confirmState.open = true
  confirmState.title = title
  confirmState.body = body
  confirmState.danger = danger
  confirmState.okText = okText
  return new Promise((resolve) => { confirmResolve = resolve })
}
export function confirmAnswer(yes) {
  confirmState.open = false
  if (confirmResolve) { confirmResolve(yes); confirmResolve = null }
}

// ---- 任务/请求错误文案翻译 ----
const CODE_ZH = {
  quota_exceeded: '租户配额不足',
  capacity_unavailable: '节点容量不足',
  image_source_unresolvable: '远端镜像源不可解析',
  vm_state: '虚拟机状态不允许此操作',
  not_found: '资源不存在',
  conflict: '资源状态冲突（可能已在处理中）',
  forbidden: '无权限执行此操作',
  unauthorized: '访问令牌无效或已过期',
  validation_failed: '参数校验失败',
  rate_limited: '请求过于频繁，请稍后重试',
  internal: '服务内部错误',
  timeout: '操作超时，可稍后在任务页查看结果',
  disk_shrink: '根盘不支持缩小',
  tera_bytes_root_disk: '根盘容量超出上限',
  node_offline: '目标节点离线',
  image_not_available: '镜像未就绪',
}
export function errText(e, fallbackPrefix) {
  if (!e) return ''
  const code = e.code || ''
  if (CODE_ZH[code]) {
    return CODE_ZH[code] + (code ? `（${code}）` : '')
  }
  const m = e.message || String(e)
  if (/HTTP \d+/.test(m)) return (fallbackPrefix || '请求失败') + '：' + m
  return m
}

// ---- 数值/字节显示 ----
export function mibToGib(mib) {
  const n = Number(mib) || 0
  return n % 1024 === 0 ? String(n / 1024) : (n / 1024).toFixed(1)
}
// 状态 → tag class；统一中文文案
const STATE_ZH = {
  running: '运行中', stopped: '已停止', creating: '创建中', error: '错误',
  resizing: '变配中', migrating: '迁移中', recycling: '回收中', adopting: '接入中',
  recreated: '已删除', deleted: '已删除',
}
export function vmStateZh(s) { return STATE_ZH[s] || s }
export function vmStateClass(s) {
  return { running: 'ok', error: 'bad', creating: 'gray', resizing: 'warn',
    migrating: 'warn', recycling: 'warn', adopting: 'info' }[s] || 'gray'
}
export function fmtTime(iso) {
  if (!iso) return '—'
  const d = new Date(iso)
  if (isNaN(d.getTime())) return iso
  return d.toLocaleString('zh-CN', { hour12: false })
}
