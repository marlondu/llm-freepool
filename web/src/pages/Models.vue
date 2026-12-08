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
// 行内的探测 / 置顶 / 禁用 / 重置熔断，以及手工添加、导入、导出、探测全池，需要
// pool:edit（声明见 gateway-access.json 的 model-actions / model-form / model-import /
// model-probe-all）。**门开在按钮上**：读这一页只需要 pool:read，所以没有写权限的人看到
// 的是一张没有「操作」列的表、也看不到下面三个卡片——而不是一页"你不能操作"。
//
// 导出用 blob + <a download>，不经过服务端，所以它只需要 pool:read 就合理；但它导出的是
// **整个池**，而普通账户只应看到自己的密钥所触发的那些——池是部署级的公开信息，所以给它
// pool:read 就够。

import { ref, computed, watch } from 'vue'
import { api } from '../api.js'
import { useResource, query } from '../useResource.js'
import { allows } from '../session.js'
import { toast, toastError } from '../toast.js'
import { confirmDialog } from '../confirm.js'
import { validateImport } from '../import-check.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseSelect from '../components/BaseSelect.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseButton from '../components/BaseButton.vue'
import BaseCheck from '../components/BaseCheck.vue'
import BaseBadge from '../components/BaseBadge.vue'
import { POOL_FILTER_OPTIONS, poolBadgeHTML } from '../pool-states.js'

const canEditActions = allows('model-actions')
const canEditForm = allows('model-form')
const canImport = allows('model-import')
const canProbeAll = allows('model-probe-all')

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
  state: '', source: '', q: '', free: false, limit: '10',
})
const offset = ref(0)

const { data, error, loadedAt, load } = useResource(() =>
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

const columns = computed(() => {
  const cols = [
  { key: 'model',     label: '模型', html: true },
  { key: 'source',    label: '源' },
  { key: 'state',     label: '状态', html: true },
  { key: 'evidence',  label: '免费依据' },
  { key: 'ctx',       label: 'ctx',     align: 'right' },
  { key: 'params',    label: '参数',    align: 'right', html: true },
  { key: 'calls',     label: '调用',   align: 'right' },
  { key: 'okRate',    label: '成功率', align: 'right' },
  { key: 'p50',       label: 'p50',    align: 'right' },
  { key: 'breaker',   label: '熔断' },
  ]
  if (canEditActions) cols.push({ key: 'ops', label: '操作', html: true })
  return cols
})

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

// formatParams renders an estimated parameter count: integers stay whole
// ("120"), fractions keep one decimal ("1.7"). The unit ("B") is added by the
// caller so the column header and the cell cannot drift apart.
function formatParams(v) {
  const n = Number(v)
  if (!Number.isFinite(n)) return '?'
  return Number.isInteger(n) ? String(n) : n.toFixed(1)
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
    // 参数量是估算值（hugging_face_id / 名称 / 描述），未知时留空——空和"很小"
    // 是两件事，界面上不能看起来一样。
    params: m.estimated_params_b
      ? `<span title="${esc(m.size_evidence || '')}">${esc(formatParams(m.estimated_params_b))}B</span>`
      : '—',
    calls: m.calls || 0,
    okRate: m.calls ? `${Math.round((100 * m.success) / m.calls)}%` : '—',
    p50: m.p50_ms ? `${m.p50_ms}ms` : '—',
    breaker: m.breaker && m.breaker.state ? esc(m.breaker.state) : '—',
    ops: canEditActions ? opsHTML(m) : '',
  }))
})

/**
 * 行内按钮。**按钮的含义随状态改变，而标签始终说清楚现在点下去会发生什么**：
 * 已熔断才出现「重置熔断」，已置顶的按钮写「取消置顶」。让同一个按钮在不同状态下
 * 换标签，运维必须先推断当前状态才知道点了会发生什么。
 */
function opsHTML(m) {
  const manual = m.manual || {}
  const breakerOpen = !!(m.breaker && m.breaker.state)
  return (
    `<button class="row-btn" data-act="probe" data-id="${esc(m.id)}">探测</button> ` +
    `<button class="row-btn" data-act="pin" data-id="${esc(m.id)}" data-on="${!manual.pinned}">` +
      `${manual.pinned ? '取消置顶' : '置顶'}</button> ` +
    `<button class="row-btn" data-act="disable" data-id="${esc(m.id)}" data-on="${!manual.disabled}">` +
      `${manual.disabled ? '重新启用' : '停用'}</button>` +
    (breakerOpen
      ? ` <button class="row-btn" data-act="reset" data-id="${esc(m.id)}">重置熔断</button>`
      : '')
  )
}

// --- 行内操作 -------------------------------------------------------------
//
// 委托而不是逐行绑定：行是数据，每 5s 换一批。
async function onOps(e) {
  const btn = e.target.closest('button[data-act]')
  if (!btn || btn.disabled) return
  const id = btn.dataset.id
  const act = btn.dataset.act
  const model = ((data.value && data.value.models) || []).find((m) => m.id === id)
  const label = (model && model.model_id) || id

  if (act === 'probe') {
    btn.disabled = true
    try {
      // force: true —— 手动点的一定是想"现在就探"，而探测队列的排序是为了摊平预算，
      // 不 force 的话它会被排到队尾，看起来就是"点了没反应"。
      const report = await api('/models/probe', { method: 'POST', body: { id, force: true } })
      const r = (report.results || [])[0]
      if (r) {
        if (r.verdict !== 'pass') toastError(`${label}：${r.verdict}（${r.level}）`)
        else toast(`${label}：${r.verdict}（${r.level}）`)
      } else if (report.skipped_budget) {
        // 免费级别（L0/L1）仍会跑；说"没有可探测的条目"等于把额度耗尽
        // 伪装成条目不存在，而这两件事运维要做的事完全不同。
        toast(`${label}：今日 L2 探测额度已用完（预算跳过 ${report.skipped_budget} 次）`)
      } else if (report.skipped_source) {
        const why = Object.values(report.stopped_sources || {})[0] || '源已暂停'
        toast(`${label}：源已暂停探测（${why}）`)
      } else if (report.skipped_levels) {
        toast(`${label}：L1 无法判定，且探测级别不含 L2`)
      } else {
        toast(`${label}：没有可探测的条目（条目或源可能已停用）`)
      }
    } catch (err) {
      toastError(err.message)
    } finally {
      btn.disabled = false
      load()
    }
    return
  }

  if (act === 'pin' || act === 'disable') {
    const on = btn.dataset.on === 'true'
    const body = act === 'pin' ? { pinned: on } : { disabled: on }
    try {
      await api('/models/update', { method: 'POST', body: { id, ...body } })
      toast(act === 'pin'
        ? `${label} 已${on ? '置顶' : '取消置顶'}`
        : `${label} 已${on ? '停用' : '重新启用'}`)
    } catch (err) {
      toastError(err.message)
    }
    load()
    return
  }

  // 重置熔断：把熔断器清回闭合。**可恢复**（它会按真实失败率再打开），所以只问一句。
  const ok = await confirmDialog({
    title: '重置熔断器？',
    body: `「${label}」会立刻恢复参与路由。如果故障还在，它会按新的失败率再打开。`,
    confirmText: '重置',
  })
  if (!ok) return
  try {
    await api('/models/update', { method: 'POST', body: { id, reset_breaker: true } })
    toast(`${label} 的熔断器已重置`)
  } catch (err) {
    toastError(err.message)
  }
  load()
}

// --- 探测全池 -------------------------------------------------------------
async function onProbeAll() {
  const ok = await confirmDialog({
    title: '立即探测全池？',
    body: '会消耗 L2 探测额度，而额度按源计且很小。被每日预算挡下的部分会被跳过（结果里会说跳过几次）。',
    confirmText: '开始探测',
  })
  if (!ok) return
  try {
    const report = await api('/models/probe', { method: 'POST', body: { all: true, force: true } })
    toast(`探测完成：${report.probed} 次（预算跳过 ${report.skipped_budget}）`)
  } catch (err) {
    toastError(err.message)
  }
  load()
}

// --- 导出 -----------------------------------------------------------------
async function onExport() {
  try {
    const data = await api('/models/export')
    const blob = new Blob([JSON.stringify(data, null, 2)], { type: 'application/json' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = 'pool.json'
    a.click()
    // 立刻 revoke 会让部分浏览器的下载中断，所以放到下一个宏任务之后。
    setTimeout(() => URL.revokeObjectURL(url), 0)
    toast('已导出 pool.json')
  } catch (err) {
    toastError(err.message)
  }
}

// --- 手工添加 -------------------------------------------------------------
// 提交字段与旧控制台的 `#model-form` **逐项一致**。
const STATE_OPTIONS = [
  { value: 'candidate',   label: '候选' },
  { value: 'available',   label: '可用' },
  { value: 'degraded',    label: '退化' },
  { value: 'quarantined', label: '隔离' },
  { value: 'disabled',    label: '禁用' },
]
const blankAdd = () => ({
  sourceId: '', modelId: '', displayName: '', baseUrl: '', ctx: '',
  state: 'candidate', tools: false, vision: false, assumedFree: false,
})
const addForm = ref(blankAdd())
const adding = ref(false)
const addError = ref('')

async function onAdd() {
  addError.value = ''
  const f = addForm.value
  if (!f.sourceId.trim() || !f.modelId.trim()) {
    addError.value = '源 id 与模型 id 都不能为空——它们构成池的主键'
    return
  }
  adding.value = true
  try {
    await api('/models', {
      method: 'POST',
      body: {
        source_id: f.sourceId.trim(),
        model_id: f.modelId.trim(),
        display_name: f.displayName.trim(),
        base_url: f.baseUrl.trim(),
        context_length: Number(f.ctx || 0),
        tools: f.tools,
        vision: f.vision,
        assumed_free: f.assumedFree,
        state: f.state,
      },
    })
    toast(`已添加 ${f.modelId.trim()}`)
    addForm.value = blankAdd()
    load()
  } catch (err) {
    addError.value = err.message
  } finally {
    adding.value = false
  }
}

// --- 批量导入 -------------------------------------------------------------
const importText = ref('')
const importProblems = ref([])
const importMode = ref('merge')
const importing = ref(false)

async function runImport() {
  const check = validateImport(importText.value)
  if (!check.ok) {
    // 先给本地校验的结果，**不请求服务端**：形状不对时服务端只会回一句
    // `json: cannot unmarshal object into Go value of type []pool.Entry`。
    importProblems.value = check.problems
    return
  }
  importProblems.value = []

  const mode = importMode.value
  if (mode === 'replace') {
    // 覆盖导入会**先删掉池里每一个条目**（handleModelsImport 的 replace 分支）。
    // 它不可恢复，所以正文里写清"先导出"。
    const ok = await confirmDialog({
      title: '覆盖导入？',
      body: `这会先删除池里现有的全部 ${total.value} 个条目，再用你贴的内容替换。`
        + '不可恢复——建议先点「导出 pool.json」留一份。',
      confirmText: '覆盖导入',
      danger: true,
    })
    if (!ok) return
  }

  importing.value = true
  try {
    const res = await api('/models/import', {
      method: 'POST',
      body: { mode, entries: check.entries },
    })
    toast(`导入 ${res.imported} 条（${res.mode === 'replace' ? '覆盖' : '合并'}）`)
    importText.value = ''
    load()
  } catch (err) {
    // 服务端的拒绝也是可读的（它会说明是哪一条），所以原样显示。
    importProblems.value = [err.message]
  } finally {
    importing.value = false
  }
}

// 源下拉的选项来自 /sources。取不到时退化成自由文本输入，而不是把筛选控件整个藏起来：
// 源名是部署时定的，照抄一次比"控件不见了"更实际。
const { data: sourcesData } = useResource(() => api('/sources'), { poll: false })
const sourceOptions = computed(() => [
  { value: '', label: '全部源' },
  ...((sourcesData.value && sourcesData.value.sources) || []).map((s) => ({
    value: s.id, label: s.name || s.id,
  })),
])

// 路由策略（FR-4.7）：策略名同时是 /v1/models 里的虚拟模型名，所以模型池页正是
// 需要说明"客户端可以填哪些名字"的地方。卡片只读——改了任何设置会导致下一轮
// 轮询把表单冲掉，而编辑有自己的页面与保存语义。
//
// 不轮询：策略只在管理写操作里变，本页不触发写；每次刷新页面读一次足够。
const { data: policiesData } = useResource(() => api('/policies'), { poll: false })
const canEditPolicy = allows('policy-form')
const policyList = computed(() => (policiesData.value && policiesData.value.policies) || [])
const defaultPolicy = computed(() => (policiesData.value && policiesData.value.default) || 'auto')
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
        <BaseCheck v-model="filters.free" label="只看免费" />
      </div>
      <p class="muted counts">
        按状态：可用 {{ byState.available || 0 }} ·
        退化 {{ byState.degraded || 0 }} ·
        隔离 {{ byState.quarantined || 0 }} ·
        禁用 {{ byState.disabled || 0 }} ·
        候选 {{ byState.candidate || 0 }}
      </p>
    </BaseCard>

    <!-- 策略名就是客户端可以填的 model；放在表格上方，因为"这个池被谁按什么规则挑"
         是读表之前的问题，而不是读完之后才想知道的。 -->
    <BaseCard
      v-if="policyList.length"
      title="路由策略（虚拟模型）"
      desc="把策略名填进 model 字段即可按该策略路由；auto 是默认策略，省略 model 时也用它。"
    >
      <template #actions>
        <RouterLink v-if="canEditPolicy" class="link" to="/policy">管理策略</RouterLink>
      </template>
      <ul class="policies">
        <li v-for="p in policyList" :key="p.name" class="policy">
          <div class="policy__main">
            <div class="policy__head">
              <code class="policy__name">{{ p.name }}</code>
              <BaseBadge v-if="p.name === defaultPolicy" tone="accent" label="默认" />
              <BaseBadge v-if="p.only_free" tone="success" label="仅免费" />
              <BaseBadge v-if="p.require_vision" tone="info" label="视觉" />
              <BaseBadge v-if="p.require_tools" tone="info" label="工具" />
            </div>
            <p v-if="p.description" class="policy__desc">{{ p.description }}</p>
          </div>
          <RouterLink class="link" :to="{ path: '/policy', query: { name: p.name } }">
            {{ canEditPolicy ? '编辑' : '查看' }}
          </RouterLink>
        </li>
      </ul>
      <p class="muted note">
        徽标只表示这项要求被打开了，不表示池里一定有满足它的模型；策略的完整设置
        （权重、源白名单、尝试次数）在「路由策略」页。
      </p>
    </BaseCard>

    <BaseCard flush>
      <template #actions>
        <span class="muted">{{ rangeText }}</span>
      </template>
      <div class="rows" @click="onOps">
        <BaseTable
          :columns="columns"
          :rows="rows"
          empty="（没有匹配的模型）"
        />
      </div>
      <div v-if="PAGE_SIZES_N" class="pager">
        <BaseButton size="sm" variant="ghost" :disabled="!hasPrev" @click="prev">上一页</BaseButton>
        <span class="muted">{{ rangeText }}</span>
        <BaseButton size="sm" variant="ghost" :disabled="!hasNext" @click="next">下一页</BaseButton>
      </div>
      <p v-else class="pager-note">
        未分页：一次拉回全部 {{ total }} 条。池很大时改用每页条数，否则每次心跳都要搬运全部。
      </p>
    </BaseCard>

    <!-- 行内操作与工具条 -->
    <BaseCard v-if="canEditActions || canProbeAll || canImport" title="操作">
      <div class="row tools">
        <BaseButton v-if="canProbeAll" variant="ghost" @click="onProbeAll">立即探测全池</BaseButton>
        <BaseButton variant="ghost" @click="onExport">导出 pool.json</BaseButton>
        <BaseButton variant="ghost" @click="load">刷新</BaseButton>
      </div>
      <p class="muted note">
        导出的是整个部署的池快照，不受筛选条件影响。「立即探测全池」消耗 L2 额度，
        额度按源计且很小；「探测」单个模型只探这一个条目并立即执行（不等待排期），
        但同样受每日预算约束。
      </p>
    </BaseCard>

    <!-- 手工添加 -->
    <BaseCard v-if="canEditForm" title="手工添加模型" desc="字段与导入格式一致；加进来的条目 state 为你选的那个">
      <form class="form-grid" @submit.prevent="onAdd">
        <BaseInput v-model="addForm.sourceId" label="源 id" placeholder="openrouter" />
        <BaseInput v-model="addForm.modelId" label="模型 id" placeholder="vendor/model" />
        <BaseInput v-model="addForm.displayName" label="显示名" placeholder="留空 = 模型 id" />
        <BaseInput v-model="addForm.baseUrl" label="base_url" placeholder="留空 = 用源的" />
        <BaseInput v-model="addForm.ctx" label="上下文长度" type="number" placeholder="0 = 未知" />
        <BaseSelect v-model="addForm.state" label="初始状态" :options="STATE_OPTIONS" />
        <BaseCheck v-model="addForm.tools" label="支持工具调用" />
        <BaseCheck v-model="addForm.vision" label="支持视觉" />
        <BaseCheck v-model="addForm.assumedFree" label="假定免费" />
        <BaseButton class="form-submit" type="submit" :disabled="adding">
          {{ adding ? '添加中…' : '添加' }}
        </BaseButton>
      </form>
      <p v-if="addError" class="error">{{ addError }}</p>
    </BaseCard>

    <!-- 批量导入 -->
    <BaseCard
      v-if="canImport"
      title="批量导入"
      desc="接受条目数组，或导出端点产出的 {&quot;entries&quot;: [...]}。导入前会先在本地校验形状。"
    >
      <BaseInput
        v-model="importText"
        id="import-json"
        monospace
        label="JSON"
        placeholder='[{"source_id":"openrouter","model_id":"vendor/model"}]'
      />
      <div class="row tools">
        <BaseButton :disabled="importing" @click="importMode = 'merge'; runImport()">
          {{ importing ? '导入中…' : '合并导入' }}
        </BaseButton>
        <BaseButton variant="danger" :disabled="importing" @click="importMode = 'replace'; runImport()">
          覆盖导入
        </BaseButton>
        <BaseButton variant="ghost" @click="importText = ''; importProblems = []">清空</BaseButton>
      </div>
      <ul v-if="importProblems.length" class="problems">
        <li v-for="(p, i) in importProblems" :key="i">{{ p }}</li>
      </ul>
    </BaseCard>
  </div>
</template>

<style scoped>
.filters {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(160px, 1fr));
  gap: var(--sp-3);
  align-items: end;
}
.counts { margin: var(--sp-3) 0 0; font-variant-numeric: tabular-nums; }
.policies { list-style: none; margin: 0; padding: 0; display: flex; flex-direction: column; gap: var(--sp-2); }
.policy {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  padding: var(--sp-2) 0;
  border-top: 1px solid var(--border);
}
.policy:first-child { border-top: 0; padding-top: 0; }
.policy__main { min-width: 0; }
.policy__head { display: flex; align-items: center; flex-wrap: wrap; gap: var(--sp-2); }
.policy__name {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: var(--fs-sm);
  font-weight: 600;
}
.policy__desc { margin: var(--sp-1) 0 0; font-size: var(--fs-xs); color: var(--text-muted); }
.link { font-size: var(--fs-sm); color: var(--accent-text); text-decoration: none; white-space: nowrap; }
.link:hover { text-decoration: underline; }
.pager {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: var(--sp-3);
  padding: var(--sp-3) var(--sp-4);
}
.pager-note, .tools { margin-top: var(--sp-2); }
.note { color: var(--text-muted); font-size: var(--fs-sm); margin: var(--sp-3) 0 0; }
.problems {
  margin: var(--sp-3) 0 0;
  padding: var(--sp-2) var(--sp-2) var(--sp-2) var(--sp-5);
  background: var(--danger-tint);
  border: 1px solid #f0c2be;
  border-radius: var(--radius-sm);
  color: var(--danger);
  font-size: var(--fs-sm);
}
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: 0; }
</style>
