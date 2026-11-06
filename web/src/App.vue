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
    </aside>
    <main class="main">
      <div class="banner" v-if="!authed">
        <div class="label" style="margin-bottom:8px;font-size:13px;">
          控制台需要访问令牌（Bearer）。令牌在主控节点的
          <span class="mono">/etc/cloud/control.env</span> — 字段
          <span class="mono">KVMCLOUD_CONSOLE_TOKEN</span>，由安装器安装结束时打印。获取方式：
        </div>
        <pre class="code" style="margin:8px 0;">ssh root@&lt;主控IP&gt; "grep KVMCLOUD_CONSOLE_TOKEN /etc/cloud/control.env"</pre>
        <div class="form-row" style="margin:0;align-items:center;">
          <input v-model="tokenInput" type="text" placeholder="粘贴访问令牌"
            style="min-width:280px" @keyup.enter="save" autocomplete="off" spellcheck="false" />
          <button class="btn" :disabled="checking" @click="save">{{ checking ? '验证中…' : '进入控制台' }}</button>
        </div>
        <p class="err" v-if="err">{{ err }}</p>
      </div>
      <template v-if="authed">
        <RouterView />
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
import { ref, onMounted, computed } from 'vue'
import { hasToken, setToken, setUnauthorizedHandler, api } from './api.js'
import {
  toastState, confirmState, confirmAnswer, toastOk, toastErr, errText,
} from './ui.js'

const authed = ref(hasToken())
const tokenInput = ref('')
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

// 保存前真实调接口校验令牌，避免"存了坏令牌→到处 401→静默弹回"的循环。
async function save() {
  const t = tokenInput.value.trim()
  if (!t) { err.value = '请粘贴访问令牌'; return }
  checking.value = true
  err.value = ''
  try {
    localStorage.setItem('kc_console_token', t)
    await api.get('/api/v1/nodes')
    authed.value = true
    tokenInput.value = ''
    toastOk('令牌有效，已进入控制台')
  } catch (e) {
    localStorage.removeItem('kc_console_token')
    err.value = e.status === 401
      ? '令牌无效或已过期，请到主控节点重新获取（详见上方说明）'
      : '验证失败：' + errText(e, '无法连接控制面')
  } finally { checking.value = false }
}

onMounted(() => {
  // 任一接口 401 → 清掉失效令牌并弹回录入态（明确提示原因）。
  setUnauthorizedHandler(() => {
    localStorage.removeItem('kc_console_token')
    authed.value = false
    tokenInput.value = ''
    err.value = '访问令牌已失效（401），请重新粘贴'
  })
})
</script>
