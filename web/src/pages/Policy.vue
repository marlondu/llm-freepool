<script setup>
// 路由策略（FR-4.7）：一个默认策略 auto + 任意个具名策略，策略名就是客户端填进
// `model` 字段的虚拟模型名。
//
// 布局是两栏：左边编辑，右边是接入代码示例（sticky）。代码示例纯前端拼接，
// 不发请求，也不读取任何真实密钥——只显示占位符。
//
// 保存语义沿用旧页面的两条规则，它们仍然是本页最容易写错的地方：
//
//   顶层   字段是**指针**（`*bool` / `*int` / `*WeightsConfig`），不出现 = 完全不碰；
//   组内   字段是**普通值**，`weights: {success: 0.3}` 会让兄弟权重全部归零。
//
// 所以：顶层按组 diff；某组里有任何叶子变了，就把**整组**发出去。而表单上不渲染的
// `weights.target_latency_ms` / `weights.recent_fail_window_seconds` /
// `breaker.probe_window_seconds` 必须原样跟着组走，否则保存一次就被清零。
//
// 全局的熔断与探测挂在 `/policies/auto` 上（服务端读 cfg.Policy.Breaker 与 cfg.Probe），
// 因为它们作用于整个部署，不该随着选中的策略变。

import { ref, computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api } from '../api.js'
import { useResource } from '../useResource.js'
import { allows } from '../session.js'
import { toast, toastError } from '../toast.js'
import { confirmDialog } from '../confirm.js'
import { copyText } from '../clipboard.js'
import BaseCard from '../components/BaseCard.vue'
import BaseButton from '../components/BaseButton.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseCheck from '../components/BaseCheck.vue'
import BaseSelect from '../components/BaseSelect.vue'
import BaseBadge from '../components/BaseBadge.vue'
import BaseDialog from '../components/BaseDialog.vue'

// 能力判断只问"我能不能用这个表单"；具体能力名在 gateway-access.json 里。
const canEdit = allows('policy-form')

const route = useRoute()
const router = useRouter()

// 策略列表不轮询：页面上有未保存的编辑时，每 5 秒一次的刷新会把它们冲掉。
// 保存成功后显式 load()，其余时候靠导航进来时的一次读取。
const { data, error, load } = useResource(() => api('/policies'), { poll: false })
// 源白名单的选项。/sources 对两个角色都可读，取不到时退化成只有一个"全部源"。
const { data: sourcesData } = useResource(() => api('/sources'), { poll: false })

const policies = computed(() => (data.value && data.value.policies) || [])
const defaultName = computed(() => (data.value && data.value.default) || 'auto')
const sourceOptions = computed(() =>
  ((sourcesData.value && sourcesData.value.sources) || []).map((s) => ({
    value: s.id,
    label: s.name || s.id,
  })),
)

const selectedName = ref(typeof route.query.name === 'string' ? route.query.name : '')

// 选中的策略。名字不在列表里时退回第一个（服务端保证 auto 在第一位），
// 这样删掉当前策略或手输一个旧名字都不会得到一张空页面。
const selected = computed(() => {
  const list = policies.value
  return list.find((p) => p.name === selectedName.value) || list[0] || null
})

const busy = ref(false)
const form = ref(null)
const baseline = ref(null)

const NAME_RE = /^[a-z][a-z0-9_-]{0,31}$/

function clone(v) {
  return JSON.parse(JSON.stringify(v))
}

function hydrate() {
  const p = selected.value
  if (!p) {
    form.value = null
    baseline.value = null
    return
  }
  form.value = {
    description: p.description || '',
    only_free: !!p.only_free,
    require_probe_pass: !!p.require_probe_pass,
    max_attempts: p.max_attempts,
    require_tools: !!p.require_tools,
    require_vision: !!p.require_vision,
    min_context: p.min_context,
    sources: [...(p.sources || [])],
    weights: clone(p.weights || {}),
    penalties: clone(p.penalties || {}),
  }
  baseline.value = clone(form.value)
}

// 数据到齐后把选中的名字修正到列表里真实存在的一个，并写回 URL，
// 让刷新与深链接都停在同一策略上。表单重建交给下面的 selected 监听：
// 列表刷新时 selected 不一定是"换了策略"，见那里的说明。
watch(
  policies,
  (list) => {
    if (!list.length) return
    if (!list.some((p) => p.name === selectedName.value)) {
      selectedName.value = list[0].name
    }
    if (route.query.name !== selectedName.value) {
      router.replace({ query: { ...route.query, name: selectedName.value } })
    }
  },
)

// 外部导航（例如模型池页的"查看策略"）改了 query 时切换策略。有未保存改动时先问。
watch(
  () => route.query.name,
  async (name) => {
    const target = typeof name === 'string' ? name : ''
    if (!target || target === selectedName.value) return
    if (!policies.value.some((p) => p.name === target)) return
    if (!(await confirmDiscard())) {
      router.replace({ query: { ...route.query, name: selectedName.value } })
      return
    }
    selectedName.value = target
  },
)

const policyDirty = computed(
  () => !!(form.value && baseline.value && JSON.stringify(form.value) !== JSON.stringify(baseline.value)),
)

// 选中的策略变了就重建表单。**这是切换策略时唯一重建表单的地方**——少了它，
// 点另一个 tab 只会换掉标题，输入框还是上一个策略的值，而保存会把这些值写到新名字上。
//
// 同名刷新（保存全局设置后的 load()）不要动表单：那一刻用户的策略改动可能还没保存，
// 重建会把它们静默丢掉。换名字（包含新建/删除后的纠偏）一定重建。
let hydratedName = ''
watch(selected, (p) => {
  const name = p ? p.name : ''
  if (name === hydratedName && policyDirty.value) return
  hydratedName = name
  hydrate()
})

// "N 处改动"按顶层字段/组计，而不是按 16 个叶子计：只改一个权重时，
// 组标题下的说明已经列清了具体字段，页头再报 2 处只会让人以为改漏了。
const changedKeys = computed(() => {
  if (!policyDirty.value) return []
  return Object.keys(form.value).filter(
    (k) => JSON.stringify(form.value[k]) !== JSON.stringify(baseline.value[k]),
  )
})

const WEIGHT_FIELDS = [
  { key: 'newest', label: '权重 · 最新' },
  { key: 'success', label: '权重 · 成功率' },
  { key: 'latency', label: '权重 · 延迟' },
  { key: 'context_fit', label: '权重 · 上下文匹配' },
  { key: 'manual', label: '权重 · 人工标记' },
]
const PENALTY_FIELDS = [
  { key: 'rate_limit', label: '惩罚 · 触发限速' },
  { key: 'recent_fail', label: '惩罚 · 近期失败' },
]
const BREAKER_FIELDS = [
  { key: 'min_samples', label: '熔断 · 最少样本', int: true },
  { key: 'error_rate', label: '熔断 · 错误率阈值', step: '0.01' },
  { key: 'cooldown_seconds', label: '熔断 · 冷却秒数', int: true },
  { key: 'max_cooldown_seconds', label: '熔断 · 最长冷却秒数', int: true },
]
// probe_window_seconds 不在表单上，但要随 breaker 组一起发（见文件头）。
const PROBE_FIELDS = [
  { key: 'daily_l2_limit_per_source', label: '每日 L2 额度 / 源', int: true },
  { key: 'concurrency', label: '探测并发', int: true },
]

/** 数字输入统一转成 number：字符串 "2" 与数字 2 比较会让每个字段永远"已改动"。 */
function setNum(obj, key, raw) {
  if (raw === '' || raw === null || raw === undefined) {
    obj[key] = 0
    return
  }
  const n = Number(raw)
  obj[key] = Number.isNaN(n) ? 0 : n
}

function buildPolicyBody() {
  const f = form.value
  const b = baseline.value
  const body = {}
  if (!f || !b) return body

  for (const key of [
    'only_free',
    'require_probe_pass',
    'max_attempts',
    'require_tools',
    'require_vision',
    'min_context',
  ]) {
    if (f[key] !== b[key]) body[key] = f[key]
  }
  if (JSON.stringify(f.sources) !== JSON.stringify(b.sources)) body.sources = f.sources
  if (!selected.value.builtin && f.description !== b.description) body.description = f.description

  for (const group of ['weights', 'penalties']) {
    if (JSON.stringify(f[group]) !== JSON.stringify(b[group])) body[group] = f[group]
  }
  return body
}

async function savePolicy() {
  if (!form.value || !selected.value) return
  const body = buildPolicyBody()
  if (Object.keys(body).length === 0) {
    toast('没有改动')
    return
  }
  busy.value = true
  try {
    await api(`/policies/${encodeURIComponent(selected.value.name)}`, { method: 'PUT', body })
    toast('策略已保存并生效')
    await load()
    // 同名刷新会被上面的监听跳过（它保护未保存的编辑），而这里刚刚保存过，
    // 需要显式把基线推进到服务端的新值，否则"N 处改动"会一直挂着。
    hydrate()
  } catch (err) {
    toastError(err.message)
  } finally {
    busy.value = false
  }
}

async function revert() {
  if (baseline.value) {
    form.value = clone(baseline.value)
  }
}

async function confirmDiscard() {
  if (!policyDirty.value) return true
  return confirmDialog({
    title: '当前改动尚未保存',
    body: '切换或新建策略会丢弃这些改动。',
    confirmText: '丢弃并继续',
    danger: true,
  })
}

async function selectPolicy(name) {
  if (!name || name === selectedName.value) return
  if (!(await confirmDiscard())) return
  selectedName.value = name
  router.replace({ query: { ...route.query, name } })
}

// --- 全局设置 -------------------------------------------------------------

const globalOpen = ref(false)
const globalForm = ref({ breaker: {}, probe: {} })
const globalBase = ref({ breaker: {}, probe: {} })

function hydrateGlobal() {
  const g = (data.value && data.value.global) || {}
  globalForm.value = {
    breaker: clone(g.breaker || {}),
    probe: clone(g.probe || {}),
  }
  globalBase.value = clone(globalForm.value)
}
watch(data, hydrateGlobal)

const breakerDirty = computed(
  () => JSON.stringify(globalForm.value.breaker) !== JSON.stringify(globalBase.value.breaker),
)
const probeDirty = computed(
  () => JSON.stringify(globalForm.value.probe) !== JSON.stringify(globalBase.value.probe),
)
const globalDirty = computed(() => breakerDirty.value || probeDirty.value)

async function saveGlobal() {
  const body = {}
  if (breakerDirty.value) body.breaker = globalForm.value.breaker
  if (probeDirty.value) body.probe = globalForm.value.probe
  if (Object.keys(body).length === 0) {
    toast('没有改动')
    return
  }
  busy.value = true
  try {
    await api(`/policies/${encodeURIComponent(defaultName.value)}`, { method: 'PUT', body })
    toast('全局设置已保存并生效')
    await load()
  } catch (err) {
    toastError(err.message)
  } finally {
    busy.value = false
  }
}

// --- 新建 / 删除 ----------------------------------------------------------

const createOpen = ref(false)
const creating = ref(false)
const createError = ref('')
const createForm = ref({ name: '', description: '', copyAuto: true })

function nameError(name) {
  if (!NAME_RE.test(name)) {
    return '名称需匹配 ^[a-z][a-z0-9_-]{0,31}$：小写字母开头，可含数字、- 和 _，最长 32'
  }
  if (name === 'auto' || name === 'free') return `「${name}」是保留名`
  if (policies.value.some((p) => p.name === name)) return '已有同名策略'
  return ''
}

async function openCreate() {
  if (!(await confirmDiscard())) return
  await revert()
  createForm.value = { name: '', description: '', copyAuto: true }
  createError.value = ''
  createOpen.value = true
}

async function submitCreate() {
  createError.value = ''
  const name = createForm.value.name.trim()
  const problem = nameError(name)
  if (problem) {
    createError.value = problem
    return
  }
  creating.value = true
  try {
    const res = await api('/policies', {
      method: 'POST',
      body: {
        name,
        description: createForm.value.description.trim(),
        copy_from: createForm.value.copyAuto ? 'auto' : 'none',
      },
    })
    createOpen.value = false
    toast(`已创建策略「${name}」`)
    await load()
    selectedName.value = res.name
    router.replace({ query: { ...route.query, name } })
  } catch (err) {
    createError.value = err.message
  } finally {
    creating.value = false
  }
}

async function deletePolicy() {
  const p = selected.value
  if (!p || p.builtin) return
  const ok = await confirmDialog({
    title: `删除策略「${p.name}」`,
    body: '仍在用这个名字调用网关的客户端会开始收到 unknown_model；不会自动改投 auto。',
    confirmText: '删除',
    danger: true,
  })
  if (!ok) return
  busy.value = true
  try {
    await api(`/policies/${encodeURIComponent(p.name)}`, { method: 'DELETE' })
    toast(`已删除策略「${p.name}」`)
    selectedName.value = ''
    await load()
    const q = { ...route.query }
    delete q.name
    router.replace({ query: q })
  } catch (err) {
    toastError(err.message)
  } finally {
    busy.value = false
  }
}

// --- 代码示例 -------------------------------------------------------------

const CODE_TABS = [
  { key: 'curl', label: 'cURL' },
  { key: 'python', label: 'Python' },
  { key: 'ts', label: 'TypeScript' },
  { key: 'anthropic', label: 'Anthropic' },
]
const codeTab = ref('curl')
const stream = ref(true)

const baseURL = `${window.location.origin}/v1`
const modelName = computed(() => (selected.value && selected.value.name) || 'auto')

function openAIFields(streaming) {
  return streaming ? ',\n  "stream": true' : ''
}

const example = computed(() => {
  const model = modelName.value
  const streamField = openAIFields(stream.value)

  if (codeTab.value === 'curl') {
    return `curl -sS ${baseURL}/chat/completions \\
  -H "Authorization: Bearer $GATEWAY_API_KEY" \\
  -H "Content-Type: application/json" \\
  -d '{
  "model": "${model}",
  "messages": [{"role": "user", "content": "你好"}]${streamField}
}'`
  }

  if (codeTab.value === 'python') {
    const tail = stream.value
      ? `stream = client.chat.completions.create(
    model="${model}",
    messages=[{"role": "user", "content": "你好"}],
    stream=True,
)
for chunk in stream:
    print(chunk.choices[0].delta.content or "", end="")`
      : `resp = client.chat.completions.create(
    model="${model}",
    messages=[{"role": "user", "content": "你好"}],
)
print(resp.choices[0].message.content)`
    return `from openai import OpenAI

client = OpenAI(
    base_url="${baseURL}",
    api_key="<你的网关密钥>",
)

${tail}`
  }

  if (codeTab.value === 'ts') {
    const call = stream.value
      ? `const stream = await client.chat.completions.create({
  model: "${model}",
  messages: [{ role: "user", content: "你好" }],
  stream: true,
})
for await (const chunk of stream) {
  process.stdout.write(chunk.choices[0]?.delta?.content ?? "")
}`
      : `const resp = await client.chat.completions.create({
  model: "${model}",
  messages: [{ role: "user", content: "你好" }],
})
console.log(resp.choices[0]?.message?.content ?? "")`
    return `import OpenAI from "openai"

const client = new OpenAI({
  baseURL: "${baseURL}",
  apiKey: "<你的网关密钥>",
})

${call}`
  }

  // Anthropic Messages 始终是流式的；它没有 OpenAI 那种一次性/流式的二选一。
  return `curl -sS ${baseURL}/messages \\
  -H "x-api-key: <你的网关密钥>" \\
  -H "anthropic-version: 2023-06-01" \\
  -H "Content-Type: application/json" \\
  -d '{
  "model": "${model}",
  "max_tokens": 1024,
  "stream": true,
  "messages": [{"role": "user", "content": "你好"}]
}'`
})

async function copyExample() {
  const ok = await copyText(example.value, { selectId: 'policy-code' })
  if (ok) {
    toast('已复制到剪贴板')
    return
  }
  toastError('自动复制失败：代码已选中，请按 Ctrl+C 复制')
}
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}</p>

    <div class="layout">
      <div class="col-main">
        <BaseCard>
          <template #actions>
            <span v-if="policyDirty" class="dirty">{{ changedKeys.length }} 处改动</span>
            <span v-else class="muted">与已保存一致</span>
          </template>

          <div class="policy-tabs">
            <BaseButton
              v-for="p in policies"
              :key="p.name"
              size="sm"
              :active="selected && p.name === selected.name"
              @click="selectPolicy(p.name)"
            >
              {{ p.name }}
              <BaseBadge v-if="p.name === defaultName" tone="accent" label="默认" />
            </BaseButton>
            <BaseButton v-if="canEdit" size="sm" variant="ghost" @click="openCreate">+ 新建策略</BaseButton>
          </div>

          <template v-if="selected && form">
            <div class="head">
              <BaseInput
                v-if="!selected.builtin"
                v-model="form.description"
                label="说明（显示在 /v1/models）"
                :disabled="!canEdit"
              />
              <p v-else class="muted builtin-desc">{{ selected.description }}</p>
              <BaseButton
                v-if="canEdit && !selected.builtin"
                size="sm"
                variant="danger"
                :disabled="busy"
                @click="deletePolicy"
              >删除策略</BaseButton>
            </div>

            <form @submit.prevent="savePolicy">
              <section class="sec">
                <h3 class="sec__title">基本</h3>
                <div class="grid grid--3">
                  <BaseCheck v-model="form.only_free" label="只用免费模型" :disabled="!canEdit" />
                  <BaseCheck v-model="form.require_probe_pass" label="必须探测通过" :disabled="!canEdit" />
                  <BaseInput
                    :model-value="form.max_attempts"
                    type="number"
                    min="1"
                    label="最大尝试次数"
                    :disabled="!canEdit"
                    @update:model-value="setNum(form, 'max_attempts', $event)"
                  />
                </div>
              </section>

              <section class="sec">
                <h3 class="sec__title">硬性要求</h3>
                <div class="grid grid--2">
                  <BaseCheck v-model="form.require_tools" label="必须支持工具调用" :disabled="!canEdit" />
                  <BaseCheck v-model="form.require_vision" label="必须支持视觉" :disabled="!canEdit" />
                  <BaseInput
                    :model-value="form.min_context"
                    type="number"
                    min="0"
                    label="最小上下文（tokens，0 = 不限制）"
                    :disabled="!canEdit"
                    @update:model-value="setNum(form, 'min_context', $event)"
                  />
                  <BaseSelect
                    :model-value="form.sources"
                    :options="sourceOptions"
                    multiple
                    label="源白名单（不选 = 全部源）"
                    :disabled="!canEdit"
                    @update:model-value="form.sources = $event"
                  />
                </div>
                <p class="muted hint">
                  策略的要求只会在请求自己的要求上追加，不能放宽请求；白名单按源 id 过滤，
                  适合把某个策略固定到额度更大的上游。
                </p>
              </section>

              <section class="sec">
                <h3 class="sec__title">路由权重</h3>
                <div class="grid grid--3">
                  <BaseInput
                    v-for="f in WEIGHT_FIELDS"
                    :key="f.key"
                    :model-value="form.weights[f.key]"
                    type="number"
                    step="0.01"
                    :label="f.label"
                    :disabled="!canEdit"
                    @update:model-value="setNum(form.weights, f.key, $event)"
                  />
                </div>
                <p class="muted hint">
                  权重为 0 表示关掉这一项。保存时会连同表单上没有显示的
                  target_latency_ms / recent_fail_window_seconds 一起提交，避免整组替换时被清零。
                </p>
              </section>

              <section class="sec">
                <h3 class="sec__title">惩罚项</h3>
                <div class="grid grid--2">
                  <BaseInput
                    v-for="f in PENALTY_FIELDS"
                    :key="f.key"
                    :model-value="form.penalties[f.key]"
                    type="number"
                    step="0.01"
                    :label="f.label"
                    :disabled="!canEdit"
                    @update:model-value="setNum(form.penalties, f.key, $event)"
                  />
                </div>
              </section>

              <div v-if="canEdit" class="row actions">
                <BaseButton type="submit" :disabled="busy || !policyDirty">
                  {{ busy ? '保存中…' : '保存' }}
                </BaseButton>
                <BaseButton variant="ghost" :disabled="busy || !policyDirty" @click="revert">放弃改动</BaseButton>
              </div>
            </form>
          </template>

          <p v-else-if="!policies.length" class="muted">还没有策略；至少应有默认策略 auto。</p>
        </BaseCard>

        <details class="global" :open="globalOpen" @toggle="globalOpen = $event.target.open">
          <summary>
            全局设置（熔断、探测）—— 对全部策略生效
            <span v-if="globalDirty" class="dirty">· 有改动</span>
          </summary>
          <BaseCard>
            <h3 class="sec__title">熔断</h3>
            <div class="grid grid--2">
              <BaseInput
                v-for="f in BREAKER_FIELDS"
                :key="f.key"
                :model-value="globalForm.breaker[f.key]"
                type="number"
                :step="f.step || '1'"
                :label="f.label"
                :disabled="!canEdit"
                @update:model-value="setNum(globalForm.breaker, f.key, $event)"
              />
            </div>

            <h3 class="sec__title">探测</h3>
            <div class="grid grid--2">
              <BaseCheck v-model="globalForm.probe.enabled" label="启用探测" :disabled="!canEdit" />
              <BaseCheck v-model="globalForm.probe.trust_l1" label="信任 L1 结果" :disabled="!canEdit" />
              <BaseInput
                v-for="f in PROBE_FIELDS"
                :key="f.key"
                :model-value="globalForm.probe[f.key]"
                type="number"
                :step="f.step || '1'"
                :label="f.label"
                :disabled="!canEdit"
                @update:model-value="setNum(globalForm.probe, f.key, $event)"
              />
            </div>
            <p class="muted hint">
              熔断状态挂在模型池条目上、探测预算按源统计，所以两者属于部署而不是某个策略。
            </p>
            <div v-if="canEdit" class="row actions">
              <BaseButton :disabled="busy || !globalDirty" @click="saveGlobal">
                {{ busy ? '保存中…' : '保存全局设置' }}
              </BaseButton>
            </div>
          </BaseCard>
        </details>
      </div>

      <aside class="col-side">
        <BaseCard class="code-card" title="接入代码">
          <div class="code-tabs">
            <BaseButton
              v-for="t in CODE_TABS"
              :key="t.key"
              size="sm"
              :active="codeTab === t.key"
              @click="codeTab = t.key"
            >{{ t.label }}</BaseButton>
          </div>

          <BaseCheck
            v-if="codeTab !== 'anthropic'"
            v-model="stream"
            label="示例使用流式"
          />

          <pre id="policy-code" class="code">{{ example }}</pre>

          <div class="row code-foot">
            <BaseButton size="sm" variant="ghost" @click="copyExample">复制</BaseButton>
            <span class="muted">model = <code>{{ modelName }}</code></span>
          </div>
          <p class="muted hint">
            base_url：<code>{{ baseURL }}</code><br />
            策略名同样出现在 <code>/v1/models</code> 里，<code>owned_by</code> 为 gateway。
            示例中的密钥是占位符，控制台不会读取真实密钥。
          </p>
        </BaseCard>
      </aside>
    </div>

    <BaseDialog
      v-if="createOpen"
      title="新建路由策略"
      confirm-label="创建"
      @cancel="createOpen = false"
      @confirm="submitCreate"
    >
      <div class="create-form">
        <BaseInput
          v-model="createForm.name"
          label="名称（同时是 model 字段里填的虚拟模型名）"
          placeholder="vision"
          :error="createError"
          :disabled="creating"
          monospace
        />
        <BaseInput
          v-model="createForm.description"
          label="说明（可选，显示在 /v1/models）"
          :disabled="creating"
        />
        <BaseCheck
          v-model="createForm.copyAuto"
          label="以 auto 为模板（取消则从工厂默认值开始）"
          :disabled="creating"
        />
        <p class="muted hint">
          创建后会自动选中它；之后可以分别调整开关、硬性要求、权重与惩罚。
        </p>
      </div>
    </BaseDialog>
  </div>
</template>

<style scoped>
.layout {
  display: grid;
  grid-template-columns: minmax(0, 1fr) 380px;
  gap: var(--sp-4);
  align-items: start;
}
.col-main { min-width: 0; }
.col-side { position: sticky; top: var(--sp-4); }
@media (max-width: 1100px) {
  .layout { grid-template-columns: minmax(0, 1fr); }
  .col-side { position: static; }
}

.policy-tabs {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: var(--sp-2);
  margin-bottom: var(--sp-3);
}
.head {
  display: flex;
  align-items: flex-end;
  gap: var(--sp-3);
  margin-bottom: var(--sp-3);
}
.head > :first-child { flex: 1; min-width: 0; }
.builtin-desc { margin: 0; }

.sec { margin-bottom: var(--sp-4); }
.sec__title {
  margin: 0 0 var(--sp-2);
  font-size: var(--fs-sm);
  font-weight: 500;
  color: var(--text-muted);
}
.grid { display: grid; gap: var(--sp-3); }
.grid--3 { grid-template-columns: repeat(3, minmax(0, 1fr)); }
.grid--2 { grid-template-columns: repeat(2, minmax(0, 1fr)); }
@media (max-width: 720px) {
  .grid--3, .grid--2 { grid-template-columns: minmax(0, 1fr); }
}

.actions { margin-top: var(--sp-4); }
.row { display: flex; align-items: center; gap: var(--sp-2); }
.dirty { color: var(--accent-text); font-size: var(--fs-sm); font-weight: 500; }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.hint { margin: var(--sp-2) 0 0; color: var(--text-muted); font-size: var(--fs-xs); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: 0; }

.global { margin-bottom: var(--sp-4); }
.global > summary {
  cursor: pointer;
  padding: var(--sp-2) 0;
  color: var(--text-muted);
  font-size: var(--fs-sm);
  user-select: none;
}
.global > summary:hover { color: var(--text); }

.code-tabs { display: flex; flex-wrap: wrap; gap: var(--sp-1); margin-bottom: var(--sp-2); }
.code-card { position: sticky; top: var(--sp-4); }
.code {
  margin: var(--sp-2) 0;
  padding: var(--sp-3);
  background: var(--surface-sunk);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: var(--fs-xs);
  line-height: 1.55;
  white-space: pre;
  overflow-x: auto;
  max-height: 420px;
  overflow-y: auto;
}
.code-foot { justify-content: space-between; }
.code-foot code { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
.create-form { display: flex; flex-direction: column; gap: var(--sp-3); }
</style>
