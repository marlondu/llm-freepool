<script setup>
// 总览。把运维"现在这台网关怎么样"要看的三件事放在一屏内：
// 模型池的构成、抓取源的健康度、今日探测配额。
//
// **一个端点就够。** /admin/api/status 同时给出 pool.by_state、source_health、
// budget_today、sources、probe 配置、uptime 与版本，所以这一页不发第二个请求。
// 早年的做法是总览一页发四五个请求，每个页面各自轮询，于是"总览显示的池大小和模型池
// 页对不上"这种问题要靠人去比对两个页面才发现——它们本来就是同一份数据在不同时刻的
// 快照，不该有差。
//
// 这一页是**只读的**，所以它对两个角色都可见（能力声明见 gateway-access.json）。
// 注意这不是"忘了声明"：pool:read 与 sources:read 都在矩阵里，只是总览不写任何东西。

import { computed } from 'vue'
import { api } from '../api.js'
import { useResource } from '../useResource.js'
import { POOL_ORDER, POOL_LABEL, POOL_TONE } from '../pool-states.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseBadge from '../components/BaseBadge.vue'

// 这一页没有手动刷新按钮：数据每 5s 自动来一次，加一个"刷新"只是让人有机会点出一个
// 与自动刷新竞争的请求。要手动刷就去任务页。
const { data: status, error, loadedAt } = useResource(() => api('/status'))

// 卡片顺序用 pool-states.js 的**排查顺序**，不按数量排：按数量排会让"可用的 2 个"和
// "隔离的 1 个"随数据大小换来换去，位置不稳定，而总览是一眼扫过去的东西。
const poolCards = computed(() => {
  const pool = (status.value && status.value.pool) || {}
  return POOL_ORDER.map((key) => ({
    key,
    label: POOL_LABEL[key],
    tone: POOL_TONE[key],
    count: pool[key] || 0,
  }))
})

const poolTotal = computed(() => {
  const pool = (status.value && status.value.pool) || {}
  return Object.values(pool).reduce((a, b) => a + (b || 0), 0)
})

const healthColumns = [
  { key: 'name',      label: '源' },
  { key: 'state',     label: '状态', html: true },
  { key: 'entries',   label: '池内模型', align: 'right' },
  { key: 'available', label: '可用',   align: 'right' },
  { key: 'calls',     label: '调用',   align: 'right' },
  { key: 'success',   label: '成功',   align: 'right' },
  { key: 'failures',  label: '失败',   align: 'right' },
  { key: 'errorRate', label: '错误率', align: 'right' },
]

/**
 * 转义后再拼 HTML。
 *
 * BaseTable 的 html 列走 v-html，**不提供任何默认转义**（那个取舍写在组件的 doc 里）。
 * 所以每一个拼进去的动态片段都要自己过这一关。这里唯一的动态片段是徽标文案，
 * 而它是我们自己写死的三个中文词；但源名虽然是走普通列渲染的，同一张表里混着"一个字段
 * 认真转义、另一个字段不转义"很容易在改列的时候出错，所以把转义函数放在这一页的顶部，
 * 让下一个加列的人第一眼就看到它。
 */
function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

function badge(tone, label) {
  return `<span class="badge badge--${tone}">${esc(label)}</span>`
}

const healthRows = computed(() => {
  const st = status.value
  if (!st) return []
  // source_health 只含有健康记录的源；sources 是全部源（含从未被路由过的）。
  // 以 sources 为骨架、拿健康数据回填，否则一个刚配置好、还没有任何调用的源会**整行消失**
  // ——而"这个源还没被用过"是运维要能看见的状态，不是空。
  const byId = new Map((st.source_health || []).map((h) => [h.source_id, h]))
  return (st.sources || []).map((src) => {
    const h = byId.get(src.id) || {}
    const rate = h.error_rate ?? 0
    // 三种状态而不是两种：停用与缺密钥是不同的故障。停用是"我故意关掉的"，
    // 缺密钥是"它应该工作但配错了"——把两者都显示成"停用"会让后者一直没人管。
    const state = !src.enabled
      ? badge('neutral', '停用')
      : src.missing_secret
        ? badge('danger', '缺密钥')
        : badge('success', '启用')
    return {
      id: src.id,
      name: src.name || src.id,
      state,
      entries: h.entries ?? 0,
      available: h.available ?? 0,
      calls: h.calls ?? 0,
      success: h.success ?? 0,
      failures: h.failures ?? 0,
      errorRate: h.calls ? `${(rate * 100).toFixed(1)}%` : '—',
    }
  })
})

const quotaColumns = [
  { key: 'source',  label: '源' },
  { key: 'used',    label: '今日已用', align: 'right' },
  { key: 'limit',   label: '每日上限', align: 'right' },
  { key: 'left',    label: '剩余',   align: 'right' },
  { key: 'bar',     label: '', html: true },
]

const quotaRows = computed(() => {
  const st = status.value
  if (!st) return []
  const limit = (st.probe && st.probe.daily_l2_limit_per_source) || 0
  const used = st.budget_today || {}
  const names = new Map((st.sources || []).map((s) => [s.id, s.name || s.id]))
  return Object.keys(used).map((id) => {
    const u = used[id] || 0
    return {
      source: names.get(id) || id,
      used: u,
      limit,
      left: Math.max(0, limit - u),
      bar: barHTML(u, limit),
    }
  })
})

// 配额条。宽度百分比是我们算出来的整数，不是任何用户输入，所以这里 v-html 是安全的
// （与上面徽标那处相反——那里的文案虽然也是写死的，但把它和转义函数放在一起更容易
// 维持"凡是拼进 v-html 的文本都过了 esc"这个习惯）。
//
// 上限为 0 时返回纯文本而不是 <span class="muted">：scoped 样式到不了 v-html 的内容，
// 那条 class 会静默失效（这个坑 T20 踩过一次，tokens.js 里 .badge / .meter 就是为此
// 才放在全局的）。
function barHTML(used, limit) {
  if (!limit) return '未设上限'
  const pct = Math.min(100, Math.round((used / limit) * 100))
  const tone = pct >= 100 ? 'danger' : pct >= 70 ? 'warning' : 'accent'
  return (
    `<span class="meter"><span class="meter__fill meter__fill--${tone}" ` +
    `style="width:${pct}%"></span></span>`
  )
}

</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}（下方是上一次成功读到的数据）</p>

    <BaseCard title="模型池">
      <template #actions>
        <span class="muted">{{ loadedAt ? '更新于 ' + loadedAt.toLocaleTimeString() : '读取中…' }}</span>
      </template>
      <div class="grid">
        <div v-for="c in poolCards" :key="c.key" class="stat">
          <span class="stat__n">{{ c.count }}</span>
          <BaseBadge :tone="c.tone" :label="c.label" />
        </div>
      </div>
      <p class="muted">共 {{ poolTotal }} 个条目。路由只用"可用"的；"候选"是已发现但还没探测通过的。</p>
    </BaseCard>

    <BaseCard title="抓取源健康度" flush>
      <BaseTable
        :columns="healthColumns"
        :rows="healthRows"
        row-key="id"
        empty="（还没有配置任何源）"
      />
    </BaseCard>

    <BaseCard title="今日探测配额" flush>
      <BaseTable
        :columns="quotaColumns"
        :rows="quotaRows"
        row-key="source"
        empty="（还没有消耗探测额度）"
      />
      <p class="note">
        只有 L2 级探测消耗额度，L0/L1 不消耗。探测受每日预算约束（FR-3.2），所以这里
        的数字直接决定"还能不能再多探一点"。
      </p>
    </BaseCard>
  </div>
</template>

<style scoped>
/* 池状态一排小卡片。用 grid 而不是 row：每个格子里的数字宽度差别很大（0 和 200 差得远），
   用 flex 会被内容宽度牵着走，而这几个数字是对齐着才好比较的。 */
.grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(120px, 1fr));
  gap: var(--sp-3);
}
.stat {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: var(--sp-1);
  padding: var(--sp-3);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  background: var(--surface-sunk);
}
.stat__n { font-size: var(--fs-2xl); line-height: 1.1; font-variant-numeric: tabular-nums; }

.note {
  padding: var(--sp-3) var(--sp-4) var(--sp-4);
  margin: 0;
  color: var(--text-muted);
  font-size: var(--fs-sm);
}
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: 0; }
</style>