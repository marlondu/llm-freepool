<script setup>
import { ref, computed } from 'vue'
import { api } from '../api.js'
import { useResource } from '../useResource.js'
import { toast, toastError } from '../toast.js'
import { confirmDialog } from '../confirm.js'
import { allows } from '../session.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseSelect from '../components/BaseSelect.vue'
import BaseButton from '../components/BaseButton.vue'
import BaseCheck from '../components/BaseCheck.vue'

// 抓取源：列表（T23）+ 新增/更新表单与行内写操作（T26）。
//
// 列与旧控制台逐项对应：id / 类型 / base_url / 协议 / 启用 / 凭证 / 模型 / 今日 L2，
// 加上 T26 补的「操作」列（测试 / 抓取 / 启停 / 删除）。
//
// 整块的写操作需要 sources:edit（声明见 gateway-access.json 的 source-form 与
// source-actions）。**门开在按钮上**：读这一页只需要 sources:read，所以没有写权限的人
// 看到的是一张没有「操作」列的表，而不是一页"你不能操作"。
//
// **表单字段逐项对应旧控制台**（`findSource` + `#source-form` 的提交体）：
// id / name / type / base_url / api_key_env / extra_api_key_envs / protocols /
// rpm_limit / enabled。free_rules 与 weight 旧表单没有，这里也不加——加了就会在保存时
// 用表单的空值覆盖掉现有的 free_rules。

const canEdit = allows('source-form')

const { data, error, loadedAt, load } = useResource(() => api('/sources'))

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

const columns = computed(() => {
  const cols = [
    { key: 'id', label: 'id' },
    { key: 'type', label: '类型' },
    { key: 'baseUrl', label: 'base_url' },
    { key: 'protocols', label: '协议' },
    { key: 'enabled', label: '启用', html: true },
    { key: 'credentials', label: '凭证', align: 'right' },
    { key: 'models', label: '模型', align: 'right' },
    { key: 'budget', label: '今日 L2', align: 'right' },
  ]
  if (canEdit) cols.push({ key: 'ops', label: '操作', html: true })
  return cols
})

const rows = computed(() => {
  const list = (data.value && data.value.sources) || []
  return list.map((s) => ({
    id: esc(s.id),
    type: esc(s.type),
    baseUrl: esc(s.base_url),
    protocols: esc((s.protocols || []).join(' + ') || '—'),
    // 三种状态而不是旧控制台的两种（✅/⛔）：旧版把"缺密钥"显示成"启用"，
    // 而这两种故障要做的处理完全不同——一个是"我故意关的"，一个是"它该工作但配错了"。
    // 凭证列显示掩码（masked_keys），永不显示明文（D23）。
    enabled: s.missing_secret
      ? '<span class="badge badge--danger">缺密钥</span>'
      : s.enabled
        ? '<span class="badge badge--success">启用</span>'
        : '<span class="badge badge--neutral">停用</span>',
    credentials: (s.masked_keys || [])
      .map((v, i) => (v ? esc(v) : `<span class="faint">${esc((s.api_keys || [])[i] || '?')}:未设置</span>`))
      .join('<br>') || '<span class="faint">—</span>',
    models: s.models,
    budget: s.budget_today,
    ops: canEdit
      ? `<button class="row-btn" data-act="test" data-id="${esc(s.id)}">测试</button> ` +
        `<button class="row-btn" data-act="discover" data-id="${esc(s.id)}">抓取</button> ` +
        `<button class="row-btn" data-act="toggle" data-id="${esc(s.id)}" data-enabled="${s.enabled}">` +
        `${s.enabled ? '停用' : '启用'}</button> ` +
        `<button class="row-btn row-btn--danger" data-act="delete" data-id="${esc(s.id)}">删除</button>`
      : '',
  }))
})

// --- 行内操作 -------------------------------------------------------------
//
// 委托而不是逐行绑定：行是数据，每 5s 换一批，漏了重建就是"按钮点了没反应"。
async function onOps(e) {
  const btn = e.target.closest('button[data-act]')
  if (!btn || btn.disabled) return
  const id = btn.dataset.id
  const src = ((data.value && data.value.sources) || []).find((s) => s.id === id)
  const name = (src && src.name) || id
  const act = btn.dataset.act

  if (act === 'test') {
    // 测试不耗推理额度，只查凭据与配额，所以不需要确认。
    btn.disabled = true
    try {
      const res = await api('/sources/test', { method: 'POST', body: { id } })
      if (res.ok) toast(`${id}：凭据有效（剩余 ${res.limit_remaining ?? '?'}）`)
      else toastError(`${id}：${res.error || '测试失败'}`)
    } catch (err) {
      toastError(err.message)
    } finally {
      btn.disabled = false
      load()
    }
    return
  }

  if (act === 'discover') {
    // 抓取**不消耗推理额度**（只读目录端点），但要花时间。仍然问一句——
    // 不是因为危险，是因为它会往池里塞一批条目，而运维可能只想在需要时做。
    const ok = await confirmDialog({
      title: '现在抓取这个源的模型目录？',
      body: `只读公开目录端点，不消耗推理额度。会更新「${name}」在池里的条目。`,
      confirmText: '抓取',
    })
    if (!ok) return
    btn.disabled = true
    try {
      const res = await api('/sources/discover', { method: 'POST', body: { id } })
      toast(`${id}：免费模型 ${res.free}（新增 ${res.inserted}，更新 ${res.updated}）`)
    } catch (err) {
      toastError(err.message)
    } finally {
      btn.disabled = false
      load()
    }
    return
  }

  if (act === 'toggle') {
    const enable = btn.dataset.enabled !== 'true'
    try {
      // 启停要提交**完整的源对象**（POST /sources 是整份 upsert），所以先把列表里
      // 那一行还原成可写形状。只发 {id, enabled} 会把 base_url 之类清空。
      await api('/sources', { method: 'POST', body: { ...toWritable(src), enabled: enable } })
      toast(`${id} 已${enable ? '启用' : '停用'}`)
    } catch (err) {
      toastError(err.message)
    }
    load()
    return
  }

  // 删除：连同池里它全部条目一起消失，不可恢复。
  const ok = await confirmDialog({
    title: '删除这个源？',
    body: `「${name}」及其名下全部 ${src ? src.models : 0} 个模型条目会被删除，无法恢复。`
      + '如果只是想让它不被路由，用「停用」——那是可恢复的。',
    confirmText: '永久删除',
    danger: true,
  })
  if (!ok) return
  try {
    await api('/sources/delete', { method: 'POST', body: { id } })
    toast(`已删除 ${id}`)
  } catch (err) {
    toastError(err.message)
  }
  load()
}

/** 把 API 返回的行还原成 POST /sources 需要的可写形状。
 *
 * 凭证不回填明文：接口只给 masked_keys，表单里显示的也是掩码。要改密钥就重新输入，
 * 留空表示"保持原样"（D23）。*/
function toWritable(s) {
  if (!s) return {}
  return {
    id: s.id,
    name: s.name,
    type: s.type,
    base_url: s.base_url,
    api_keys: s.api_keys || s.key_names || [],
    extra_headers: s.extra_headers || {},
    enabled: s.enabled,
    rpm_limit: s.rpm_limit || 0,
    weight: s.weight || 0,
    protocols: s.protocols || [],
    free_rules: s.free_rules || undefined,
  }
}

// --- 新增 / 更新源表单 -----------------------------------------------------
//
// 提交体字段与旧控制台的 `#source-form` **逐项一致**（多一个 weight，因为 toWritable
// 往返时要带上它）。**没有** free_rules 的输入框：加了它，保存时就会用表单的空值
// 覆盖掉现有的免费规则——而 free_rules 只能手工编辑配置文件。
const TYPES = [
  { value: 'openrouter', label: 'OpenRouter' },
  { value: 'modelscope', label: 'ModelScope' },
  { value: 'openai', label: 'OpenAI 兼容' },
]
const PROTOCOLS = [
  { value: 'openai', label: 'OpenAI /v1/chat/completions' },
  { value: 'anthropic', label: 'Anthropic /v1/messages' },
]

const blank = () => ({
  id: '', name: '', type: 'openai', base_url: '',
  apiKeys: '', apiKeyValues: '', protocols: ['openai'], rpmLimit: '', enabled: true,
})
const form = ref(blank())
const busy = ref(false)
const formError = ref('')

async function onSave() {
  formError.value = ''
  const f = form.value
  if (!f.id.trim() || !f.base_url.trim()) {
    formError.value = 'id 与 base_url 都不能为空'
    return
  }
  // 密钥名与密钥值分开：名字进 config.json，值只进加密的 secrets.json。
  // 留空的值表示"不改动已存的那一条"。
  const names = f.apiKeys.split(',').map((v) => v.trim()).filter(Boolean)
  const values = {}
  apiKeyValuePairs.value.forEach((pair) => {
    const name = pair.name.trim()
    const value = pair.value.trim()
    if (name && value) values[name] = value
  })
  busy.value = true
  try {
    await api('/sources', {
      method: 'POST',
      body: {
        id: f.id.trim(),
        name: f.name.trim(),
        type: f.type,
        base_url: f.base_url.trim(),
        api_keys: names,
        api_key_values: values,
        protocols: f.protocols,
        rpm_limit: Number(f.rpmLimit || 0),
        // 省略 free_rules 与 weight：这是**新增**路径，没有"保留原值"的问题；
        // 更新走行内的"启停"，那里用 toWritable 带回原值。
        enabled: f.enabled,
      },
    })
    toast(`已保存源 ${f.id.trim()}`)
    form.value = blank()
    apiKeyValuePairs.value = []
    load()
  } catch (err) {
    formError.value = err.message
  } finally {
    busy.value = false
  }
}

// apiKeyValuePairs 是"名字 → 值"的输入行；名字用下拉选已声明的，值只在前端内存里。
const apiKeyValuePairs = ref([])
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error top-error">{{ error }}（下方是上一次成功读到的数据）</p>

    <BaseCard flush>
      <div class="topline">
        <span class="scope">{{ canEdit ? '可以修改源配置。' : '只读：修改源需要 sources:edit 能力。' }}</span>
        <span class="muted">{{ loadedAt ? '更新于 ' + loadedAt.toLocaleTimeString() : '读取中…' }}</span>
      </div>
      <div class="srcs" @click="onOps">
        <BaseTable :columns="columns" :rows="rows" row-key="id" empty="（还没有配置任何源）" />
      </div>
    </BaseCard>

    <BaseCard
      v-if="canEdit"
      title="新增源"
      desc="同 id 再次保存即更新。免费判定规则（free_rules）只能手工编辑 config.json，不在表单里——加了它会在每次保存时用空值覆盖。"
    >
      <form class="form-grid" @submit.prevent="onSave">
        <BaseInput id="s-id" v-model="form.id" label="id" placeholder="小写字母、数字、-" />
        <BaseInput id="s-name" v-model="form.name" label="显示名" placeholder="留空 = 与 id 相同" />
        <BaseSelect v-model="form.type" label="类型" :options="TYPES" />
        <BaseInput id="s-base" v-model="form.base_url" label="base_url" placeholder="https://…/v1" />
        <BaseInput
          id="s-key"
          v-model="form.apiKeys"
          label="密钥名"
          placeholder="openrouter,openrouter-backup"
          hint="只填名字，名字进 config.json；真正的密钥填在下面，加密存进状态目录（D23）"
        />
        <div class="key-values">
          <div
            v-for="(pair, i) in apiKeyValuePairs"
            :key="i"
            class="key-value-row"
          >
            <BaseInput
              :id="`s-key-name-${i}`"
              v-model="pair.name"
              label="密钥名"
              placeholder="openrouter"
            />
            <BaseInput
              :id="`s-key-value-${i}`"
              v-model="pair.value"
              label="密钥值"
              type="password"
              autocomplete="new-password"
              placeholder="留空 = 不改动已存的"
            />
            <BaseButton variant="ghost" size="sm" @click="apiKeyValuePairs.splice(i, 1)">
              移除
            </BaseButton>
          </div>
          <BaseButton variant="ghost" size="sm" @click="apiKeyValuePairs.push({ name: '', value: '' })">
            + 添加一条密钥
          </BaseButton>
        </div>
        <BaseSelect v-model="form.protocols" label="协议" :options="PROTOCOLS" multiple />
        <BaseInput id="s-rpm" v-model="form.rpmLimit" label="RPM 上限" type="number" placeholder="0 = 不限" />
        <BaseCheck v-model="form.enabled" label="启用" />
        <BaseButton class="form-submit" type="submit" :disabled="busy">
          {{ busy ? '保存中…' : '保存' }}
        </BaseButton>
      </form>
      <p v-if="formError" class="error">{{ formError }}</p>
    </BaseCard>
  </div>
</template>

<style scoped>
.topline {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: var(--sp-3);
  flex-wrap: wrap;
  padding: var(--sp-3) var(--sp-4);
}
.scope { color: var(--text-muted); font-size: var(--fs-sm); }
.srcs :deep(.table-wrap) { border-top: 1px solid var(--border); }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: var(--sp-3) 0 0; }
.top-error { margin: 0; }
.key-values {
  grid-column: 1 / -1;
  display: flex;
  flex-direction: column;
  gap: var(--sp-2);
}
.key-value-row {
  display: grid;
  grid-template-columns: 1fr 2fr auto;
  gap: var(--sp-2);
  align-items: end;
}
</style>
