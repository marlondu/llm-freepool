<script setup>
// API Keys。
//
// **归属过滤是服务端的事，这一页一次都不做。** `/admin/api/keys` 对管理员返回全部、
// 对普通账户只返回它自己的（handleKeysList 里的 `seesEveryKey` 分支，FR-14.7）。
// 前端如果再按 owner_id 过滤一遍，就是 AGENTS.md §13 说的"事后过滤"——它会在
// `limit` 之后收窄，给出一个残缺的页，而列表 API 没有分页，所以今天看不出问题、
// 明天加了分页就会变成"这部署里明明有 20 把 key，界面只有 5 把"。
// T27 会加一条 `grep` 断言：`web/src/` 里不允许出现按 owner 的过滤。
//
// 这一页对两个角色都可见（keys:own 在矩阵里给两个角色），差别只有两处，而且都由
// 能力决定而不是由角色名决定：
//
// - **归属列**：只对 keys:manage 渲染。普通账户那一列每行都是同一个值，纯噪音——
//   不是渲染出来然后灰掉，是整列不出现。
// - **一句说明**："我的密钥"还是"全部密钥（包括系统级）"。普通账户的第一个问题就是
//   "别的密钥呢"，而答案不该要求他去读源码。

import { ref, computed, onUnmounted } from 'vue'
import { api } from '../api.js'
import { useResource } from '../useResource.js'
import { can } from '../session.js'
import { toast, toastError } from '../toast.js'
import { confirmDialog } from '../confirm.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseButton from '../components/BaseButton.vue'

// 能否看到别人（含系统级）的密钥。这是 capability 而不是 `role === 'admin'`。
const seeEveryKey = can('keys:manage')

const scopeText = seeEveryKey
  ? '显示全部密钥，包括系统级（不属于任何账户）。'
  : '只显示你这个账户名下的密钥。'

const { data, error, loadedAt, load } = useResource(() => api('/keys'))

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

// Go 的零值时间。服务端把"从未使用"表示成 0001-01-01T00:00:00Z，
// 直接 new Date() 格式化会得到 "1/1/1 08:00:00" ——一个看起来像 bug 的时间。
function fmtTime(t) {
  if (!t) return '从未'
  const d = new Date(t)
  if (!d || Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1) return '从未'
  return d.toLocaleString()
}

const columns = computed(() => {
  const cols = [{ key: 'label', label: '标签' }]
  if (seeEveryKey) cols.push({ key: 'owner', label: '归属', html: true })
  cols.push(
    { key: 'state',    label: '状态',   html: true },
    { key: 'prefix',   label: '前缀',   html: true },
    { key: 'allow',    label: '白名单' },
    { key: 'rpm',      label: 'RPM',    align: 'right' },
    { key: 'cap',      label: '日上限', align: 'right' },
    { key: 'requests', label: '今日请求', align: 'right', html: true },
    { key: 'tokens',   label: '今日 tokens', align: 'right' },
    { key: 'expires',  label: '过期' },
    { key: 'lastUsed', label: '最近使用' },
    { key: 'ops',      label: '操作',   html: true },
  )
  return cols
})

const rows = computed(() => {
  const keys = (data.value && data.value.keys) || []
  return keys.map((k) => {
    // 三种状态而不是两种：撤销过的 key **仍然存在**，只是不能用了。它和"停用"
    // 不一样的地方在于——撤销是可恢复的（重新启用），而删除不可恢复。界面把它们
    // 分成两个状态，操作列才有两个按钮（见下面的 ops），合并成一个"停用"会让
    // "可恢复"这个属性消失。
    const state = k.revoked
      ? '<span class="badge badge--danger">已撤销</span>'
      : k.enabled
        ? '<span class="badge badge--success">启用</span>'
        : '<span class="badge badge--neutral">停用</span>'
    return {
      id: k.id,
      label: esc(k.label || '—'),
      owner: k.owner_id
        ? `<code>${esc(k.owner_id)}</code>`
        : '<span class="muted-inline">系统</span>',
      state,
      // 前缀是密钥的身份标识，显示成等宽字体便于比对；完整 secret 不在任何地方出现
      // （创建时也只出现那一次）。
      prefix: `<code>${esc(k.prefix)}</code>`,
      allow: k.model_allowlist && k.model_allowlist.length
        ? esc(k.model_allowlist.join('、'))
        : '全部',
      rpm: k.rpm_limit || '—',
      cap: k.daily_token_cap || '—',
      // 表头写的是「今日」，而服务端的计数是惰性翻日的：只有在下一个请求到来时才
      // 重置到新的一天。所以一个安静的网关上，这个数字可能属于几天前——把 day 显示
      // 出来，读者才能判断表头说的是不是真话。Users.vue 的「今日用量」已经这么做了，
      // 两处必须一致，否则同一份数据在两个页面上给出不同的可信度。
      requests: `${(k.usage && k.usage.requests) || 0}` +
        (k.usage && k.usage.day ? ` <span class="muted-inline">${esc(k.usage.day)}</span>` : ''),
      tokens: (k.usage && k.usage.tokens) || 0,
      expires: k.expires_at ? fmtTime(k.expires_at) : '永久',
      lastUsed: fmtTime(k.last_used_at),
      ops:
        `<button class="row-btn" data-act="revoke" data-id="${esc(k.id)}"` +
        `${k.revoked ? ' disabled' : ''}>${k.revoked ? '已撤销' : '撤销'}</button> ` +
        `<button class="row-btn row-btn--danger" data-act="delete" data-id="${esc(k.id)}">删除</button>`,
    }
  })
})

// --- 行内操作（撤销 / 删除）------------------------------------------------
//
// 委托而不是逐行绑定：行是数据，每 5s 换一批。漏掉重建绑定就是"按钮点了没反应"。
async function onOps(e) {
  const btn = e.target.closest('button[data-act]')
  if (!btn || btn.disabled) return
  const id = btn.dataset.id
  const key = ((data.value && data.value.keys) || []).find((k) => k.id === id)
  const label = (key && key.label) || id

  // **撤销与删除是两个按钮，不合并。** 它们的后果不可逆程度不同：撤销是停用（可恢复），
  // 删除是永久销毁（用量记录一并消失）。把它们做成一个"停用"加一个下拉，或者让一个
  // 按钮按状态改变含义，都会让人在点之前搞不清这一下是不可逆的。
  if (btn.dataset.act === 'revoke') {
    const ok = await confirmDialog({
      title: '撤销这把密钥？',
      body: `「${label}」使用它的客户端会立即失效。密钥本身还在，之后可以重新启用。`,
      confirmText: '撤销',
    })
    if (!ok) return
    try {
      await api(`/keys/${encodeURIComponent(id)}`, { method: 'DELETE' })
      toast(`已撤销「${label}」`)
      load()
    } catch (err) {
      toastError(err.message)
    }
    return
  }

  const ok = await confirmDialog({
    title: '永久删除这把密钥？',
    body: `「${label}」以及它的用量记录会一并消失，无法恢复。如果只是想让它失效，用「撤销」。`,
    confirmText: '永久删除',
    danger: true,
  })
  if (!ok) return
  try {
    await api('/keys/delete', { method: 'POST', body: { id } })
    toast(`已删除「${label}」`)
    load()
  } catch (err) {
    toastError(err.message)
  }
}

// 刚创建出来的密钥（含一次性 secret）。整页唯一的"敏感值"，处理见下面 copySecret。
const created = ref(null)

// --- 新建 -----------------------------------------------------------------
//
// 这一页要能新建：T26 的三个表单是源、模型池、策略，不含密钥。而"只此一次的 secret"
// 只有在创建时才有，所以它属于本页而不是 T26。
const form = ref({ label: '', allowlist: '', rpm: '', cap: '', ttl: '' })
const busy = ref(false)
const formError = ref('')

async function onCreate() {
  formError.value = ''
  busy.value = true
  try {
    const res = await api('/keys', {
      method: 'POST',
      body: {
        label: form.value.label.trim(),
        // 白名单是逗号分隔的模型模式，留空 = 全部。空数组和 ["*"] 不是一回事，
        // 所以这里把空输入原样发成空数组，让服务端按"无限制"解释。
        model_allowlist: form.value.allowlist.split(',').map((v) => v.trim()).filter(Boolean),
        rpm_limit: Number(form.value.rpm || 0),
        daily_token_cap: Number(form.value.cap || 0),
        // 表单收的是**小时**，API 要的是**秒**。第一版直接把小时当成秒发出去，
        // 于是"有效期 24 小时"变成 24 秒——一把刚建好就过期的密钥，而且服务端
        // 不报错（24 秒是一个完全合法的 TTL）。
        ttl_seconds: Number(form.value.ttl || 0) * 3600,
      },
    })
    form.value = { label: '', allowlist: '', rpm: '', cap: '', ttl: '' }
    created.value = res
    load()
    toast(`已创建「${res.key.label || res.key.prefix}」`)
  } catch (err) {
    formError.value = err.message
  } finally {
    busy.value = false
  }
}

/**
 * 复制密钥。
 *
 * **不能只依赖 navigator.clipboard。** 它只在**安全上下文**（HTTPS 或 localhost）里
 * 存在，而这台机器的对外入口是 nginx 的明文 HTTP（docs/DEPLOY.md §5.1 记着"TLS 未
 * 启用"）。在那里 `navigator.clipboard` 是 undefined，直接调用会在**最需要复制的那
 * 一步**抛 TypeError——而那是整个流程里唯一没有第二次机会的动作：secret 只显示这一次。
 *
 * 所以三段降级：clipboard API → 隐藏 textarea + execCommand（老 API，明文下可用）
 * → 全选并告诉人手动按 Ctrl+C。最后一段不是失败，是唯一在所有环境下都成立的办法。
 */
async function copySecret() {
  const text = created.value && created.value.secret
  if (!text) return
  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text)
      toast('已复制到剪贴板')
      return
    }
  } catch { /* 落到下一段 */ }

  try {
    const ta = document.createElement('textarea')
    ta.value = text
    // 必须在文档里且可见才能选中；用 fixed 定位移出视口，而不是 display:none
    // （display:none 的元素不可选中，execCommand 会静默失败）。
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.top = '-1000px'
    document.body.appendChild(ta)
    ta.select()
    ta.setSelectionRange(0, text.length)
    const ok = document.execCommand('copy')
    document.body.removeChild(ta)
    if (ok) {
      toast('已复制到剪贴板')
      return
    }
  } catch { /* 落到最后一段 */ }

  // 最后一段：把 secret 全选好，让人按 Ctrl+C。
  const el = document.getElementById('one-time-secret')
  if (el) {
    const range = document.createRange()
    range.selectNodeContents(el)
    const sel = window.getSelection()
    sel.removeAllRanges()
    sel.addRange(range)
  }
  toastError('自动复制失败：密钥已选中，请按 Ctrl+C 复制')
}

// secret 卡片不能自动消失，但换页回来时也不该还挂着——那等于把凭据又展示了一次。
// 而它不能是"几秒后自动消失"：那是唯一一次能看到它，扫一眼就没了等于没给。
// 所以只在**离开这一页**时清掉。
onUnmounted(() => { created.value = null })
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}（下方是上一次成功读到的数据）</p>

    <!-- 只此一次：创建成功后立刻出现在列表最上面，且明确说明它不会再出现。 -->
    <BaseCard v-if="created" class="secret-card" title="这是唯一一次显示该密钥">
      <p class="warn">
        关闭这一页之后它就再也取不到了——服务端只保存它的哈希。丢失只能重建一把新的。
      </p>
      <div class="secret-row">
        <code id="one-time-secret" class="secret">{{ created.secret }}</code>
        <BaseButton size="sm" @click="copySecret">复制</BaseButton>
      </div>
      <p class="muted">
        {{ created.key.label || created.key.prefix }} · 前缀
        <code>{{ created.key.prefix }}</code>
        {{ seeEveryKey
          ? (created.key.owner_id ? '' : ' · 归属：系统级（token 会话没有账户身份）')
          : '' }}
      </p>
    </BaseCard>

    <!-- flush 卡片不要用 #actions：没有标题的卡头只剩右上角一个时间戳，中间一片
         空白，看起来像渲染坏了。所以说明与时间并成正文里的同一行。 -->
    <BaseCard flush>
      <div class="topline">
        <span class="scope">{{ scopeText }}</span>
        <span class="muted">{{ loadedAt ? '更新于 ' + loadedAt.toLocaleTimeString() : '读取中…' }}</span>
      </div>
      <div class="keys" @click="onOps">
        <BaseTable :columns="columns" :rows="rows" empty="（还没有密钥）" />
      </div>
    </BaseCard>

    <BaseCard title="新建密钥" desc="密钥属于创建它的那个账户；用 admin token 登录时创建的属于系统级">
      <form class="form-grid" @submit.prevent="onCreate">
        <BaseInput id="k-label" v-model="form.label" label="标签" placeholder="用于区分用途" />
        <BaseInput
          id="k-allow"
          v-model="form.allowlist"
          label="模型白名单"
          placeholder="逗号分隔，如 *:free,deepseek/*；留空 = 全部"
        />
        <BaseInput id="k-rpm" v-model="form.rpm" label="RPM 上限" type="number" placeholder="0 = 不限" />
        <BaseInput id="k-cap" v-model="form.cap" label="每日 token 上限" type="number" placeholder="0 = 不限" />
        <BaseInput
          id="k-ttl"
          v-model="form.ttl"
          label="有效期（小时）"
          type="number"
          placeholder="留空 = 永久"
        />
        <BaseButton class="form-submit" type="submit" :disabled="busy">
          {{ busy ? '创建中…' : '创建' }}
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
  /* 窄屏下两者挤在一行会让说明文案被压到换行，而它是要读的一句话。 */
  flex-wrap: wrap;
  padding: var(--sp-3) var(--sp-4);
}
.scope { color: var(--text-muted); font-size: var(--fs-sm); }
.keys :deep(.table-wrap) { border-top: 1px solid var(--border); }
.secret-card { border-color: var(--warning); }
.warn { color: var(--warning); font-size: var(--fs-sm); margin: 0 0 var(--sp-3); }
.secret-row { display: flex; gap: var(--sp-3); align-items: center; }
.secret {
  flex: 1;
  min-width: 0;
  /* secret 很长且不允许换行（换行后复制可能带上换行符），所以宁可横向滚动。 */
  overflow-x: auto;
  white-space: nowrap;
  padding: var(--sp-2);
  background: var(--surface-sunk);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  font-size: var(--fs-sm);
}
/* .form-grid 与 .form-submit 的样式在 tokens.js 里，不在这里重定义。
   这里曾经重定义了一份 form-grid 并写成 align-items: end —— 而全局那份是
   `> * { align-self: start }`，正是 T20 为"带 hint 的字段高度不一时基线错开"定下的。
   本地重定义把它悄悄覆盖掉了，而两份定义长得几乎一样，所以没人会发现。 */
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: var(--sp-3) 0 0; }
</style>
