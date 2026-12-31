<template>
  <section class="market">
    <header class="line heading">
      <h1>镜像市场</h1>
      <button v-if="active" class="link" @click="viewLocal('active')">
        <LoaderCircle class="spin" :size="16" />{{ active }} 个进行中
      </button>
      <button class="btn ghost icon" title="刷新镜像市场" aria-label="刷新镜像市场"
        :disabled="Object.values(busy).some(Boolean)" @click="refresh">
        <RefreshCw :size="16" :class="{ spin: busy[tab] }" />
      </button>
    </header>

    <nav class="views" aria-label="镜像视图">
      <button v-for="t in tabs" :key="t.key" :aria-pressed="tab === t.key" @click="tab = t.key">
        <component :is="t.icon" :size="17" />{{ t.label }}<span>{{ t.count }}</span>
      </button>
    </nav>

    <div v-if="tab === 'remote'" class="tools form-row remote-tools">
      <label class="search"><Search :size="16" />
        <input v-model="filters.q" type="search" aria-label="搜索远程镜像" placeholder="搜索镜像名称、版本或来源" />
      </label>
      <select v-model="filters.source_id" aria-label="镜像来源">
        <option value="">全部来源</option>
        <option v-for="s in enabledSources" :key="s.id" :value="s.id">{{ s.name }}</option>
      </select>
      <select v-model="filters.arch" aria-label="架构">
        <option value="">全部架构</option><option>x86_64</option><option>aarch64</option>
      </select>
      <select v-model="filters.format" aria-label="格式">
        <option value="">全部格式</option>
        <option v-for="f in ['qcow2', 'raw', 'iso', 'vhd']" :key="f" :value="f">{{ f.toUpperCase() }}</option>
      </select>
      <button class="btn" :disabled="!selected.length || busy.remote || !!errors.remote"
        @click="download(data.remote.filter(r => selected.includes(r.id)))">
        <Download :size="16" />批量下载{{ selected.length ? ` (${selected.length})` : '' }}
      </button>
    </div>
    <div v-else-if="tab === 'local'" class="tools form-row">
      <label class="search"><Search :size="16" />
        <input v-model="localQuery" type="search" aria-label="搜索本地镜像" placeholder="搜索镜像或节点" />
      </label>
      <select v-model="localState" aria-label="下载状态">
        <option value="">全部状态</option><option value="active">进行中</option>
        <option value="available">可用</option><option value="failed">失败</option><option value="retired">已下架</option>
      </select>
      <select v-model="localNode" aria-label="所在节点">
        <option value="">全部节点</option>
        <option v-for="id in localNodes" :key="id" :value="id">{{ nodeName(id) }}</option>
      </select>
    </div>
    <div v-else class="tools form-row source-tools">
      <label class="search"><Search :size="16" />
        <input v-model="sourceQuery" type="search" aria-label="搜索镜像源" placeholder="搜索镜像源或备注" />
      </label>
      <select v-model="sourceKind" aria-label="镜像源类型">
        <option value="">全部类型</option>
        <option v-for="(label, key) in kinds" :key="key" :value="key">{{ label }}</option>
      </select>
      <select v-model="sourceState" aria-label="镜像源状态">
        <option value="">全部状态</option><option value="active">已启用</option><option value="disabled">已停用</option>
      </select>
      <select v-model="sourceResult" aria-label="同步结果">
        <option value="">全部同步结果</option>
        <option v-for="(label, key) in syncLabels" :key="key" :value="key">{{ label }}</option>
      </select>
      <button class="btn ghost" :disabled="!selectedSources.length || !!errors.sources || busy.sources" @click="syncSelected">
        <RefreshCw :size="15" />批量同步{{ selectedSources.length ? ` (${selectedSources.length})` : '' }}
      </button>
      <button class="btn" @click="sourceForm = {}"><Plus :size="16" />添加镜像源</button>
    </div>

    <div v-if="errors[tab]" class="notice" role="alert">
      <CircleAlert :size="17" />{{ errors[tab] }}
      <button class="link" @click="load(tab)">重新加载</button>
    </div>
    <div v-else-if="busy[tab] && !data[tab].length" class="empty" role="status">
      <LoaderCircle class="spin" :size="26" />加载中…
    </div>
    <div v-else-if="!count" class="empty">
      <template v-if="hasFilters">
        <SearchX :size="34" /><strong>没有符合条件的结果</strong>
        <button class="btn ghost" @click="clearFilters">清空筛选</button>
      </template>
      <template v-else-if="tab === 'remote'">
        <CloudDownload :size="36" /><strong>远程目录暂无镜像</strong>
        <div v-if="firstSource" class="form-row">
          <select v-model="syncID" aria-label="待同步镜像源">
            <option value="">{{ enabledSources[0].name }}</option>
            <option v-for="s in enabledSources.slice(1)" :key="s.id" :value="s.id">{{ s.name }}</option>
          </select>
          <button class="btn" :disabled="!!sourceBusy[firstSource.id]" @click="sync(firstSource)">
            <RefreshCw :size="15" :class="{ spin: sourceBusy[firstSource.id] }" />
            {{ sourceBusy[firstSource.id] ? '同步中…' : '同步目录' }}
          </button>
        </div>
        <button class="link" @click="tab = 'sources'">管理镜像源<ChevronRight :size="15" /></button>
      </template>
      <template v-else-if="tab === 'local'">
        <HardDrive :size="34" /><strong>暂无本地镜像</strong>
        <button class="btn ghost" @click="tab = 'remote'">浏览远程镜像</button>
      </template>
      <template v-else><Database :size="34" /><strong>暂无镜像源</strong></template>
    </div>

    <table v-else-if="tab === 'remote'" class="remote" :aria-busy="busy.remote">
      <thead><tr>
        <th class="check"><input type="checkbox" aria-label="全选本页可下载镜像" :checked="allChecked"
          :indeterminate="selected.length > 0 && !allChecked" :disabled="!selectable.length || busy.remote"
          @change="selected = $event.target.checked ? selectable : []" /></th>
        <th>镜像名称 / 来源</th><th>版本</th><th>架构</th><th>格式</th><th>大小</th><th>SHA-256</th><th>操作</th>
      </tr></thead>
      <tbody>
        <tr v-for="r in data.remote" :key="r.id" :class="{ chosen: selected.includes(r.id) }">
          <td class="check"><input v-model="selected" type="checkbox" :value="r.id" :aria-label="'选择 ' + r.name"
            :disabled="!r.sha256 || busy.remote" /></td>
          <td class="identity">
            <div class="line">
              <ImageMark :name="r.name" :windows="windows(r.name)" />
              <div><strong>{{ r.name }}</strong><div class="meta">{{ r.source_name || sourceName(r.source_id) }}</div></div>
            </div>
          </td>
          <td data-label="版本">{{ r.version }}</td>
          <td data-label="架构" class="mono">{{ r.arch }}</td>
          <td data-label="格式"><span class="format">{{ r.format.toUpperCase() }}</span></td>
          <td data-label="大小">{{ size(r.size_bytes) }}</td>
          <td data-label="SHA-256">
            <button v-if="r.sha256" class="link digest" title="查看 SHA-256" @click="inspect(r)">
              <ShieldCheck :size="15" />查看
            </button>
            <span v-else class="warning">缺失</span>
          </td>
          <td class="ops">
            <div class="line">
              <RouterLink v-if="ready(r)" class="link" :to="vmRoute(ready(r))"
                :title="`在 ${nodeName(ready(r).node_id)} 上创建虚拟机`">创建虚拟机</RouterLink>
              <button v-else-if="inProgress(r)" class="link" @click="viewLocal('active')">
                <LoaderCircle :size="15" class="spin" />进行中
              </button>
              <button v-if="r.sha256" class="link" :disabled="busy.remote" @click="download([r])"
                :title="ready(r) || inProgress(r) ? '下载到其他节点' : '下载镜像'">
                <Download :size="15" /><span v-if="!ready(r) && !inProgress(r)">下载</span>
              </button>
              <span v-else-if="!ready(r) && !inProgress(r)" class="meta">缺少校验值</span>
            </div>
          </td>
        </tr>
      </tbody>
    </table>
    <table v-else-if="tab === 'local'" class="local">
      <thead><tr><th>镜像名称 / 来源</th><th>节点</th><th>大小</th><th>状态</th><th>更新时间</th><th>操作</th></tr></thead>
      <tbody>
        <tr v-for="item in visibleItems" :key="item.id">
          <td class="identity">
            <div class="line">
              <ImageMark :name="item.name" :windows="item.os_type === 'windows'" />
              <div><strong>{{ item.name }}</strong>
                <div class="meta">{{ item.os_type === 'windows' ? 'Windows' : 'Linux' }} · {{ sourceName(item.source_id) }}</div>
              </div>
            </div>
          </td>
          <td data-label="节点" :title="item.node_id">{{ nodeName(item.node_id) }}</td>
          <td data-label="大小">{{ size(item.size_bytes) }}</td>
          <td data-label="状态">
            <span class="status" :class="statusColor(item.pull_state)">
              <LoaderCircle v-if="pullActive(item.pull_state)" class="spin" :size="14" />
              {{ stateLabels[item.pull_state] || item.pull_state }}
            </span>
            <div v-if="item.error_code" class="failure">{{ errText({ code: item.error_code, message: item.error_code }) }}</div>
          </td>
          <td data-label="更新时间">{{ fmtTime(item.updated_at) }}</td>
          <td class="ops">
            <RouterLink v-if="canCreate(item)" class="link" :to="vmRoute(item)"><Plus :size="15" />创建虚拟机</RouterLink>
            <template v-else-if="item.pull_state === 'failed' && item.remote_image_id && !item.platform">
              <span class="meta" v-if="sourceDisabled(item.source_id)">来源已停用</span>
              <button v-else class="link" @click="retry(item)"><RotateCw :size="15" />重试</button>
            </template>
            <RouterLink v-else-if="pullActive(item.pull_state)" class="link" to="/tasks">查看任务</RouterLink>
            <span v-else class="meta">暂无操作</span>
          </td>
        </tr>
      </tbody>
    </table>
    <table v-else class="sources">
      <thead><tr>
        <th class="check"><input type="checkbox" aria-label="全选本页可同步源" :disabled="!syncable.length"
          :checked="!!syncable.length && selectedSources.length === syncable.length"
          :indeterminate="!!selectedSources.length && selectedSources.length !== syncable.length"
          @change="selectedSources = $event.target.checked ? syncable : []" /></th>
        <th>镜像源</th><th>类型<span class="wide"> / 优先级</span></th><th>状态</th>
        <th title="提供 SHA-256 校验值的镜像数 / 镜像总数">有校验值<span class="wide"> / 总数</span></th><th>最近同步</th><th>操作</th>
      </tr></thead>
      <tbody>
        <tr v-for="s in visibleItems" :key="s.id" :class="{ chosen: selectedSources.includes(s.id) }">
          <td class="check"><input v-model="selectedSources" type="checkbox" :value="s.id" :aria-label="`选择 ${s.name}`"
            :disabled="!syncable.includes(s.id)" /></td>
          <td class="identity">
            <div class="line">
              <ImageMark :name="s.name" :windows="s.name.includes('windows')" />
              <div>
                <strong>{{ s.name }}</strong>
                <div class="source-info">
                  {{ s.platform ? '平台预置' : '租户自建' }}
                  <button v-if="s.description" class="link" @click="sourceDetail = s">来源说明</button>
                </div>
              </div>
            </div>
          </td>
          <td data-label="类型">{{ kinds[s.kind] || s.kind }}<div class="meta">优先级 {{ s.priority }}</div></td>
          <td data-label="状态"><span class="status" :class="s.state === 'active' ? 'ok' : ''">{{ s.state === 'active' ? '已启用' : '已停用' }}</span></td>
          <td data-label="有校验值 / 总数">
            <span class="coverage" :class="{ warning: s.checksum_count < s.image_count, ok: s.image_count && s.checksum_count === s.image_count }">
              <ShieldCheck :size="15" />{{ s.checksum_count ?? 0 }} / {{ s.image_count ?? 0 }}
            </span>
          </td>
          <td data-label="最近同步" class="sync-result">
            <span :class="syncStatus(s) === 'syncing' ? 'working' : syncStatus(s) === 'failed' ? 'bad' : ''">
              {{ syncLabels[syncStatus(s)] }}
            </span>
            <div class="meta" v-if="s.sync_updated_at || s.last_synced_at">{{ fmtTime(s.sync_updated_at || s.last_synced_at) }}</div>
            <div class="failure" v-if="s.sync_error_code" :title="s.sync_error_code">
              {{ errorLabel(s.sync_error_code) }}
            </div>
            <div class="meta" v-if="s.sync_state === 'failed' && s.last_synced_at">上次成功 {{ fmtTime(s.last_synced_at) }}</div>
          </td>
          <td class="ops">
            <div class="line">
              <template v-if="s.state === 'active'">
                <button class="link sync-action" :disabled="!!sourceBusy[s.id]" @click="sync(s)"
                  :aria-label="sourceBusy[s.id] === 'sync' ? '同步中' : '同步'" title="同步目录">
                  <RefreshCw :size="14" :class="{ spin: sourceBusy[s.id] === 'sync' }" />
                  <span>{{ sourceBusy[s.id] === 'sync' ? '同步中' : '同步' }}</span>
                </button>
                <button class="link" @click="browse(s)">查看镜像</button>
              </template>
              <button v-if="!s.platform" class="link" title="编辑镜像源" aria-label="编辑镜像源"
                :disabled="!!sourceBusy[s.id]" @click="sourceForm = { source: s }"><Pencil :size="15" /></button>
              <button v-if="!s.platform" class="link secondary" :disabled="!!sourceBusy[s.id]" @click="toggle(s)">
                {{ s.state === 'active' ? '停用' : '启用' }}
              </button>
            </div>
          </td>
        </tr>
      </tbody>
    </table>

    <footer v-if="count && !errors[tab]" class="pager">
      <span>共 {{ count }} 条</span>
      <button v-if="hasFilters" class="link" @click="clearFilters">清空筛选</button>
      <template v-if="pages > 1">
        <button class="icon push" aria-label="上一页" title="上一页" :disabled="!currentPage || busy[tab]" @click="currentPage--"><ChevronLeft :size="16" /></button>
        <span>{{ currentPage + 1 }} / {{ pages }}</span>
        <button class="icon" aria-label="下一页" title="下一页" :disabled="currentPage + 1 >= pages || busy[tab]" @click="currentPage++"><ChevronRight :size="16" /></button>
      </template>
    </footer>
    <div v-if="tab === 'remote' && count" class="note"><Info :size="14" />镜像由第三方源提供，下载时将核对来源提供的 SHA-256。</div>

    <ImageDialog v-if="detail" title="SHA-256 校验值" @close="detail = null">
      <strong>{{ detail.name }}</strong>
      <p class="meta">{{ detail.source_name || sourceName(detail.source_id) }} · {{ detail.version }} · {{ detail.arch }}</p>
      <pre class="code">{{ detail.sha256 }}</pre>
      <p v-if="copyStatus" role="status">{{ copyStatus }}</p>
      <div class="actions"><button class="btn" @click="copyHash"><Copy :size="15" />复制校验值</button></div>
    </ImageDialog>
    <ImageDialog v-if="sourceDetail" title="来源说明" @close="sourceDetail = null">
      <strong>{{ sourceDetail.name }}</strong>
      <p class="description">{{ sourceDetail.description }}</p>
    </ImageDialog>
    <ImageSourceForm v-if="sourceForm" :source="sourceForm.source" @close="sourceForm = null" @saved="sourceSaved" />
    <ImageDownload v-if="batch" :images="batch.images" :retry="batch.retry" :nodes="data.nodes" :node-error="errors.nodes"
      :occupied="occupiedNodes"
      @close="batch = null" @submitted="submitted" />
  </section>
</template>

<script setup>
import { ref, computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  ChevronLeft, ChevronRight, CircleAlert, CloudDownload, Copy, Database, Download,
  HardDrive, Info, LoaderCircle, Pencil, Plus, RefreshCw, RotateCw, Search, SearchX, ShieldCheck,
} from 'lucide-vue-next'
import ImageMark from '../components/ImageMark.vue'
import ImageDialog from '../components/ImageDialog.vue'
import ImageDownload from '../components/ImageDownload.vue'
import ImageSourceForm from '../components/ImageSourceForm.vue'
import { fmtBytes, short, copyText } from '../api.js'
import { errorLabel, errText, fmtTime, toastOk } from '../ui.js'
import { pageSize, pullActive, syncStatus, useImageMarket } from './useImageMarket.js'

const { data, busy, errors, sourceBusy, page, filters, total, selected, active, filtered, load, refresh, reset, sync, toggle } = useImageMarket()
const route = useRoute(), router = useRouter()
const routeTab = () => ['local', 'sources'].includes(route.query.tab) ? route.query.tab : 'remote'
const tab = ref(routeTab()), batch = ref(null), detail = ref(null), copyStatus = ref('')
watch(() => route.query.tab, () => { tab.value = routeTab() })
watch(tab, value => {
  if (routeTab() !== value) router.replace({ query: { ...route.query, tab: value === 'remote' ? undefined : value } })
})
const sourceKind = ref(''), sourceResult = ref(''), sourceForm = ref(null), sourceDetail = ref(null), selectedSources = ref([])
const localQuery = ref(''), localState = ref(''), localNode = ref(''), sourceQuery = ref(''), sourceState = ref('')
const syncID = ref(''), listPage = ref(0)
const kinds = { domestic: '国内源', overseas: '海外源', custom: '自定义源' }
const syncLabels = { idle: '尚未同步', syncing: '同步中', succeeded: '同步成功', failed: '同步失败', cancelled: '已取消', unknown: '结果未知' }
const stateLabels = {
  pending: '排队中', downloading: '下载中', verifying: '校验中', converting: '转换中',
  injecting: '初始化中', available: '可用', failed: '失败', retired: '已下架',
}
const statusColor = state => pullActive(state) ? 'working' : ({ available: 'ok', failed: 'bad' })[state]
const size = bytes => bytes ? fmtBytes(bytes) : '未知'
const windows = name => /(^|[-_. ])win(dows|\d|[-_. ])/i.test(name)
const nodeName = id => data.nodes.find(n => n.id === id)?.hostname || short(id) || '未分配'
const sourceName = id => data.sources.find(s => s.id === id)?.name || short(id) || '来源未知'
const sourceDisabled = id => data.sources.some(s => s.id === id && s.state === 'disabled')
const localNodes = computed(() => [...new Set(data.local.map(item => item.node_id).filter(Boolean))])
const enabledSources = computed(() => data.sources.filter(s => s.state === 'active'))
const firstSource = computed(() => enabledSources.value.find(s => s.id === syncID.value) || enabledSources.value[0])
const tabs = computed(() => [
  { key: 'remote', label: '远程镜像', count: total.value, icon: CloudDownload },
  { key: 'local', label: '本地镜像', count: data.local.length, icon: HardDrive },
  { key: 'sources', label: '镜像源', count: data.sources.length, icon: Database },
])
const selectable = computed(() => data.remote.filter(r => r.sha256).map(r => r.id))
const allChecked = computed(() => selectable.value.length > 0 && selected.value.length === selectable.value.length)
const canCreate = item => item.pull_state === 'available' && item.node_id && item.size_bytes > 0
const ready = row => data.local.find(item => item.remote_image_id === row.id && canCreate(item))
const inProgress = row => data.local.some(item => item.remote_image_id === row.id && pullActive(item.pull_state))
const occupiedNodes = computed(() => {
  if (batch.value?.images.length !== 1) return []
  const remoteID = batch.value.images[0].id
  return data.local.filter(i => i.node_id && i.remote_image_id === remoteID &&
    (i.pull_state === 'available' || pullActive(i.pull_state))).map(i => i.node_id)
})
const vmRoute = item => ({ path: '/vms', query: { image_id: item.id } })
const matches = (text, query) => text.toLowerCase().includes(query.trim().toLowerCase())
const list = computed(() => {
  if (tab.value === 'local') {
    return data.local.filter(item =>
      (!localState.value || (localState.value === 'active' ? pullActive(item.pull_state) : localState.value === item.pull_state)) &&
      (!localNode.value || item.node_id === localNode.value) &&
      matches(`${item.name} ${nodeName(item.node_id)}`, localQuery.value))
  }
  return data.sources.filter(s => (!sourceState.value || s.state === sourceState.value) &&
    (!sourceKind.value || sourceKind.value === s.kind) && (!sourceResult.value || syncStatus(s) === sourceResult.value) &&
    matches(`${s.name} ${s.description || ''}`, sourceQuery.value))
})
const count = computed(() => tab.value === 'remote' ? total.value : list.value.length)
const pages = computed(() => Math.ceil(count.value / pageSize))
const currentPage = computed({
  get: () => tab.value === 'remote' ? page.value : listPage.value,
  set: value => { if (tab.value === 'remote') page.value = value; else listPage.value = value },
})
const visibleItems = computed(() => list.value.slice(listPage.value * pageSize, (listPage.value + 1) * pageSize))
const hasFilters = computed(() => tab.value === 'remote' ? filtered.value : tab.value === 'local'
  ? localQuery.value || localState.value || localNode.value : sourceQuery.value || sourceState.value || sourceKind.value || sourceResult.value)
const syncable = computed(() => tab.value !== 'sources' ? [] : visibleItems.value
  .filter(s => s.state === 'active' && !sourceBusy.value[s.id]).map(s => s.id))
watch(syncable, ids => { selectedSources.value = selectedSources.value.filter(id => ids.includes(id)) })
watch([localQuery, localState, localNode, sourceQuery, sourceState, sourceKind, sourceResult, tab], () => { listPage.value = 0 })
watch(pages, max => { if (listPage.value >= max) listPage.value = Math.max(0, max - 1) })

function clearFilters() {
  if (tab.value === 'remote') reset()
  else if (tab.value === 'local') localQuery.value = localNode.value = localState.value = ''
  else sourceQuery.value = sourceState.value = sourceKind.value = sourceResult.value = ''
}
function viewLocal(state) {
  tab.value = 'local'
  clearFilters()
  localState.value = state
  listPage.value = 0
}
function browse(source) {
  reset()
  filters.source_id = source.id
  page.value = 0
  tab.value = 'remote'
}
function syncSelected() {
  sync(visibleItems.value.filter(s => selectedSources.value.includes(s.id)))
  selectedSources.value = []
}
function sourceSaved() {
  if (!sourceForm.value.source) {
    clearFilters()
    listPage.value = 0
  }
  sourceForm.value = null
  load('sources')
}
function download(rows) {
  batch.value = { images: rows.map(row => ({ ...row, os_type: windows(row.name) ? 'windows' : 'linux' })) }
}
function retry(item) {
  batch.value = { retry: true, images: [{
    name: item.name, id: item.remote_image_id, node_id: item.node_id,
    source_name: sourceName(item.source_id), os_type: item.os_type,
  }] }
}
function submitted(ids, complete) {
  selected.value = selected.value.filter(id => !ids.includes(id))
  if (complete) {
    batch.value = null
    viewLocal('')
    toastOk(`已提交 ${ids.length} 个下载请求`)
  }
  load('local', true)
}
function inspect(row) { detail.value = row; copyStatus.value = '' }
async function copyHash() {
  try { await copyText(detail.value.sha256); copyStatus.value = '校验值已复制' }
  catch { copyStatus.value = '复制失败，请手动选择校验值。' }
}
</script>

<style scoped>
.market { container-type: inline-size; --subtle: #61748b; --action: #1465cf; }
.line, .views, .btn, .link, .icon, .status, .note, .notice { display: flex; align-items: center; gap: 7px; }
.line > *, .tools > * { min-width: 0; }
.market :deep(.lucide) { flex: none; }
.heading { gap: 14px; margin-bottom: 12px; }
h1 { margin: 0 auto 0 0; letter-spacing: 0; }
.push { margin-left: auto; }
button { font-family: inherit; }
button:focus-visible, a:focus-visible, summary:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
.icon, .pager .icon { padding: 0; width: 34px; height: 34px; justify-content: center; }
.link, .pager .link {
  padding: 0; border: none; background: none; color: var(--action); cursor: pointer;
  display: inline-flex; gap: 4px; white-space: nowrap; font-size: 13px; font-weight: 500; min-height: 30px;
}
.link:hover { text-decoration: underline; }
.link:disabled { opacity: .5; cursor: not-allowed; text-decoration: none; }
.secondary { color: var(--text-2); }
.views { gap: 28px; border-bottom: 1px solid var(--border-2); }
.views button {
  display: inline-flex; align-items: center; gap: 7px; background: none;
  color: var(--text-2); padding: 12px 1px; margin-bottom: -1px; font-size: 14px;
  cursor: pointer; border: none; border-bottom: 2px solid transparent; white-space: nowrap;
}
.views button:hover, .views button[aria-pressed=true] { color: var(--action); }
.views button[aria-pressed=true] { border-color: var(--accent); font-weight: 600; }
.views span {
  background: #eaf0f6; color: #536a82; min-width: 22px; padding: 2px 6px;
  border-radius: 5px; font-variant-numeric: tabular-nums; font-size: 12px;
}
.views [aria-pressed=true] span { background: #dfeeff; color: var(--action); }
.tools { margin: 20px 0 14px; gap: 10px; }
.tools input, .tools select, .tools .btn { height: 37px; font-family: inherit; border-radius: 6px; }
.tools select { width: 160px; text-overflow: ellipsis; }
.tools .btn { justify-content: center; min-width: 124px; white-space: nowrap; padding: 0 10px; }
.tools .btn:disabled { color: #526980; border: 1px solid var(--border-2); background: #eef3f9; opacity: .85; }
.remote-tools select:nth-of-type(1) { width: 185px; }
.remote-tools select:nth-of-type(n+2) { width: 115px; }
.source-tools select { width: 110px; }
.source-tools select:last-of-type { width: 135px; }
.source-tools .search { flex-basis: 160px; }
.source-info, .coverage { display: inline-flex; align-items: center; gap: 5px; }
.source-info { display: flex; flex-wrap: wrap; margin-top: 3px; gap: 4px 10px; font-size: 12px; color: var(--subtle); }
.source-info .link { font-size: 12px; min-height: 20px; }
.description { line-height: 1.7; white-space: pre-wrap; }
.search { position: relative; flex: 1 1 180px; }
.search svg { position: absolute; left: 12px; top: 11px; color: var(--subtle); }
.search input { width: 100%; padding-left: 36px; }
.search input::placeholder { color: #7489a1; }
table { table-layout: fixed; border-radius: 8px; }
td, th { padding: 12px; overflow-wrap: anywhere; }
td { color: var(--text-2); font-variant-numeric: tabular-nums; line-height: 1.5; }
th { background: #edf3fa; color: #455c74; }
tbody tr:hover { background: #f7faff; }
tr.chosen, tr.chosen:hover { background: #edf6ff; }
table[aria-busy=true] tbody { opacity: .65; }
.remote th:nth-child(3) { width: 11%; }
.remote th:nth-child(4) { width: 100px; }
.remote th:nth-child(5) { width: 92px; }
.remote th:nth-child(6) { width: 96px; }
.remote th:nth-child(7) { width: 93px; }
.remote th:last-child { width: 138px; }
.local th:first-child { width: 30%; }
.local th:nth-child(3) { width: 90px; }
.local th:last-child { width: 126px; }
.sources th:nth-child(3) { width: 116px; }
.sources th:nth-child(4) { width: 92px; }
.sources th:nth-child(5) { width: 138px; }
.sources th:nth-child(6) { width: 19%; }
.sources th:last-child { width: 234px; }
.check { width: 40px; text-align: right; padding-right: 1px; }
input[type=checkbox] { margin: 0; vertical-align: middle; accent-color: var(--accent); width: 15px; height: 15px; cursor: pointer; }
input[type=checkbox]:disabled { cursor: not-allowed; }
.identity .line { gap: 11px; }
.identity strong { color: var(--text); font-weight: 600; font-size: 14px; }
.meta, .note, footer { font-size: 12px; color: var(--subtle); }
.meta { margin-top: 3px; }
.format { color: #415872; background: #f0f4f8; font-size: 11px; font-weight: 600; border-radius: 4px; padding: 3px 6px; }
.digest, .ok { color: #137650; }
.warning { color: #9c5700; }
.status { gap: 5px; }
.status:not(.working)::before { content: ''; width: 7px; height: 7px; background: currentColor; border-radius: 50%; }
.bad, .failure, .notice { color: #b22f2f; }
.failure { font-size: 12px; margin-top: 4px; }
.working { color: var(--action); }
th:last-child, .ops { text-align: right; padding-right: 18px; }
.ops .line { gap: 14px; justify-content: flex-end; flex-wrap: wrap; }
.ops .line > * { flex: none; }
.empty {
  min-height: 275px; display: flex; flex-direction: column; align-items: center; justify-content: center;
  gap: 14px; color: var(--subtle); border-block: 1px solid var(--border-2);
}
.empty strong { color: var(--text-2); font-size: 15px; }
.empty .form-row { margin: 0; max-width: 100%; justify-content: center; }
.empty select { max-width: min(100%, 280px); }
.notice { background: #fff1ee; padding: 12px; flex-wrap: wrap; overflow-wrap: anywhere; }
.pager { font-variant-numeric: tabular-nums; gap: 12px; flex-wrap: wrap; }
.note { line-height: 1.6; }
.spin { animation: rotate 1.5s linear infinite; }
@keyframes rotate { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spin { animation: none; } }
@container (max-width: 960px) {
  .remote th:nth-child(4) { width: 80px; }
  .remote th:nth-child(5), .remote th:nth-child(7) { width: 72px; }
  .remote th:nth-child(6) { width: 78px; }
  .remote th:last-child { width: 119px; }
  .sources th:nth-child(3) { width: 99px; }
  .sources th:nth-child(4) { width: 74px; }
  .sources th:nth-child(5) { width: 118px; }
  .sources th:last-child { width: 201px; }
  .sources .identity :deep(.image-mark) { display: none; }
  td, th { padding: 10px 7px; }
  th:last-child, .ops { padding-right: 10px; }
  .ops .line { gap: 9px; }
  .check { width: 29px; }
  .identity .line { gap: 6px; }
  .remote-tools select:nth-of-type(1) { width: 150px; }
  .remote-tools select:nth-of-type(n+2) { width: 100px; }
}
@container (min-width: 746px) and (max-width: 855px) {
  .sources .wide { display: none; }
  .sources th:last-child { width: 161px; }
  .sources .sync-action span { display: none; }
  .sources th:nth-child(3) { width: 76px; }
  .sources th:nth-child(5) { width: 82px; }
  .source-tools { display: grid; grid-template-columns: minmax(0, 1fr) 95px 95px 119px 110px 112px; gap: 7px; }
  .source-tools select, .source-tools select:last-of-type, .source-tools .btn {
    width: 100%; min-width: 0; padding-inline: 4px;
  }
}
@container (max-width: 745px) {
  .tools { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 8px; }
  .tools select, .remote-tools select:nth-of-type(n), .tools .btn { min-width: 0; width: 100%; }
  .search { grid-column: 1 / -1; }
  table, thead, tbody { display: block; }
  table { background: none; border: 0; box-shadow: none; overflow: visible; }
  thead th:not(.check), .local thead { display: none; }
  thead tr, thead .check { display: block; }
  thead .check { text-align: left; width: fit-content; padding: 0 0 9px 4px; background: transparent; border: 0; }
  thead .check::after { content: '全选本页'; margin-left: 7px; font-size: 12px; }
  tbody { display: grid; gap: 10px; }
  tbody tr {
    display: grid; grid-template-columns: 1fr 1fr; gap: 10px; padding: 13px 14px;
    position: relative; background: #fff; border: 1px solid var(--border-2); border-radius: 8px;
  }
  td { min-width: 0; display: block; padding: 0; border: 0; }
  .identity, .ops { grid-column: 1 / -1; }
  .identity { padding-bottom: 10px; border-bottom: 1px solid var(--border); }
  .remote .identity, .sources .identity { padding-right: 26px; }
  td.check { position: absolute; right: 14px; top: 19px; }
  td[data-label] { display: flex; flex-wrap: wrap; align-items: center; gap: 2px 7px; }
  td[data-label]::before { content: attr(data-label); font: 12px/1.6 sans-serif; color: var(--subtle); }
  .ops { padding: 0; align-self: center; }
  .remote .ops { grid-column: 2; }
  .ops .line { gap: 12px; }
  .ops .link { min-height: 34px; }
  .failure { width: 100%; }
  .sources .sync-result, .sources td:nth-child(5) { grid-column: 1 / -1; }
  .sources .identity :deep(.image-mark) { display: grid; }
  .source-tools select:last-of-type { grid-column: 1 / -1; width: 100%; }
  .source-tools .btn { padding-inline: 3px; gap: 4px; }
  .local td:nth-child(4), .local td:nth-child(5) { grid-column: 1 / -1; }
}
@container (max-width: 450px) {
  .heading { margin-bottom: 6px; gap: 8px; }
  .views { gap: 0; justify-content: space-between; }
  .views button { font-size: 13px; gap: 4px; }
  .views span { font-size: 11px; padding: 1px 4px; min-width: 17px; }
  .views svg { display: none; }
  .tools { margin: 14px 0; }
  .pager { gap: 6px; }
  .pager .icon { width: 29px; height: 29px; }
  .remote td:nth-child(7) { gap: 4px; }
}
@container (max-width: 340px) {
  .views span { display: none; }
  .remote .ops .line { gap: 7px; }
  tbody tr { padding: 12px 10px; gap: 8px; }
}
</style>
