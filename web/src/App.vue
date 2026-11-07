<template>
  <div class="layout">
    <aside class="sidebar">
      <div class="logo">kvmcloud</div>
      <nav>
        <RouterLink to="/">仪表盘</RouterLink>
        <RouterLink to="/vms">虚拟机</RouterLink>
        <RouterLink to="/images">镜像市场</RouterLink>
        <RouterLink to="/volumes">云盘快照</RouterLink>
        <RouterLink to="/security">安全组</RouterLink>
        <RouterLink to="/nat">端口转发</RouterLink>
        <RouterLink to="/traffic">流量包</RouterLink>
        <RouterLink to="/nodes">节点</RouterLink>
        <RouterLink to="/bandwidth">带宽策略</RouterLink>
        <RouterLink to="/pools">共享池</RouterLink>
        <RouterLink to="/tasks">任务</RouterLink>
        <RouterLink to="/audit">审计</RouterLink>
        <RouterLink to="/alerts">水位告警</RouterLink>
        <RouterLink to="/settings">系统设置</RouterLink>
      </nav>
      <div class="sidebar-foot" v-if="authed">
        <span class="muted mono" style="font-size:12px;">{{ me.username || '已登录' }}</span>
        <button class="btn ghost" style="padding:2px 10px;font-size:12px;" @click="logout">退出</button>
      </div>
    </aside>
    <main class="main">
      <div class="banner" v-if="!authed">
        <!-- 用户名密码登录（v0.6.0 主路径；静态令牌保留为 break-glass） -->
        <template v-if="!tokenMode">
          <div class="label" style="margin-bottom:8px;font-size:13px;">
            登录 kvmcloud 控制台。初始账号 <span class="mono">admin</span>，
            密码在主控 <span class="mono">/etc/cloud/control.env</span> — 字段
            <span class="mono">ADMIN_PASSWORD</span>（安装摘要亦有打印）。
          </div>
          <div class="form-row" style="margin:8px 0;">
            <input v-model="username" placeholder="用户名" style="width:180px"
              @keyup.enter="login" autocomplete="username" spellcheck="false" />
            <input v-model="password" type="password" placeholder="密码" style="width:200px"
              @keyup.enter="login" autocomplete="current-password" />
            <button class="btn" :disabled="checking" @click="login">{{ checking ? '登录中…' : '登录' }}</button>
          </div>
          <p class="err" v-if="err">{{ err }}</p>
          <p class="muted" style="font-size:12px;">
            忘记密码？主控执行 <span class="mono">kvmcloud-control passwd &lt;用户名&gt; &lt;新密码&gt;</span>
            ·
            <a href="#" class="muted" style="text-decoration:underline;" @click.prevent="tokenMode = true">使用访问令牌登录</a>
          </p>
        </template>
        <template v-else>
          <div class="label" style="margin-bottom:8px;font-size:13px;">
            访问令牌在主控节点的
            <span class="mono">/etc/cloud/control.env</span> — 字段
            <span class="mono">KVMCLOUD_CONSOLE_TOKEN</span>：
          </div>
          <pre class="code" style="margin:8px 0;">ssh root@&lt;主控IP&gt; "grep KVMCLOUD_CONSOLE_TOKEN /etc/cloud/control.env"</pre>
          <div class="form-row" style="margin:0;align-items:center;">
            <input v-model="tokenInput" type="text" placeholder="粘贴访问令牌"
              style="min-width:280px" @keyup.enter="saveToken" autocomplete="off" spellcheck="false" />
            <button class="btn" :disabled="checking" @click="saveToken">{{ checking ? '验证中…' : '进入控制台' }}</button>
            <a href="#" class="muted" style="font-size:12px;text-decoration:underline;" @click.prevent="tokenMode = false">返回密码登录</a>
          </div>
          <p class="err" v-if="err">{{ err }}</p>
        </template>
      </div>
      <template v-if="authed">
        <!-- 页面级错误边界：某个页面渲染抛异常时只在该区域显示错误，
             不再让整个视图区白屏（侧边栏仍在，可切到别的页面自救）。 -->
        <div v-if="viewError" class="card" style="max-width:760px;">
          <div class="label" style="color:var(--warn);">当前页面渲染失败</div>
          <p class="muted" style="font-size:13px;">{{ viewError }}</p>
          <div class="form-row" style="margin-bottom:0;">
            <button class="btn" @click="resetViewError">重新加载此页</button>
            <button class="btn ghost" @click="$router.push('/')">回仪表盘</button>
          </div>
        </div>
        <RouterView v-else v-slot="{ Component }">
          <component :is="Component" :key="routeKey" />
        </RouterView>
      </template>
    </main>
  </div>

  <!-- toast 通知堆叠 -->
  <div class="toasts">
    <div v-for="t in toasts" :key="t.id" class="toast" :class="t.type">{{ t.msg }}</div>
  </div>

  <!-- 全局确认弹层 -->
  <div v-if="confirmOpen" class="modal-mask" @click.self="no">
    <div class="modal" :class="{ danger: confirmDanger }">
      <div class="title">{{ confirmTitle }}</div>
      <div class="body">{{ confirmBody }}</div>
      <div class="actions">
        <button class="btn ghost" @click="no">取消</button>
        <button class="btn ok" @click="yes">{{ confirmOkText }}</button>
      </div>
    </div>
  </div>
</template>

<script setup>
import { ref, onMounted, computed, reactive, onErrorCaptured, watch } from 'vue'
import { useRoute } from 'vue-router'
import { hasToken, setToken, setUnauthorizedHandler, api } from './api.js'
import {
  toastState, confirmState, confirmAnswer, toastOk, toastErr, errText,
} from './ui.js'

const authed = ref(hasToken())

// ---- 视图级错误边界 ----
// Vue 默认行为：组件渲染期抛异常会卸载整棵子树 → 视图区变白（侧边栏尚在，
// 看起来就是「黑屏」）。v0.9.4 的对接密钥页就是这样：后端把 text[] 返回成
// 字符串，模板里 .join() 抛 TypeError，整页没了。
const viewError = ref('')
const routeKey = ref(0)
const route = useRoute()
onErrorCaptured((e) => {
  viewError.value = errText(e, '页面渲染出错') +
    '（此信息用于排查；可先切到其它页面，或点下方按钮重试）'
  return false // 已处理，阻止继续冒泡
})
function resetViewError() { viewError.value = ''; routeKey.value++ }
watch(() => route.fullPath, () => { viewError.value = '' })
const username = ref('')
const password = ref('')
const tokenInput = ref('')
const tokenMode = ref(false)
const me = reactive({ username: '' })
const err = ref('')
const checking = ref(false)
const toasts = toastState()
const confirmOpen = computed(() => confirmState.open)
const confirmTitle = computed(() => confirmState.title)
const confirmBody = computed(() => confirmState.body)
const confirmDanger = computed(() => confirmState.danger)
const confirmOkText = computed(() => confirmState.okText)
const yes = () => confirmAnswer(true)
const no = () => confirmAnswer(false)

// 登录：POST /auth/login → 会话 token（Bearer 同构，api.js 零改动）。
// 成功即写 localStorage 并以 /auth/me 校验，避免"存了坏凭据→到处 401"循环。
async function login() {
  if (!username.value.trim() || !password.value) { err.value = '请输入用户名和密码'; return }
  checking.value = true
  err.value = ''
  try {
    const res = await api.post('/api/v1/auth/login', {
      username: username.value.trim(), password: password.value,
    })
    setToken(res.token)
    await api.get('/api/v1/auth/me')
    authed.value = true
    me.username = username.value.trim()
    password.value = ''
    toastOk('登录成功')
  } catch (e) {
    localStorage.removeItem('kc_console_token')
    // 错误分类（v0.9.3）：把"后端未就绪"与"密码错"分开，否则管理员会一直试密码。
    // 之前 coreapi 降级时登录返回 404「no such api endpoint」，完全误导排查方向。
    const code = (e && e.code) || (e && e.data && e.data.error && e.data.error.code)
    if (e.status === 401) {
      err.value = '用户名或密码错误'
    } else if (e.status === 429) {
      err.value = '失败次数过多，账号已临时锁定（15 分钟后重试）'
    } else if (e.status === 503 || code === 'core_api_unavailable' ||
               code === 'auth_backend_unavailable') {
      const detail = (e.data && e.data.error && (e.data.error.detail || e.data.error.message)) || ''
      err.value = '控制面核心服务未就绪（数据库 / Redis / 迁移之一不可用）。' +
        (detail ? '原因：' + detail : '请查看主控日志 journalctl -u cloud-control')
    } else if (e.status === 404) {
      err.value = '登录接口不可用（可能是主控版本不匹配或 surface 未挂载）。' +
        '请确认主控已升级到 v0.9.x，并检查 /healthz 的 core_api 字段。'
    } else {
      err.value = '登录失败：' + errText(e, '无法连接控制面')
    }
  } finally { checking.value = false }
}

// 退出：清本地 token + 通知服务端删会话（幂等）。
async function logout() {
  try { await api.post('/api/v1/auth/logout', {}) } catch { /* 会话可能已过期 */ }
  localStorage.removeItem('kc_console_token')
  authed.value = false
  me.username = ''
  tokenInput.value = ''
  err.value = ''
  toastOk('已退出登录')
}

// break-glass：静态令牌路径（保留为运维兜底）。
async function saveToken() {
  const t = tokenInput.value.trim()
  if (!t) { err.value = '请粘贴访问令牌'; return }
  checking.value = true
  err.value = ''
  try {
    localStorage.setItem('kc_console_token', t)
    await api.get('/api/v1/auth/me')
    authed.value = true
    me.username = 'console'
    tokenInput.value = ''
    toastOk('令牌有效，已进入控制台')
  } catch (e) {
    localStorage.removeItem('kc_console_token')
    err.value = e.status === 401
      ? '令牌无效或已过期，请到主控节点重新获取（详见上方说明）'
      : '验证失败：' + errText(e, '无法连接控制面')
  } finally { checking.value = false }
}

// 会话恢复：已有 token 但刷新页面 → /auth/me 校验并还原用户名。
onMounted(async () => {
  if (!authed.value) return
  try {
    const p = await api.get('/api/v1/auth/me')
    me.username = p.username || 'console'
  } catch {
    // 401 已由全局处理器弹回登录态；非 401（网络等）保留本地登录态。
  }
  // 任一接口 401 → 清掉失效会话并弹回录入态（明确提示原因）。
  setUnauthorizedHandler(() => {
    localStorage.removeItem('kc_console_token')
    authed.value = false
    me.username = ''
    tokenInput.value = ''
    err.value = '登录已失效（401），请重新登录'
  })
})
</script>
