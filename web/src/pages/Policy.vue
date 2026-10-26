<script setup>
// 路由策略。
//
// **只提交用户实际改过的字段**（§3.6）。这不是洁癖，是一条会造成真实故障的规则：
// 现状（`29a1da5` 之前）是"读什么写什么"的 GET→PUT 全量往返，而
// `WeightsConfig` 里有两个字段**表单上根本没有**——`target_latency_ms` 与
// `recent_fail_window_seconds`。全量往返会在每次保存时把它们写成零。
//
// **粒度只能到"组"，不能到叶子。** 服务端的合并语义是两层、且不对称：
//
//   顶层   字段是**指针**（`*bool` / `*int` / `*WeightsConfig`），
//          `if req.OnlyFree != nil` 才写 —— 整组不出现 = 完全不碰。
//   组内   字段是**普通值**（`float64` / `int`）——
//          `weights: {success: 0.3}` 会让 `newest`/`latency`/… 全部变成 **0**。
//
// 所以规则是：**顶层按组 diff；某组里有任何叶子变了，就把该组所有叶子都发**。
// 逐叶子发会静默清零兄弟权重——那正是"看着保存成功了，路由行为全变了"。
//
// 而那两个表单上没有的字段必须**跟着该组一起原样带过去**（值取自 GET，
// 它已经是 effective 值），否则组一变它们就被清零。
//
// 表单结构与 diff 规则写在同一份 schema 里，因为它们必须一致：表单少一个字段而
// diff 不知道，就会在保存时静默丢掉它。

import { ref, computed, onMounted } from 'vue'
import { api, ApiError } from '../api.js'
import BaseCard from '../components/BaseCard.vue'
import BaseButton from '../components/BaseButton.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseCheck from '../components/BaseCheck.vue'
import { toast, toastError } from '../toast.js'

// schema：每一项声明自己属于哪一组、类型是什么、以及要不要出现在表单上。
// `hidden: true` 的字段**表单不渲染但参与 diff**——它们只是随组带过去。
const SCHEMA = [
  { path: 'only_free',           label: '只用免费模型',        type: 'bool' },
  { path: 'require_probe_pass',  label: '必须探测通过才路由',   type: 'bool' },
  { path: 'max_attempts',        label: '最大尝试次数',         type: 'int' },

  { path: 'weights.newest',      label: '权重 · 最新',       type: 'float', step: '0.01' },
  { path: 'weights.success',     label: '权重 · 成功率',     type: 'float', step: '0.01' },
  { path: 'weights.latency',     label: '权重 · 延迟',       type: 'float', step: '0.01' },
  { path: 'weights.context_fit', label: '权重 · 上下文匹配',  type: 'float', step: '0.01' },
  { path: 'weights.manual',      label: '权重 · 人工标记',    type: 'float', step: '0.01' },
  // 表单上不渲染，但必须随 weights 组一起带过去（见文件头）。
  { path: 'weights.target_latency_ms',         type: 'int',   hidden: true },
  { path: 'weights.recent_fail_window_seconds', type: 'int', hidden: true },

  { path: 'penalties.rate_limit',   label: '惩罚 · 触发限速', type: 'float', step: '0.01' },
  { path: 'penalties.recent_fail',  label: '惩罚 · 近期失败', type: 'float', step: '0.01' },

  { path: 'breaker.min_samples',          label: '熔断 · 最少样本',     type: 'int' },
  { path: 'breaker.error_rate',           label: '熔断 · 错误率阈值',   type: 'float', step: '0.01' },
  { path: 'breaker.cooldown_seconds',     label: '熔断 · 冷却秒数',     type: 'int' },
  { path: 'breaker.max_cooldown_seconds', label: '熔断 · 最长冷却秒数', type: 'int' },

  { path: 'probe.enabled',                   label: '启用探测',       type: 'bool' },
  { path: 'probe.daily_l2_limit_per_source', label: '每日 L2 额度 / 源', type: 'int' },
  { path: 'probe.trust_l1',                  label: '信任 L1 结果',   type: 'bool' },
]

const GROUPS = ['weights', 'penalties', 'breaker', 'probe']
const SCALARS = ['only_free', 'require_probe_pass', 'max_attempts']

/** 按点分路径取值。缺失时返回 undefined —— 那与"值是 undefined"要区分开。 */
function get(obj, path) {
  let cur = obj
  for (const k of path.split('.')) {
    if (cur === null || cur === undefined) return undefined
    cur = cur[k]
  }
  return cur
}

function set(obj, path, value) {
  const parts = path.split('.')
  let cur = obj
  for (let i = 0; i < parts.length - 1; i++) {
    if (cur[parts[i]] === undefined) cur[parts[i]] = {}
    cur = cur[parts[i]]
  }
  cur[parts[parts.length - 1]] = value
}

const loaded = ref(null)   // GET 回来的基线，diff 的另一方
const form = ref({})       // 用户看到 / 改动的值
const busy = ref(false)
const error = ref('')

// 表单里是字符串（输入框就是字符串），比较前要按 schema 的类型归一，
// 否则 "2" !== 2 会让每个数字字段永远显示成"已改动"。
function typed(field, raw) {
  if (field.type === 'bool') return !!raw
  if (raw === '' || raw === null || raw === undefined) return raw
  const n = Number(raw)
  if (Number.isNaN(n)) return raw
  return field.type === 'int' ? Math.trunc(n) : n
}

function hydrate(policy) {
  const f = {}
  for (const field of SCHEMA) set(f, field.path, get(policy, field.path))
  form.value = f
  loaded.value = JSON.parse(JSON.stringify(policy))
}

/** 哪些字段被改过。返回值既给"有 N 处改动"的提示，也给提交用。 */
const changed = computed(() => {
  const out = []
  if (!loaded.value) return out
  for (const field of SCHEMA) {
    const now = typed(field, get(form.value, field.path))
    const was = get(loaded.value, field.path)
    if (now !== was) out.push({ field, now, was })
  }
  return out
})

/**
 * 组出请求体。**顶层按组 diff，组内全发** —— 理由见文件头。
 *
 * 注意 `has()` 用的是"该组下**任何**叶子变了"，包括 hidden 的那两个：它们变了
 * （虽然用户没碰，因为 GET 给的就是 effective 值、我们原样带过去，理论上不会变）
 * 也不该触发发送。判据是可见叶子，hidden 的只在跟着走。
 */
function buildBody() {
  const body = {}
  const dirtyPaths = new Set(changed.value.map((c) => c.field.path))
  for (const key of SCALARS) {
    if (dirtyPaths.has(key)) body[key] = get(form.value, key)
  }
  for (const g of GROUPS) {
    const fields = SCHEMA.filter((f) => f.path.startsWith(g + '.'))
    const visibleChanged = fields.some(
      (f) => !f.hidden && dirtyPaths.has(f.path),
    )
    if (!visibleChanged) continue
    // 整组发：组内的普通值字段缺席即零值。
    const obj = {}
    for (const f of fields) obj[f.path.slice(g.length + 1)] = typed(f, get(form.value, f.path))
    body[g] = obj
  }
  return body
}

async function load() {
  error.value = ''
  try {
    hydrate(await api('/policy'))
  } catch (err) {
    if (err instanceof ApiError) error.value = err.message
    else throw err
  }
}

async function save() {
  const body = buildBody()
  if (Object.keys(body).length === 0) {
    toast('没有改动')
    return
  }
  busy.value = true
  try {
    await api('/policy', { method: 'PUT', body })
    toast('策略已保存并生效')
    await load()   // 重新 GET：存下去的是存储值，读回来的才是下一次 diff 的基线
  } catch (err) {
    toastError(err.message)
  } finally {
    busy.value = false
  }
}

function revert() {
  if (loaded.value) {
    form.value = JSON.parse(JSON.stringify(loaded.value))
  }
}

onMounted(load)

const visibleFields = SCHEMA.filter((f) => !f.hidden)
// 标量字段没有点号，而它们的 path 本身各不相同（only_free / require_probe_pass /
// max_attempts）。直接用 split('.')[0] 会让它们各自成一节——第一版就是这样，
// 渲染出 7 个分组，其中 3 个的标题还是 undefined（空字符串）。
const SCALAR_GROUP = 'flags'
const sectionOf = (f) => (f.path.includes('.') ? f.path.split('.')[0] : SCALAR_GROUP)
const sections = computed(() => {
  const labels = {
    [SCALAR_GROUP]: '开关与尝试',
    weights: '路由权重',
    penalties: '惩罚项',
    breaker: '熔断',
    probe: '探测',
  }
  const out = []
  let cur = null
  for (const f of visibleFields) {
    const s = sectionOf(f)
    if (!cur || cur.key !== s) {
      cur = { key: s, title: labels[s], fields: [] }
      out.push(cur)
    }
    cur.fields.push(f)
  }
  return out
})

/** 某一组里被改过的字段（用于组标题下的一行说明）。 */
function dirtyIn(groupKey) {
  return changed.value.filter((c) => sectionOf(c.field) === groupKey)
}
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}</p>

    <BaseCard>
      <template #actions>
        <span v-if="changed.length" class="dirty">{{ changed.length }} 处改动</span>
        <span v-else class="muted">与已保存的策略一致</span>
      </template>

      <p class="muted intro">
        保存时只提交你改过的那些组。组内的字段会一起发出去——服务端在该组内部是整块替换，
        漏掉一个就会变成零值。
      </p>

      <form @submit.prevent="save">
        <section v-for="sec in sections" :key="sec.key" class="sec">
          <h3 class="sec__title">{{ sec.title }}</h3>
          <!-- 用 BaseInput / BaseCheck 而不是手搓 <label class="field">：后者绕开了
               组件自带的样式，于是这个页面的输入框与其它页面的**看起来不是同一套控件**
               （高度、内边距、边框色都差一点）。而"这是同一个控件"这种一致性恰恰是
               基础组件存在的理由。 -->
          <div class="form-grid">
            <template v-for="f in sec.fields" :key="f.path">
              <BaseCheck
                v-if="f.type === 'bool'"
                :model-value="!!get(form, f.path)"
                :label="f.label"
                @update:model-value="set(form, f.path, $event)"
              />
              <BaseInput
                v-else
                :model-value="get(form, f.path)"
                :label="f.label"
                type="number"
                :step="f.step || '1'"
                @update:model-value="set(form, f.path, $event)"
              />
            </template>
          </div>
          <!-- 改动说明放在组标题下，而不是给 16 个字段各挂一个标记点：那会让界面显得
               "到处都被改过"，而实际往往只改了一处。 -->
          <p v-if="dirtyIn(sec.key).length" class="dirty-fields">
            已改动：{{ dirtyIn(sec.key).map((c) => c.field.label).join('、') }}
          </p>
        </section>

        <div class="row actions">
          <BaseButton type="submit" :disabled="busy || !changed.length">
            {{ busy ? '保存中…' : '保存' }}
          </BaseButton>
          <BaseButton variant="ghost" :disabled="busy || !changed.length" @click="revert">放弃改动</BaseButton>
        </div>
      </form>
    </BaseCard>
  </div>
</template>

<style scoped>
.intro { margin: 0 0 var(--sp-4); }
.sec { margin-bottom: var(--sp-4); }
.sec__title {
  margin: 0 0 var(--sp-2);
  font-size: var(--fs-sm);
  font-weight: 500;
  color: var(--text-muted);
  text-transform: none;
}
.dirty { color: var(--accent-text); font-size: var(--fs-sm); font-weight: 500; }
.dirty-fields { margin: var(--sp-2) 0 0; color: var(--accent-text); font-size: var(--fs-xs); }
.actions { margin-top: var(--sp-4); }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: 0; }
</style>
