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
            <span class="tag" :class="vmStateClass(vm.state)">{{ vmStateZh(vm.state) }}</span>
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
          <div class="vd-row" v-if="vm.deleted_at"><span class="k">删除时间</span>
            <span class="mono">{{ fmtTime(vm.deleted_at) }}</span></div>
          <template v-if="vm.state === 'deleted'">
            <div class="vd-row"><span class="k">恢复截止</span>
              <span class="mono">{{ fmtTime(vm.purge_after) }}</span></div>
            <div class="vd-row" v-if="vm.restore_target && canRestoreVM(vm, now)"><span class="k">恢复后</span>
              <span>{{ vmStateZh(vm.restore_target) }}</span></div>
          </template>
        </section>

        <!-- 带宽 -->
        <section class="vd-section" v-if="bandwidth">
          <div class="vd-head-line">带宽策略 <span v-if="bandwidth.stale" class="tag warn">生效待确认</span></div>
          <div class="vd-row"><span class="k">保障 / 上限</span>
            <span class="mono">{{ bandwidth.min_kbps }} / {{ bandwidth.max_kbps }} Kbps</span></div>
          <div class="vd-row"><span class="k">优先级</span>
            <span class="mono">{{ bandwidth.priority ?? '—' }}</span></div>
        </section>

        <!-- 地址 -->
        <section class="vd-section" v-if="addresses">
          <div class="vd-head-line">网络地址</div>
          <div class="vd-row"><span class="k">私网</span>
            <span class="mono">{{ privateIPs || '—' }}</span></div>
          <div class="vd-row" v-if="addresses.public && addresses.public.length">
            <span class="k">端口映射</span>
            <span class="mono">{{ addresses.public.length }} 条</span>
          </div>
        </section>

        <!-- 操作 -->
        <section class="vd-section" v-if="actions.length">
          <div class="vd-head-line">操作</div>
          <div class="vd-actions">
            <button v-for="a in actions" :key="a.action" class="btn" :class="a.style"
                    :disabled="busy || !!vm.active_task_id || a.disabled" @click="$emit('action', { vm, action: a.action })">
              {{ a.label }}
            </button>
          </div>
          <p class="muted" v-if="vm.active_task_id">有未完成任务：{{ short(vm.active_task_id) }}</p>
        </section>
      </template>
    </aside>
  </div>
</template>

<script setup>
import { ref, computed, watch } from 'vue'
import { api, short } from '../api.js'
import { errText, canRestoreVM, fmtTime, vmStateZh, vmStateClass } from '../ui.js'

const props = defineProps({
  vmId: { type: String, default: '' },
  busy: { type: Boolean, default: false },
  now: { type: Number, required: true },
})
defineEmits(['close', 'action'])

const vm = ref({})
const bandwidth = ref(null)
const addresses = ref(null)
const loading = ref(false)
const err = ref('')

const privateIPs = computed(() => {
  const items = addresses.value?.private
  return Array.isArray(items) ? items.map(n => n.private_ipv4).filter(Boolean).join(', ') : items
})

// 根据当前状态推导可用电源操作（后端 capabilities 已给出权威判断）。
const actions = computed(() => {
  const caps = vm.value.capabilities || {}
  const out = []
  if (caps.power && vm.value.state === 'stopped') out.push({ action: 'start', label: '开机' })
  if (caps.power && vm.value.state === 'running') {
    out.push({ action: 'stop', label: '关机' }, { action: 'reboot', label: '重启' })
  }
  if (caps.reset_password) out.push({ action: 'reset-password', label: '重置密码', style: 'ghost' })
  if (caps.reinstall) out.push({ action: 'reinstall', label: '重装系统', style: 'ghost' })
  if (caps.delete) out.push({ action: 'delete', label: '移入回收站', style: 'ghost danger' })
  if (vm.value.state === 'deleted') {
    out.push({ action: 'restore', label: '恢复', disabled: !canRestoreVM(vm.value, props.now) })
  }
  return out
})

watch(() => props.vmId, async (id, _, onCleanup) => {
  if (!id) return
  let stale = false
  onCleanup(() => { stale = true })
  loading.value = true
  err.value = ''
  vm.value = {}
  bandwidth.value = addresses.value = null
  try {
    const detail = await api.get(`/api/v1/vms/${id}`)
    if (stale) return
    vm.value = detail
    loading.value = false
    // 带宽与地址并行加载（缺一个不影响主体展示）。
    const [bw, addr] = await Promise.all([
      api.get(`/api/v1/vms/${id}/bandwidth`).catch(() => null),
      api.get(`/api/v1/vms/${id}/addresses`).catch(() => null),
    ])
    if (stale) return
    bandwidth.value = bw?.desired ? { ...bw.desired, stale: bw.stale } : bw
    addresses.value = addr
  } catch (e) {
    if (stale) return
    err.value = errText(e, '加载虚拟机详情失败')
    loading.value = false
  }
}, { immediate: true })
</script>

<style scoped>
.vd-title, .vd-row .mono { overflow-wrap: anywhere; }
.vd-head .btn { flex: none; }
</style>
