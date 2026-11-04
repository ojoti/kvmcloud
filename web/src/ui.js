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
  vm_state_conflict: '虚拟机状态不允许此操作（需先停止/运行）',
  image_not_found_or_not_ready: '镜像不存在或未下载完成',
  reinstall_image_unavailable: '重装镜像不可用（未下载完成或不在镜像池）',
  unsupported_kind: '该操作暂不支持自动执行，请联系管理员',
  command_node_mismatch: '命令回报身份校验失败',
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
  // 任务/通用状态
  pending: '等待中', succeeded: '成功', failed: '失败', cancelled: '已取消',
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

// ---- 英文枚举 → 中文标签（各页面共用；仅改显示，不改提交值） ----
// 节点/通用上下线状态
export function onlineStateZh(s) { return { online: '在线', offline: '离线' }[s] || s }
// 任务类型（kind）：vm.create 等任务码 → 人话
const KIND_ZH = {
  'vm.create': '创建虚拟机', 'vm.bandwidth': '调整带宽', 'vm.nat': '端口转发',
  'vm.security': '安全组变更', 'vm.resize': '在线变配', 'vm.adopt': '节点接入',
  'vm.scan': '节点扫描', 'vm.migrate': '热迁移', 'vm.recycle': '移入回收站',
  'vm.restore': '回收站恢复', 'vm.purge': '彻底清除', 'volume.snapshot': '云盘快照',
  'image.pull': '下载镜像', 'image.source.sync': '同步镜像源',
}
export function taskKindZh(k) { return KIND_ZH[k] || k }
// 审计动作：vms.create 等动作码 → 人话
const ACTION_ZH = {
  'vms.create': '创建虚拟机', 'vms.delete': '删除虚拟机', 'vms.restore': '恢复虚拟机',
  'vms.power': '电源操作', 'vms.reset-password': '重置密码', 'vms.reinstall': '重装系统',
  'vms.resize': '在线变配', 'vms.migrate': '热迁移', 'vms.bandwidth': '调整带宽',
  'vms.port-forwardings': '端口转发', 'vms.security-groups': '安全组变更',
  'volumes.create': '创建云盘', 'volumes.snapshots': '创建快照', 'snapshots.delete': '删除快照',
  'images.pull': '下载镜像', 'image-sources.create': '添加镜像源',
  'image-sources.sync': '同步镜像源', 'traffic-packages.purchase': '购买流量包',
  'nodes.enroll': '接入节点', 'nodes.ratios': '调整超开比',
  'logins': '登录', 'tenants': '租户变更',
}
export function auditActionZh(a) { return ACTION_ZH[a] || a }
// 云盘/快照状态
export function volumeStateZh(s) {
  return { available: '可用', attached: '已挂载', creating: '创建中',
    snapshotting: '快照中', error: '错误', deleting: '删除中' }[s] || s
}
export function snapshotStateZh(s) {
  return { available: '可用', creating: '创建中', deleting: '删除中', error: '失败' }[s] || s
}
// 端口转发映射状态
export function natStateZh(s) {
  return { active: '生效中', pending: '下发中', error: '失败', deleting: '删除中' }[s] || s
}
// 带宽策略状态 / 借用事件结果
export function policyStateZh(s) {
  return { active: '正常', borrowing: '借用中', error: '异常' }[s] || s
}
export function borrowReasonZh(r) {
  return { granted: '已授予', preempted: '抢占低优先级', rejected: '被拒绝', insufficient: '池余量不足' }[r] || r
}

// ---- 节点位置（与后端 internal/store regionCoords 一份镜像；地图定位） ----
// region 小写规范名 → 中文名；经纬度（等距圆柱投影）供地图画点。
export const REGION_ZH = {
  jamaica: '牙买加', miami: '迈阿密', atlanta: '亚特兰大', dallas: '达拉斯',
  denver: '丹佛', seattle: '西雅图', 'city of guatemala': '危地马拉城',
  'panama city': '巴拿马城', kingston: '金斯敦', havana: '哈瓦那',
  'santo domingo': '圣多明各', 'san juan': '圣胡安', bogota: '波哥大',
  medellin: '麦德林', lima: '利马', santiago: '圣地亚哥',
  'buenos aires': '布宜诺斯艾利斯', 'sao paulo': '圣保罗',
  'mexico city': '墨西哥城', 'new york': '纽约', chicago: '芝加哥',
  'los angeles': '洛杉矶', toronto: '多伦多', london: '伦敦',
  frankfurt: '法兰克福', amsterdam: '阿姆斯特丹', paris: '巴黎',
  madrid: '马德里', warsaw: '华沙', istanbul: '伊斯坦布尔', dubai: '迪拜',
  singapore: '新加坡', 'hong kong': '香港', tokyo: '东京', seoul: '首尔',
  shanghai: '上海', beijing: '北京', sydney: '悉尼', auckland: '奥克兰',
  johannesburg: '约翰内斯堡', lagos: '拉各斯', nairobi: '内罗毕',
  mumbai: '孟买', delhi: '德里',
}
export const REGION_COORDS = {
  jamaica: [-77.3, 18.1], miami: [-80.2, 25.8], atlanta: [-84.4, 33.7],
  dallas: [-96.8, 32.8], denver: [-105.0, 39.7], seattle: [-122.3, 47.6],
  'city of guatemala': [-90.5, 14.6], 'panama city': [-79.5, 9.0],
  kingston: [-76.3, 18.0], havana: [-82.4, 23.1],
  'santo domingo': [-69.9, 18.5], 'san juan': [-66.1, 18.5],
  bogota: [-74.1, 4.7], medellin: [-75.6, 6.2], lima: [-77.0, -12.0],
  santiago: [-70.7, -33.5], 'buenos aires': [-58.4, -34.6],
  'sao paulo': [-46.6, -23.6], 'mexico city': [-99.1, 19.4],
  'new york': [-74.0, 40.7], chicago: [-87.6, 41.9],
  'los angeles': [-118.2, 34.1], toronto: [-79.4, 43.7],
  london: [-0.1, 51.5], frankfurt: [8.7, 50.1], amsterdam: [4.9, 52.4],
  paris: [2.4, 48.9], madrid: [-3.7, 40.4], warsaw: [21.0, 52.2],
  istanbul: [29.0, 41.0], dubai: [55.3, 25.3], singapore: [103.8, 1.4],
  'hong kong': [114.2, 22.3], tokyo: [139.7, 35.7], seoul: [127.0, 37.6],
  shanghai: [121.5, 31.2], beijing: [116.4, 39.9], sydney: [151.2, -33.9],
  auckland: [174.8, -36.9], johannesburg: [28.0, -26.2], lagos: [3.4, 6.5],
  nairobi: [36.8, -1.3], mumbai: [72.9, 19.1], delhi: [77.1, 28.6],
}
export function regionZh(r) { return REGION_ZH[r] || r || '' }
// 等距圆柱投影 → SVG 坐标（viewBox 800x400）：x=(lon+180)/360*800，y=(90-lat)/180*400
export function regionXY(r) {
  const c = REGION_COORDS[r]
  if (!c) return null
  return { x: ((c[0] + 180) / 360) * 800, y: ((90 - c[1]) / 180) * 400 }
}
export const REGION_OPTIONS = Object.keys(REGION_ZH).sort()
