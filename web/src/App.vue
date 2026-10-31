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
      </nav>
    </aside>
    <main class="main">
      <div class="banner" v-if="!authed">
        <div class="label" style="margin-bottom:8px;">
          控制台需要访问令牌 — 主控 <span class="mono">/etc/cloud/control.env</span> 中的
          <span class="mono">KVMCLOUD_CONSOLE_TOKEN</span>
        </div>
        <div class="form-row" style="margin:0;">
          <input v-model="tokenInput" type="password" placeholder="粘贴访问令牌"
            style="min-width:280px" @keyup.enter="save" />
          <button class="btn" @click="save">进入控制台</button>
        </div>
        <p class="err" v-if="err">{{ err }}</p>
      </div>
      <template v-if="authed">
        <RouterView />
      </template>
    </main>
  </div>
</template>

<script setup>
import { ref, onMounted } from 'vue'
import { hasToken, setToken, setUnauthorizedHandler } from './api.js'

const authed = ref(hasToken())
const tokenInput = ref('')
const err = ref('')

function save() {
  const t = tokenInput.value.trim()
  if (!t) { err.value = '请粘贴访问令牌'; return }
  setToken(t)
  authed.value = true
  tokenInput.value = ''
}

onMounted(() => {
  // 任一接口 401 → 回到令牌录入态（令牌失效/更换后自动弹回）。
  setUnauthorizedHandler(() => { authed.value = false })
})
</script>
