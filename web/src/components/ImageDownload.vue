<template>
  <ImageDialog :title="retry ? '重试下载' : '下载镜像'" :busy="busy" @close="$emit('close')">
    <form @submit.prevent="submit">
      <div class="form-row">
        <label>目标节点
          <select v-model="target" :disabled="busy" :required="otherNode">
            <option value="" :disabled="otherNode">{{ otherNode ? '选择其他节点' : '自动调度' }}</option>
            <option v-for="n in available" :key="n.id" :value="n.id">{{ n.hostname || short(n.id) }}</option>
          </select>
        </label>
      </div>
      <p v-if="nodeError" class="warn-text">无法读取节点列表。{{ otherNode ? '请刷新后重试。' : '仍可使用自动调度。' }}</p>
      <p v-else-if="otherNode && !available.length" class="warn-text">暂无其他在线且可调度的节点。</p>
      <p v-if="accepted" role="status" class="summary">已提交 {{ accepted }} 个，剩余 {{ queue.length }} 个。</p>
      <div class="queue">
        <div v-for="row in queue" :key="row.id" class="form-row item">
          <div>
            <strong>{{ row.name }}</strong>
            <div class="meta">{{ [row.version, row.arch, row.format?.toUpperCase(), row.source_name].filter(Boolean).join(' · ') }}</div>
          </div>
          <select v-model="row.os_type" :aria-label="row.name + ' 系统类型'" :disabled="busy">
            <option value="linux">Linux</option>
            <option value="windows">Windows</option>
          </select>
          <div class="err" v-if="row.error" role="alert">{{ row.error }}</div>
        </div>
      </div>
      <div v-if="knownSize" class="meta">{{ knownSize }}</div>
      <div class="actions">
        <button type="button" class="btn ghost" :disabled="busy" @click="$emit('close')">{{ accepted ? '关闭' : '取消' }}</button>
        <button class="btn" :disabled="busy || !queue.length || !validTarget">
          <Download :size="16" />{{ busy ? `提交中 ${done}/${queue.length}` : failed ? '重试失败项' : `确认下载 (${queue.length})` }}
        </button>
      </div>
    </form>
  </ImageDialog>
</template>

<script setup>
import { ref, computed, onUnmounted } from 'vue'
import { Download } from 'lucide-vue-next'
import { api, fmtBytes, short } from '../api.js'
import { errText } from '../ui.js'
import ImageDialog from './ImageDialog.vue'

const props = defineProps({ images: Array, nodes: Array, occupied: Array, retry: Boolean, nodeError: String })
const emit = defineEmits(['submitted', 'close'])
const otherNode = computed(() => props.occupied.length > 0)
const available = computed(() => props.nodes.filter(n => n.schedulable && n.state === 'online' &&
  !n.stale && !props.occupied.includes(n.id)))
const target = ref(available.value.find(n => n.id === props.images[0]?.node_id)?.id || '')
const validTarget = computed(() => target.value ? available.value.some(n => n.id === target.value) : !otherNode.value)
const queue = ref(props.images.map(row => ({ ...row, error: '' })))
const done = ref(0), busy = ref(false), accepted = ref(0), failed = ref(false)
const knownSize = computed(() => {
  const total = queue.value.reduce((sum, item) => sum + (item.size_bytes || 0), 0)
  const missing = queue.value.filter(item => !item.size_bytes).length
  return [total ? `合计 ${fmtBytes(total)}` : '', missing ? `${missing} 个镜像大小未知` : ''].filter(Boolean).join(' · ')
})
let disposed = false
onUnmounted(() => { disposed = true })

async function submit() {
  if (busy.value || !validTarget.value) return
  busy.value = true
  done.value = 0
  const submitted = []
  for (const item of queue.value) {
    if (disposed) return
    item.error = ''
    try {
      const body = { remote_image_id: item.id, platform: false, os_type: item.os_type }
      if (target.value) body.node_id = target.value
      const result = await api.post('/api/v1/local-images/pull', body)
      if (!result?.task_id) throw new Error('没有收到任务编号，请先检查本地镜像。')
      submitted.push(item.id)
    } catch (e) {
      item.error = errText(e, '提交失败')
    }
    done.value++
  }
  if (disposed) return
  busy.value = false
  accepted.value += submitted.length
  queue.value = queue.value.filter(row => row.error)
  failed.value = queue.value.length > 0
  if (submitted.length) emit('submitted', submitted, !failed.value)
}
</script>

<style scoped>
.queue { margin: 14px 0; max-height: 42dvh; overflow-y: auto; }
.queue .item { display: grid; grid-template-columns: minmax(0, 1fr) 110px; border-bottom: 1px solid var(--border); padding: 12px 0; gap: 5px 14px; }
.meta { margin-top: 4px; font-size: 12px; line-height: 1.6; color: var(--text-2); }
.err { grid-column: 1 / -1; margin: 3px 0; }
.summary { color: #127342; }
@media (max-width: 460px) { .queue .item { grid-template-columns: 1fr; } }
</style>
