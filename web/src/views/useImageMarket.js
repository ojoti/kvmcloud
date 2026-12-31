import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue'
import { api } from '../api.js'
import { confirmDialog, errorLabel, errText, toastErr, toastOk, vmStateZh } from '../ui.js'

export const pullActive = state => ['pending', 'downloading', 'verifying', 'converting', 'injecting'].includes(state)
export const pageSize = 12
export const syncing = source => ['pending', 'running'].includes(source.sync_state)
export const syncStatus = source => syncing(source) ? 'syncing'
  : source.sync_state || (source.last_synced_at ? 'succeeded' : 'idle')

export function useImageMarket() {
  const data = reactive({ remote: [], local: [], sources: [], nodes: [] })
  const paths = {
    remote: '/api/v1/remote-images', local: '/api/v1/local-images',
    sources: '/api/v1/image-sources', nodes: '/api/v1/node-overviews?schedulable=1',
  }
  const busy = reactive({}), errors = reactive({}), submitting = reactive({})
  const sourceBusy = computed(() => {
    const state = { ...submitting }
    for (const s of data.sources) if (syncing(s)) state[s.id] = 'sync'
    return state
  })
  const filters = reactive({ q: '', source_id: '', arch: '', format: '' })
  const page = ref(0), total = ref(0), selected = ref([])
  const active = computed(() => data.local.filter(item => pullActive(item.pull_state)).length)
  const filtered = computed(() => Object.values(filters).some(value => value.trim()))
  const requests = { remote: 0, local: 0, sources: 0, nodes: 0 }
  let disposed = false, localTimer, searchTimer, sourceTimer
  const tracked = new Map()

  async function load(key, quiet = false) {
    if (disposed) return
    let url = paths[key]
    if (key === 'remote') {
      clearTimeout(searchTimer)
      const query = new URLSearchParams({ limit: pageSize, offset: page.value * pageSize })
      for (const [name, value] of Object.entries(filters)) {
        if (value.trim()) query.set(name, value.trim())
      }
      url += '?' + query
    }
    if (key === 'local') clearTimeout(localTimer)
    if (key === 'sources') clearTimeout(sourceTimer)
    const current = ++requests[key]
    if (!quiet) busy[key] = true
    try {
      const result = await api.get(url)
      if (disposed || current !== requests[key]) return
      const rows = result?.items ?? result
      if (!Array.isArray(rows)) throw new Error('未收到有效的列表数据')
      errors[key] = ''
      if (key === 'remote') {
        if (!rows.length && page.value > 0) {
          page.value = 0
          return
        }
        total.value = result.total ?? rows.length
        selected.value = selected.value.filter(id => rows.some(row => row.id === id && row.sha256))
      }
      if (key === 'sources') reconcileSyncs(rows)
      data[key] = rows
    } catch (e) {
      if (!disposed && current === requests[key]) errors[key] = errText(e, '加载失败')
    } finally {
      if (!disposed && current === requests[key]) {
        busy[key] = false
        if (key === 'local' && (active.value || errors.local && quiet)) {
          localTimer = setTimeout(() => load('local', true), errors.local ? 10000 : 3000)
        }
        if (key === 'sources' && (tracked.size || data.sources.some(syncing))) {
          sourceTimer = setTimeout(() => load('sources', true), errors.sources ? 10000 : 2500)
        }
      }
    }
  }

  function refresh() {
    for (const key of Object.keys(paths)) load(key)
  }
  function reset() {
    for (const key of Object.keys(filters)) filters[key] = ''
  }
  watch([() => filters.q, () => filters.source_id, () => filters.arch, () => filters.format, page], (now, prev) => {
    selected.value = []
    if (now.slice(0, 4).some((value, i) => value !== prev[i])) page.value = 0
    // 输入防抖期间也作废上一请求，避免旧页先到时重新开放下载操作。
    requests.remote++
    busy.remote = true
    clearTimeout(searchTimer)
    searchTimer = setTimeout(() => load('remote'), now[0] !== prev[0] ? 220 : 0)
  })

  // One source-list request follows all in-flight tasks, including after a reload.
  function reconcileSyncs(rows) {
    let changed = false
    for (const [id, task] of tracked) {
      const source = rows.find(s => s.id === id)
      if (source?.sync_task_id === task.id && syncing(source)) continue
      tracked.delete(id)
      if (source?.sync_state === 'succeeded') changed = true
      if (task.quiet || source?.sync_task_id !== task.id) continue
      if (source.sync_state === 'succeeded') {
        toastOk(`「${source.name}」同步完成`)
      } else {
        const detail = errorLabel(source.sync_error_code)
        toastErr(`「${source.name}」同步${vmStateZh(source.sync_state)}${detail ? '：' + detail : ''}`)
      }
    }
    for (const s of rows) {
      if (syncing(s) && !tracked.has(s.id)) tracked.set(s.id, { id: s.sync_task_id, quiet: true })
    }
    if (changed) load('remote', true)
  }
  async function sync(input) {
    const queue = (Array.isArray(input) ? input : [input]).filter(s => s.state === 'active' && !sourceBusy.value[s.id])
    const total = queue.length
    if (!total) return
    for (const s of queue) submitting[s.id] = 'sync'
    const failures = []
    async function submit() {
      while (!disposed && queue.length) {
        const { id, name } = queue.shift()
        try {
          const { task_id } = await api.post(`${paths.sources}/${id}/sync`)
          if (!task_id) throw new Error('未收到同步任务编号')
          if (disposed) return
          // Invalidate any source snapshot taken before this submission.
          requests.sources++
          const current = data.sources.find(s => s.id === id)
          if (current) Object.assign(current, { sync_state: 'pending', sync_task_id: task_id, sync_error_code: '' })
          tracked.set(id, { id: task_id, quiet: total > 1 })
        } catch (e) {
          failures.push(`「${name}」${errText(e, '同步提交失败')}`)
        } finally {
          delete submitting[id]
        }
      }
    }
    await Promise.all(Array.from({ length: Math.min(total, 3) }, submit))
    if (disposed) return
    if (failures.length) toastErr(`提交失败 ${failures.length}/${total}：${failures.join('；')}`)
    else if (total > 1) toastOk(`已提交 ${total} 个同步任务`)
    await load('sources', true)
  }
  async function toggle(source) {
    if (source.platform || sourceBusy.value[source.id]) return
    const disable = source.state === 'active'
    if (disable && !await confirmDialog({
      title: '停用镜像源？', body: `停用「${source.name}」后，远程目录将隐藏该源的镜像。已下载的本地镜像不受影响。`,
      danger: true, okText: '停用',
    })) return
    if (disposed || sourceBusy.value[source.id]) return
    submitting[source.id] = 'toggle'
    try {
      await api.put(`${paths.sources}/${source.id}`, { state: disable ? 'disabled' : 'active' })
      if (disposed) return
      if (disable && filters.source_id === source.id) filters.source_id = ''
      await Promise.all([load('sources'), load('remote')])
    } catch (e) {
      if (!disposed) toastErr(errText(e, '更新镜像源失败'))
    } finally {
      delete submitting[source.id]
    }
  }
  onMounted(refresh)
  onUnmounted(() => {
    disposed = true
    clearTimeout(localTimer)
    clearTimeout(searchTimer)
    clearTimeout(sourceTimer)
  })
  return { data, busy, sourceBusy, errors, page, filters, total, selected, active, filtered, load, refresh, reset, sync, toggle }
}
