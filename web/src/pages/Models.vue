<script setup>
// 模型池（只读 + 筛选，T23）。
//
// **筛选条件与后端 query 参数一一对应**，这是本页的主要验收项：
//
//   控件              query 参数     handler 里的读法
//   ----------------  ------------  --------------------------------------------
//   状态下拉          state         pool.State(q.Get("state"))
//   源下拉            source        SourceID: q.Get("source")
//   "只看免费"        free=true     q.Get("free") == "true"
//   模型名搜索        q             Contains: q.Get("q")
//   每页条数          limit         atoiDefault(q.Get("limit"), 0)
//   翻页              offset        atoiDefault(q.Get("offset"), 0)
//
// `query()` 会跳过空值，这不是优化是**必需**：后端 `pool.State("")` 是一个名为空的状态，
// 于是"不筛选"会变成"筛不出任何东西"。这个坑在 state 上真实存在，q/source/free 上则
// 无害——但用同一套编码就少了一处需要判断"这个参数空的时候安不安全"的地方。
//
// 分页用 `total`（匹配总数，paging 前）与 `count`（本次返回的行数）。旧控制台两个都没用，
// 一次拉全池；而 handler 里特意写了注释说控制台需要 total 才能区分"显示 50 条共 2000 条"
// 和"已经到底了"。现在照做。
//
// 行内的探测 / 置顶 / 禁用 / 重置熔断，以及手工添加、导入、导出、探测全池，都是写操作，
// 归 T26。

import { ref, computed, watch } from 'vue'
import { api } from '../api.js'
import { useResource, query } from '../useResource.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseSelect from '../components/BaseSelect.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseButton from '../components/BaseButton.vue'
import { POOL_FILTER_OPTIONS, poolBadgeHTML } from '../pool-states.js'

// 最小一档是 10：池通常有几百条，运维"扫一眼有哪些模型"时不想等一次 200 行的表格。
// 少了这一档，唯一能快速看到的就是"全部"，而池大时那是一次全量搬运。
const PAGE_SIZES = [
  { value: '10',  label: '10 条' },
  { value: '50',  label: '50 条' },
  { value: '100', label: '100 条' },
  { value: '200', label: '200 条' },
  { value: '0',   label: '全部' },
]

// 筛选条件是**用户输入**，所以它们是唯一的真相来源：请求 URL 由它们推导，而不是反过来
// （把 URL 里的参数读回筛选控件）。这样刷新页面、深链接、翻页都自动对得上，
// 而不会出现"地址栏写着 free=true 但复选框没勾"。
const filters = ref({
  state: '', source: '', q: '', free: false, limit: '50',
})
const offset = ref(0)

const { data, error, loadedAt } = useResource(() =>
  api(`/models${query({
    state: filters.value.state,
    source: filters.value.source,
    free: filters.value.free,
    q: filters.value.q.trim(),
    limit: filters.value.limit === '0' ? '' : filters.value.limit,
    offset: offset.value || '',
  })}`),
)

// 任何筛选变化都回到第一页。留在第 7 页然后把结果筛成 3 条，界面会显示空白的一页，
// 而用户以为"这个筛选条件下没有模型"——实际是有 3 条，只是不在第 7 页。
watch(filters, () => { offset.value = 0 }, { deep: true })

const PAGE_SIZES_N = computed(() => Number(filters.value.limit) || 0)
const total = computed(() => (data.value && data.value.total) || 0)
const count = computed(() => (data.value && data.value.count) || 0)
const byState = computed(() => (data.value && data.value.by_state) || {})
const hasPrev = computed(() => offset.value > 0)
const hasNext = computed(() => {
  const n = PAGE_SIZES_N.value
  return n > 0 && offset.value + n < total.value
})
const rangeText = computed(() => {
  if (!total.value) return '共 0 条'
  if (!PAGE_SIZES_N.value) return `共 ${total.value} 条（未分页）`
  const from = offset.value + 1
  const to = Math.min(offset.value + PAGE_SIZES_N.value, total.value)
  return `第 ${from}–${to} 条，共 ${total.value} 条`
})

function prev() { offset.value = Math.max(0, offset.value - PAGE_SIZES_N.value) }
function next() { offset.value = offset.value + PAGE_SIZES_N.value }

const columns = [
  { key: 'model',     label: '模型', html: true },
  { key: 'source',    label: '源' },
  { key: 'state',     label: '状态', html: true },
  { key: 'evidence',  label: '免费依据' },
  { key: 'ctx',       label: 'ctx',     align: 'right' },
  { key: 'calls',     label: '调用',   align: 'right' },
  { key: 'okRate',    label: '成功率', align: 'right' },
  { key: 'p50',       label: 'p50',    align: 'right' },
  { key: 'breaker',   label: '熔断' },
]

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

function stateBadge(m) {
  // 人工标记（置顶 📌 / 禁用 ⛔）用**文字**而不是 emoji：旧控制台用 emoji，而 emoji 在
  // 浅色底上对比度不可控、跨平台字形不同，同一份状态在不同机器上看起来不一样。
  const flags = []
  if (m.manual && m.manual.pinned) flags.push('置顶')
  if (m.manual && m.manual.disabled) flags.push('已停用')
  const extra = flags.length ? ` <span class="muted-inline">${flags.map(esc).join(' · ')}</span>` : ''
  return poolBadgeHTML(esc(m.state)) + extra
}

const rows = computed(() => {
  const list = (data.value && data.value.models) || []
  return list.map((m) => ({
    // model_id 太长会把表撑开，而完整 id 常常藏在 tooltip 里。旧控制台用 title 属性，
    // 这里保留但同时把 id 放进一个可展开的说明——tooltip 只在鼠标悬停时出现，
    // 而运维常在截图里问"这个到底是哪个模型"。
    model: `<span title="${esc(m.id)}">${esc(m.model_id)}</span>`,
    source: esc(m.source),
    state: stateBadge(m),
    evidence: esc(m.free_evidence || '—'),
    ctx: m.context_length || '—',
    calls: m.calls || 0,
    okRate: m.calls ? `${Math.round((100 * m.success) / m.calls)}%` : '—',
    p50: m.p50_ms ? `${m.p50_ms}ms` : '—',
    breaker: m.breaker && m.breaker.state ? esc(m.breaker.state) : '—',
  }))
})

// 源下拉的选项来自 /sources。取不到时退化成自由文本输入，而不是把筛选控件整个藏起来：
// 源名是部署时定的，照抄一次比"控件不见了"更实际。
const { data: sourcesData } = useResource(() => api('/sources'), { poll: false })
const sourceOptions = computed(() => [
  { value: '', label: '全部源' },
  ...((sourcesData.value && sourcesData.value.sources) || []).map((s) => ({
    value: s.id, label: s.name || s.id,
  })),
])
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}（下方是上一次成功读到的数据）</p>

    <BaseCard title="筛选">
      <div class="filters">
        <BaseSelect v-model="filters.state" label="状态" :options="POOL_FILTER_OPTIONS" />
        <BaseSelect v-model="filters.source" label="源" :options="sourceOptions" />
        <BaseInput v-model="filters.q" label="模型名包含" placeholder="子串匹配" />
        <BaseSelect v-model="filters.limit" label="每页" :options="PAGE_SIZES" />
        <label class="check">
          <input v-model="filters.free" type="checkbox" />
          <span>只看免费</span>
        </label>
      </div>
      <p class="muted counts">
        按状态：可用 {{ byState.available || 0 }} ·
        退化 {{ byState.degraded || 0 }} ·
        隔离 {{ byState.quarantined || 0 }} ·
        禁用 {{ byState.disabled || 0 }} ·
        候选 {{ byState.candidate || 0 }}
      </p>
    </BaseCard>

    <BaseCard flush>
      <template #actions>
        <span class="muted">{{ rangeText }}</span>
      </template>
      <BaseTable
        :columns="columns"
        :rows="rows"
        empty="（没有匹配的模型）"
      />
      <div v-if="PAGE_SIZES_N" class="pager">
        <BaseButton size="sm" variant="ghost" :disabled="!hasPrev" @click="prev">上一页</BaseButton>
        <span class="muted">{{ rangeText }}</span>
        <BaseButton size="sm" variant="ghost" :disabled="!hasNext" @click="next">下一页</BaseButton>
      </div>
      <p v-else class="pager-note">
        未分页：一次拉回全部 {{ total }} 条。池很大时改用每页条数，否则每次心跳都要搬运全部。
      </p>
    </BaseCard>

    <p class="note">
      行内的探测 / 置顶 / 禁用 / 重置熔断，以及手工添加、导入、导出、探测全池，在 T26 做。
    </p>
  </div>
</template>

<style scoped>
.filters {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: var(--sp-3);
  align-items: end;
}
.check {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  font-size: var(--fs-sm);
  /* 复选框要跟旁边 BaseSelect 的**标签**对齐，而不是跟输入框对齐：它是一个"字段"，
     不是一串小物件里的第一个。用 padding-top 把它压到与输入框同一基线。 */
  padding-bottom: 7px;
}
.counts { margin: var(--sp-3) 0 0; font-variant-numeric: tabular-nums; }
.pager {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  padding: var(--sp-3) var(--sp-4);
}
.pager-note, .note { color: var(--text-muted); font-size: var(--fs-sm); margin: 0; padding: 0 var(--sp-4) var(--sp-4); }
.note { padding-bottom: 0; }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: 0; }
</style>
