<template>
  <div class="vm-drawer-mask" @click.self="$emit('close')">
    <aside class="vm-drawer">
      <header class="vd-head">
        <div>
          <div class="vd-title">{{ vm.name || '虚拟机' }}</div>
          <div class="vd-sub mono">{{ vm.id }}</div>
        </div>
        <button class="btn ghost" style="padding:2px 10px;" @click="$emit('close')">关闭</button>
      </header>

      <p v-if="loading" class="muted">加载中…</p>
      <p v-else-if="err" class="err">{{ err }}</p>

      <template v-else>
        <!-- 状态与基本信息 -->
        <section class="vd-section">
          <div class="vd-row">
            <span class="k">状态</span>
            <span class="tag" :class="stateClass">{{ stateZh }}</span>
          </div>
          <div class="vd-row"><span class="k">规格</span>
            <span class="mono">{{ vm.vcpus }} vCPU · {{ vm.memory_mib }} MB · {{ vm.root_disk_gib }} GB</span></div>
          <div class="vd-row"><span class="k">IP 地址</span>
            <span class="mono">{{ vm.private_ipv4 || 'DHCP / 未分配' }}</span></div>
          <div class="vd-row"><span class="k">MAC</span>
            <span class="mono">{{ vm.mac || '—' }}</span></div>
          <div class="vd-row"><span class="k">节点</span>
            <span class="mono">{{ vm.node_id || '—' }}</span></div>
          <div class="vd-row"><span class="k">镜像</span>
            <span class="mono">{{ vm.image_source_name || vm.image_id || '—' }}</span></div>
          <div class="vd-row" v-if="vm.created_at"><span class="k">创建时间</span>
            <span class="mono">{{ fmtTime(vm.created_at) }}</span></div>
          <div class="vd-row" v-if="vm.deleted_at"><span class="k">回收站</span>
            <span class="mono">{{ fmtTime(vm.deleted_at) }} 起</span></div>
        </section>

        <!-- 带宽 -->
        <section class="vd-section" v-if="bandwidth">
          <div class="vd-head-line">带宽</div>
          <div class="vd-row"><span class="k">保障 / 上限</span>
            <span class="mono">{{ bandwidth.min_kbps }} / {{ bandwidth.max_kbps }} Kbps</span></div>
          <div class="vd-row"><span class="k">优先级</span>
            <span class="mono">{{ bandwidth.priority ?? '—' }}</span></div>
        </section>

        <!-- 地址 -->
        <section class="vd-section" v-if="addresses">
          <div class="vd-head-line">网络地址</div>
          <div class="vd-row"><span class="k">私网</span>
            <span class="mono">{{ addresses.private || '—' }}</span></div>
          <div class="vd-row" v-if="addresses.public && addresses.public.length">
            <span class="k">端口映射</span>
            <span class="mono">{{ addresses.public.length }} 条</span>
          </div>
        </section>

        <!-- 操作 -->
        <section class="vd-section">
          <div class="vd-head-line">操作</div>
          <div class="vd-actions">
            <button v-for="a in powerActions" :key="a.action" class="btn"
                    :disabled="busy" @click="$emit('action', { vm: vm, action: a.action })">
              {{ a.label }}
            </button>
            <button class="btn ghost" :disabled="busy" @click="$emit('action', { vm: vm, action: 'reset-password' })">
              重置密码
            </button>
            <button class="btn ghost" :disabled="busy" @click="$emit('action', { vm: vm, action: 'reinstall' })">
              重装系统
            </button>
            <button class="btn ghost danger" :disabled="busy" @click="$emit('action', { vm: vm, action: 'delete' })">
              移入回收站
            </button>
          </div>
          <p class="muted" style="font-size:12px;margin-top:6px;">
            操作会下发到节点执行，可在「任务」页跟踪进度。
          </p>
        </section>
      </template>
    </aside>
  </div>
</template>

<script setup>
import { ref, computed, watch } from 'vue'
import { api } from '../api.js'
import { errText } from '../ui.js'

const props = defineProps({
  vmId: { type: String, default: '' },
  busy: { type: Boolean, default: false },
})
defineEmits(['close', 'action'])

const vm = ref({})
const bandwidth = ref(null)
const addresses = ref(null)
const loading = ref(false)
const err = ref('')

const STATE_ZH = {
  running: '运行中', stopped: '已关机', creating: '创建中', error: '异常',
  resizing: '变配中', migrating: '迁移中', recycling: '回收站', starting: '启动中',
}
const stateZh = computed(() => STATE_ZH[vm.value.state] || vm.value.state || '—')
const stateClass = computed(() => ({
  running: 'ok', stopped: 'warn', error: 'bad',
}[vm.value.state] || 'info'))

// 根据当前状态推导可用电源操作（后端 capabilities 已给出权威判断）。
const powerActions = computed(() => {
  const caps = vm.value.capabilities || {}
  const out = []
  if (caps.power) out.push({ action: 'start', label: '开机' }, { action: 'reboot', label: '重启' })
  if (caps.power) out.push({ action: 'stop', label: '关机' })
  return out
})

const fmtTime = (s) => {
  if (!s) return '—'
  const d = new Date(s)
  return isNaN(d) ? s : d.toLocaleString('zh-CN')
}

async function load(id) {
  if (!id) return
  loading.value = true
  err.value = ''
  try {
    vm.value = await api.get(`/api/v1/vms/${id}`)
    // 带宽与地址并行加载（缺一个不影响主体展示）。
    const [bw, addr] = await Promise.all([
      api.get(`/api/v1/vms/${id}/bandwidth`).catch(() => null),
      api.get(`/api/v1/vms/${id}/addresses`).catch(() => null),
    ])
    bandwidth.value = bw && (bw.desired || bw)
    addresses.value = addr
  } catch (e) {
    err.value = errText(e, '加载虚拟机详情失败')
  } finally {
    loading.value = false
  }
}

watch(() => props.vmId, (id) => load(id), { immediate: true })
</script>
