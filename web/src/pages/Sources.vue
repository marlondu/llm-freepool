<script setup>
// 抓取源（只读列表，T23）。
//
// 列与旧控制台逐项对应：id / 类型 / base_url / 协议 / 启用 / 凭证 / 模型 / 今日 L2。
// 行内的测试、抓取、启停、删除四个按钮是**写操作**，归 T26；它们需要 gateway-access.json
// 里尚不存在的 action id，所以这一页一行按钮都没有——不是忘了，是刻意留给 T26 一次做完，
// 免得同一个源页面被两个任务各改一半。
//
// 这里的"只读"是真的只读：这一页不发任何 POST，也不读 session 之外的状态。声明里
// sources:read 就是它的全部所需（见 gateway-access.json）。

import { computed } from 'vue'
import { api } from '../api.js'
import { useResource } from '../useResource.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'

const { data, error, loadedAt } = useResource(() => api('/sources'))

const columns = [
  { key: 'id',        label: 'id' },
  { key: 'type',      label: '类型' },
  { key: 'baseUrl',   label: 'base_url' },
  { key: 'protocols', label: '协议' },
  { key: 'enabled',   label: '启用', html: true },
  { key: 'credentials', label: '凭证', align: 'right' },
  { key: 'models',    label: '模型', align: 'right' },
  { key: 'budget',    label: '今日 L2', align: 'right' },
]

// 徽标走 v-html，所以拼进去的文本要转义。class 来自 tokens.js 的全局样式——
// scoped 到不了这里，这是 T20 踩过的坑。
function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

const rows = computed(() => {
  const list = (data.value && data.value.sources) || []
  return list.map((s) => ({
    id: s.id,
    type: s.type,
    baseUrl: s.base_url,
    protocols: (s.protocols || []).join(' + ') || '—',
    // 三种状态而不是旧控制台的两种（✅/⛔）：旧版把"缺密钥"显示成"启用"，
    // 而这两种故障要做的处理完全不同——一个是"我故意关的"，一个是"它该工作但配错了"。
    // 少掉的那一种会让后者一直没人管。
    enabled: s.missing_secret
      ? '<span class="badge badge--danger">缺密钥</span>'
      : s.enabled
        ? '<span class="badge badge--success">启用</span>'
        : '<span class="badge badge--neutral">停用</span>',
    credentials: s.credentials,
    models: s.models,
    budget: s.budget_today,
  }))
})

// 协议列与状态列是 HTML，所以源名/类型这些虽然走普通列，仍然统一过一遍 esc：
// 它们是运维在配置里写的字符串。把散落的转义换成一处，代价是几行重复代码，
// 换来的是"下次加列时不可能忘记转义"。
const plainRows = computed(() => rows.value.map((r) => ({
  ...r,
  id: esc(r.id),
  type: esc(r.type),
  baseUrl: esc(r.baseUrl),
  protocols: esc(r.protocols),
})))
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}（下方是上一次成功读到的数据）</p>
    <BaseCard flush>
      <template #actions>
        <span class="muted">{{ loadedAt ? '更新于 ' + loadedAt.toLocaleTimeString() : '读取中…' }}</span>
      </template>
      <BaseTable
        :columns="columns"
        :rows="plainRows"
        row-key="id"
        empty="（还没有配置任何源）"
      />
    </BaseCard>
    <p class="note">
      行内的测试 / 抓取 / 启停 / 删除按钮，以及新增源的表单，在 T26 与写操作一起做。
    </p>
  </div>
</template>

<style scoped>
.note { color: var(--text-muted); font-size: var(--fs-sm); margin: 0; }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: 0; }
</style>
