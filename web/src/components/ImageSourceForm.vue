<template>
  <ImageDialog :title="source ? '编辑镜像源' : '添加镜像源'" :busy="busy" @close="$emit('close')">
    <p v-if="loading" role="status">读取配置中…</p>
    <div v-else-if="loadError" role="alert">
      <p class="err">{{ loadError }}</p>
      <button class="btn ghost" @click="readConfig">重新加载</button>
    </div>
    <form v-else @submit.prevent="save" @input="error = ''">
      <div class="form-row">
        <label class="half">源名称
          <input v-model.trim="form.name" required :autofocus="!source" :readonly="!!source" maxlength="64" placeholder="my-mirror" />
        </label>
        <label class="half">类型
          <select v-model="form.kind" :disabled="!!source">
            <option value="custom">自定义源</option>
            <option value="domestic">国内源</option>
            <option value="overseas">海外源</option>
          </select>
        </label>
        <label>目录地址
          <input v-model.trim="form.base_url" required :readonly="!!source" type="url" placeholder="https://mirror.example.com/images/" @blur="suggestDomain" />
        </label>
        <label>允许下载的域名
          <input v-model.trim="domains" required placeholder="mirror.example.com, cdn.example.com" />
        </label>
        <label class="half">优先级（0 最高）
          <input v-model.number="form.priority" type="number" required min="0" max="1000" />
        </label>
        <label class="half">单文件上限 (GiB)
          <input v-model.number="size" type="number" required :min="1 / 2 ** 30" max="1048576" step="any" />
        </label>
        <label>备注
          <textarea v-model.trim="form.description" rows="2" maxlength="512" placeholder="选填"></textarea>
        </label>
      </div>
      <p v-if="error" class="err" role="alert">{{ error }}</p>
      <div class="actions">
        <button type="button" class="btn ghost" :disabled="busy" @click="$emit('close')">取消</button>
        <button class="btn" :disabled="busy">
          <component :is="source ? Save : Plus" :size="16" />
          {{ busy ? '提交中…' : source ? '保存修改' : '添加镜像源' }}
        </button>
      </div>
    </form>
  </ImageDialog>
</template>

<script setup>
import { onMounted, reactive, ref } from 'vue'
import { Plus, Save } from 'lucide-vue-next'
import { api } from '../api.js'
import { errText, toastOk } from '../ui.js'
import ImageDialog from './ImageDialog.vue'

const props = defineProps({ source: Object })
const emit = defineEmits(['close', 'saved'])
const form = reactive({ name: '', kind: 'custom', base_url: '', priority: 100, description: '' })
const size = ref(16), domains = ref(''), busy = ref(false), error = ref('')
const loading = ref(!!props.source), loadError = ref('')
let suggested = ''
async function readConfig() {
  loading.value = true
  loadError.value = ''
  try {
    const config = await api.get(`/api/v1/image-sources/${props.source.id}`)
    for (const key of Object.keys(form)) form[key] = config[key]
    size.value = config.egress_bytes_limit / 2 ** 30
    domains.value = config.domain_allowlist.join(', ')
  } catch (e) {
    loadError.value = errText(e, '读取镜像源失败')
  } finally {
    loading.value = false
  }
}
onMounted(() => { if (props.source) readConfig() })
function suggestDomain() {
  if (!props.source && (!domains.value || domains.value === suggested) && URL.canParse(form.base_url)) {
    suggested = domains.value = new URL(form.base_url).hostname
  }
}
async function save() {
  if (busy.value) return
  if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{1,63}$/.test(form.name)) {
    error.value = '名称需要 2 到 64 个字符，以字母或数字开头，可含点、短横线和下划线。'
    return
  }
  if (!URL.canParse(form.base_url) || !/^https:\/\/[a-z0-9.-]+(:\d+)?(\/[a-z0-9_-]+(\.[a-z0-9_-]+)*)*\/?$/i.test(form.base_url)) {
    error.value = '请填写 HTTPS 目录地址，路径可含版本号，不支持查询参数或相对路径。'
    return
  }
  const url = new URL(form.base_url)
  const allowed = [...new Set(domains.value.toLowerCase().split(/[,，\s]+/).filter(Boolean))]
  if (url.port === '0' || !allowed.includes(url.hostname) || allowed.some(d => d.length > 253 || /^\d+(\.\d+){3}$/.test(d) ||
    d.split('.').some(part => !/^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/.test(part)))) {
    error.value = `允许下载的域名必须包含 ${url.hostname}，多个域名用逗号分隔。`
    return
  }
  busy.value = true
  error.value = ''
  try {
    const config = { priority: form.priority, description: form.description, domain_allowlist: allowed,
      egress_bytes_limit: Math.round(size.value * 2 ** 30) }
    if (props.source) await api.put(`/api/v1/image-sources/${props.source.id}`, config)
    else await api.post('/api/v1/image-sources', { ...form, ...config, base_url: url.href.replace(/\/?$/, '/') })
    toastOk(`已${props.source ? '更新' : '添加'}镜像源「${form.name}」`)
    emit('saved')
  } catch (e) {
    error.value = errText(e, '保存失败')
  } finally {
    busy.value = false
  }
}
</script>

<style scoped>
.form-row label.half { flex: 1 1 140px; }
textarea { resize: vertical; }
input[readonly], select:disabled { color: var(--text-2); background: var(--panel-3); }
</style>
