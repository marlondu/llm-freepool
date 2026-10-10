<script setup>
import { ref, computed } from 'vue'
import { api } from '../api.js'
import { useResource, query } from '../useResource.js'
import { can } from '../session.js'
import BaseButton from '../components/BaseButton.vue'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseSelect from '../components/BaseSelect.vue'

// 请求追溯（决策列表 + 按 id 查详情，T23）。
//
// **筛选条件与后端 query 参数一一对应**（handleRequestsList 的 doc 注释里列了完整签名）：
//
//   控件          query 参数   handler 里的读法
//   ------------  ----------  --------------------------------------------
//   模型名        model       q.Get("model")，对**请求模型或实际模型**做子串匹配
//   状态码        status      q.Get("status")，精确匹配
//   时间窗        since       q.Get("since")，"24h" 或 RFC3339
//   调用密钥      key         q.Get("key")，精确匹配
//   条数          limit       atoiDefault(q.Get("limit"), 50)
//
// `id` 不做筛选控件：它由下面的"按 id 查"那条独立入口使用，两条路径混在一个表单里会
// 让人以为它们能一起用。
//
// **归属过滤不由这一页做。** 普通账户看到的是自己密钥的请求，而那是服务端在扫描时
// 按 KeyIDs 收窄的结果（见 handleRequestsList 里那段注释）。这一页**不能**、也不该在前端
// 过滤——那正是 AGENTS.md §13 说的"事后过滤给出残缺的页"。所以"调用密钥"这个筛选控件
// 只对有 requests:read 的人显示：普通账户按什么密钥查都是同一个答案，给一个永远
// 返回全量的下拉框比不给更让人困惑。

const SINCE_OPTIONS = [
  { value: '1h',  label: '最近 1 小时' },
  { value: '6h',  label: '最近 6 小时' },
  { value: '24h', label: '最近 24 小时' },
  { value: '7d',  label: '最近 7 天' },
]

const filters = ref({ model: '', status: '', since: '24h', limit: '50', key: '' })

// 只有能看全部请求的人才拿到"按密钥筛选"。普通账户按什么密钥查都是同一个答案——
// 服务端已经把它收窄到"这个账户拥有的全部密钥"（KeyIDs 交集），所以这个下拉框
// 选中哪一项结果都一样。给一个永远返回全量的控件比不给更让人困惑。
const canSeeEveryRequest = can('requests:read')

const { data, error, loadedAt } = useResource(() =>
  api(`/requests${query({
    model: filters.value.model.trim(),
    status: filters.value.status.trim(),
    since: filters.value.since,
    limit: filters.value.limit,
    // 没权限时连参数都不发：发一个服务端必然忽略的参数没有意义，而"前端发了但
    // 服务端不理"这种半吊子状态最难排查。
    key: canSeeEveryRequest ? filters.value.key : '',
  })}`),
)

// 密钥下拉的选项。取不到就退化成没有这个筛选（而不是留一个空下拉框）。
const { data: keysData } = useResource(
  () => (canSeeEveryRequest ? api('/keys') : Promise.resolve(null)),
  { poll: false },
)
const keyOptions = computed(() => [
  { value: '', label: '全部密钥' },
  ...((keysData.value && keysData.value.keys) || []).map((k) => ({
    value: k.id, label: k.label || k.id,
  })),
])

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

const columns = [
  { key: 'at',        label: '时间' },
  { key: 'protocol',  label: '协议' },
  { key: 'requested', label: '请求模型' },
  { key: 'chosen',    label: '实际模型' },
  { key: 'score',     label: '得分',   align: 'right' },
  { key: 'attempts',  label: '尝试',   html: true },
  { key: 'status',    label: '状态',   html: true },
  { key: 'latency',   label: '延迟',   align: 'right' },
  { key: 'rid',       label: 'id',     html: true },
]

const rows = computed(() => {
  const list = (data.value && data.value.requests) || []
  return list.map((d) => ({
    // 只显示时刻不显示日期：默认时间窗是 24h，同屏的行必然是同一天。跨天时（7d）
    // 日期会缺失——所以下面保留日期，代价是列宽多 60px。
    at: esc(new Date(d.at).toLocaleString()),
    protocol: esc(d.protocol),
    requested: esc(d.requested_model),
    chosen: esc(d.chosen_model || '—'),
    score: d.score ? d.score.toFixed(3) : '—',
    attempts: (d.attempts || []).map((a) => esc(a.outcome)).join(' → ') || '—',
    // 状态码是这个表里最该被一眼看到的东西：5xx 与 4xx 要分开颜色，而 2xx 不该占视觉
    // 重量（绝大多数行都是它）。
    //
    // unavailable 是路由拒绝了这一个模型、而不是换个模型顶上的那些行（FR-5.10）。
    // 光看状态码不够：404 既可能是模型不存在，也可能是别的环节坏在同一个码上，而这
    // 两件事在客户端要做的处理完全不同。所以把原因码一起显示出来，用中性色，避免和
    // 状态码抢视觉——它是补充说明，不是又一个结论。
    status: (Number(d.status) >= 500
      ? `<span class="badge badge--danger">${esc(d.status)}</span>`
      : Number(d.status) >= 400
        ? `<span class="badge badge--warning">${esc(d.status)}</span>`
        : `<span class="badge badge--success">${esc(d.status)}</span>`)
      + (d.unavailable ? ` <span class="badge badge--neutral">${esc(d.unavailable)}</span>` : ''),
    latency: d.latency_ms ? `${d.latency_ms}ms` : '—',
    // 请求 id 可点，直接查详情。X-Request-Id 是客户端可控的，所以它已经由服务端限长并
    // 剥掉控制字符（FR-13.4），这里仍然转义——限长不等于安全。
    rid: `<button class="row-btn" data-rid="${esc(d.request_id)}">${esc(d.request_id)}</button>`,
  }))
})

// --- 按 id 查详情 ---------------------------------------------------------
//
// 独立于上面的筛选表单：这一条是"我手上有一个 id"，不是"给我看这些"。混在一个表单里
// 会出现"填了 id 又填了状态码然后什么都没查到"这种谁也解释不了的结果。
const detailId = ref('')
const detail = ref(null)
const detailError = ref('')
const detailBusy = ref(false)

async function onLookup() {
  const id = detailId.value.trim()
  if (!id) return
  detailBusy.value = true
  detailError.value = ''
  detail.value = null
  try {
    detail.value = await api(`/requests/${encodeURIComponent(id)}`)
  } catch (err) {
    // 不存在与无权看到**同一个 code**（404），这是刻意的：403 会确认 id 存在，
    // 而确认一个 id 存在本身就是泄露。所以这里只能说"没有这条"。
    //
    // 错误文案是**服务端原文**，不翻译。翻译它就要在每个页面上维护一张
    // "服务端英文 → 控制台中文"的表，而服务端加一句新错误时没人会来更新那张表，
    // 于是界面上会出现一句没人翻过的英文。加中文前缀、保留原文，既统一了语气
    // （"查询失败：no decision recorded for that id"），又不会丢信息。
    detailError.value = `查询失败：${err.message}`
  } finally {
    detailBusy.value = false
  }
}

// 点列表里的 id 按钮 → 填进上面那个框并查。委托而不是逐行绑定（理由见 Tasks.vue）。
function onPickId(e) {
  const btn = e.target.closest('button[data-rid]')
  if (!btn) return
  detailId.value = btn.dataset.rid
  onLookup()
}
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}（下方是上一次成功读到的数据）</p>

    <BaseCard title="筛选">
      <div class="filters">
        <BaseInput v-model="filters.model" label="模型名包含" placeholder="请求模型或实际模型" />
        <BaseInput v-model="filters.status" label="状态码" placeholder="精确，如 429" monospace />
        <BaseSelect v-model="filters.since" label="时间窗" :options="SINCE_OPTIONS" />
        <BaseSelect
          v-if="canSeeEveryRequest"
          v-model="filters.key"
          label="调用密钥"
          :options="keyOptions"
        />
        <BaseSelect
          v-model="filters.limit"
          label="条数"
          :options="[
            { value: '30',  label: '30 条' },
            { value: '50',  label: '50 条' },
            { value: '200', label: '200 条' },
          ]"
        />
      </div>
    </BaseCard>

    <BaseCard flush>
      <template #actions>
        <span class="muted">{{ loadedAt ? '更新于 ' + loadedAt.toLocaleTimeString() : '读取中…' }}</span>
      </template>
      <div class="reqs" @click="onPickId">
        <BaseTable :columns="columns" :rows="rows" empty="（这个时间窗内没有记录）" />
      </div>
    </BaseCard>

    <BaseCard title="按请求 id 查详情">
      <form class="lookup" @submit.prevent="onLookup">
        <BaseInput v-model="detailId" id="req-id" label="请求 id" monospace placeholder="X-Request-Id" />
        <BaseButton type="submit" :disabled="detailBusy || !detailId.trim()">
          {{ detailBusy ? '查询中…' : '查询' }}
        </BaseButton>
      </form>
      <p v-if="detailError" class="error">{{ detailError }}</p>
      <!-- 用 pre 而不是表格：详情是完整决策记录，字段数与顺序取决于当时的路由结果，
           硬套表格会在新增字段时变成"忘了加一列"。 -->
      <pre v-if="detail" class="dump">{{ JSON.stringify(detail, null, 2) }}</pre>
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
.lookup {
  display: flex;
  gap: var(--sp-3);
  align-items: flex-end;
}
.lookup > :first-child { flex: 1; }
.dump {
  margin: var(--sp-3) 0 0;
  padding: var(--sp-3);
  background: var(--surface-sunk);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  /* 决策记录里有长长的 base_url 与错误文本，不折行会撑出横向滚动条。 */
  overflow-x: auto;
  font-size: var(--fs-xs);
  max-height: 460px;
}
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: var(--sp-3) 0 0; }
</style>
