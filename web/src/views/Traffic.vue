<template>
  <h1>流量包与计费</h1>
  <p class="muted">
    流量按"往外发了多少字节"计费。买流量包 = 预存一批流量额度，系统按购买顺序自动扣（先买的先用）；
    包里的流量用完或过期后，超出的部分按平台规则另行结算。
  </p>

  <div class="cards">
    <div class="card" v-for="w in wallets" :key="w.currency">
      <div class="label">钱包余额</div>
      <div class="value">{{ fmtMinor(w.balance_minor, w.currency) }}</div>
      <div class="sub">购买流量包时从这里扣钱</div>
    </div>
    <div class="card" v-if="!wallets.length">
      <div class="label">钱包余额</div>
      <div class="value">—</div>
      <div class="sub">还没有钱包（首次充值或购买时自动开通）</div>
    </div>
  </div>

  <h2>购买流量包</h2>
  <div class="card" style="max-width:860px;">
    <div class="label">选好商品和数量，确认后从钱包余额扣款</div>
    <div class="form-row">
      <select v-model="productId" style="min-width:280px">
        <option value="">选择商品</option>
        <option v-for="p in products" :key="p.id" :value="p.id">
          {{ p.name }} · {{ fmtBytes(p.bytes) }} · {{ fmtMinor(p.price_minor, p.currency) }} · 有效期 {{ Math.round(p.validity_seconds / 86400) }} 天
        </option>
      </select>
      <input v-model.number="quantity" type="number" min="1" max="1000" placeholder="数量" style="width:90px" />
      <button class="btn" :disabled="!productId || buying" @click="buy">{{ buying ? '购买中…' : '购买' }}</button>
    </div>
    <p class="muted" v-if="selectedProduct">
      共 {{ quantity }} 件，合计 <b class="warn-text">{{ totalText }}</b>
      ，从上面钱包余额扣减。
    </p>
    <p class="err" v-if="err">{{ err }}</p>
    <p class="muted" v-if="err && err.includes('insufficient_balance')">余额不足：请先联系平台充值（充值功能后续版本提供）。</p>
  </div>

  <h2>我的流量包（先买的先扣）</h2>
  <table v-if="packages.length">
    <thead><tr><th>包裹</th><th>总量</th><th>余量</th><th>消耗进度</th><th>过期时间</th></tr></thead>
    <tbody>
      <tr v-for="p in packages" :key="p.id">
        <td class="mono">{{ short(p.id) }}</td>
        <td class="mono">{{ fmtBytes(p.total_bytes) }}</td>
        <td class="mono" :class="low(p) ? 'warn-text' : ''">{{ fmtBytes(p.remaining_bytes) }}<span v-if="low(p)" title="余量 <10%"> ⚠</span></td>
        <td>
          <div class="progress" style="min-width:160px;">
            <i :style="{ width: usedPct(p), background: low(p) ? 'var(--warn)' : 'var(--accent)' }"></i>
          </div>
          <span class="muted">已用 {{ usedPct(p) }}</span>
        </td>
        <td class="muted">{{ fmtTime(p.expires_at) }}</td>
      </tr>
    </tbody>
  </table>
  <p v-else class="muted">暂无有效流量包。上方购买后立即到账。</p>
</template>

<script setup>
import { ref, computed, onMounted } from 'vue'
import { api, fmtBytes, fmtMinor, PLATFORM_TENANT_ID, short } from '../api.js'
import { toastOk, toastErr, confirmDialog, errText, fmtTime } from '../ui.js'

const wallets = ref([]), packages = ref([]), products = ref([])
const productId = ref(''), quantity = ref(1), buying = ref(false), err = ref('')

const selectedProduct = computed(() => products.value.find(p => p.id === productId.value))
const totalText = computed(() => {
  const p = selectedProduct.value
  if (!p) return ''
  const q = Math.max(1, Number(quantity.value) || 1)
  return fmtMinor(p.price_minor * q, p.currency)
})

const usedPct = (p) => {
  const total = Number(p.total_bytes), remaining = Number(p.remaining_bytes)
  if (!total) return '0%'
  return Math.min(100, Math.round(((total - remaining) / total) * 100)) + '%'
}
const low = (p) => Number(p.remaining_bytes) / Number(p.total_bytes) < 0.1

async function load() {
  try {
    const tid = PLATFORM_TENANT_ID
    const [data, ps] = await Promise.all([
      api.get(`/api/v1/tenants/${tid}/traffic-packages`),
      api.list('/api/v1/traffic-products'),
    ])
    wallets.value = (data && data.wallets) || []
    packages.value = (data && data.packages) || []
    products.value = ps
  } catch (e) {
    err.value = errText(e, '计费数据加载失败')
    toastErr(err.value)
  }
}

async function buy() {
  const p = selectedProduct.value
  if (!p) return
  const go = await confirmDialog({
    title: '确认购买流量包？',
    body: `${p.name} × ${quantity.value}，合计 ${totalText.value}，从钱包余额扣款。\n流量用于扣减出向（上传）用量，按购买顺序先买先用；有效期 ${Math.round(p.validity_seconds / 86400)} 天（自购买起算）。`,
    okText: '购买',
  })
  if (!go) return
  buying.value = true; err.value = ''
  try {
    await api.post(`/api/v1/tenants/${PLATFORM_TENANT_ID}/traffic-packages`,
      { product_id: productId.value, quantity: quantity.value })
    toastOk('购买成功，流量包已入账')
    productId.value = ''
    await load()
  } catch (e) {
    err.value = errText(e, '购买失败')
    toastErr(err.value)
  } finally { buying.value = false }
}

onMounted(load)
</script>
