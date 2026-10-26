<script setup>
// 用户管理（FR-14.10）。
//
// **整页对 `user` 角色不渲染。** 声明在 gateway-access.json 的 tab 上（cap 是
// users:read），所以导航里就没有这一项，路由守卫也会把手输的 #/users 弹走。这里不再
// 加一层 v-if——那会是同一个判断的第三份拷贝。
//
// **最后一个 admin 的三条操作**（降级 / 停用 / 删除）由服务端拒绝，409 `last_admin`，
// 消息里已经写清了"为什么现在不行、要去哪里修"。控制台的责任是**把那句话原样显示出来**，
// 而不是自己先判断"他是最后一个 admin 所以把按钮藏起来"——
//
//   - 藏起来的话，运维看到的是"这个部署不支持降级"，而不是"先建第二个 admin"；
//   - 而自己判断要复制一份"谁是最后一个 admin"的算法到前端，而它必然与服务端的
//     activeAdmins() 漂移（那个数只算**启用中**的 admin）。
//
// 所以按钮一律可点，冲突交给服务端说。实测三条消息各不相同：
// "refusing to change role / change status / delete: this is the last active
// administrator, and a directory with no administrator can only be repaired from
// the server"。

import { ref, computed } from 'vue'
import { api } from '../api.js'
import { useResource } from '../useResource.js'
import { toast, toastError } from '../toast.js'
import { confirmDialog } from '../confirm.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseSelect from '../components/BaseSelect.vue'
import BaseButton from '../components/BaseButton.vue'
import BaseDialog from '../components/BaseDialog.vue'

const { data, error, loadedAt, load } = useResource(() => api('/users'))

// --- 一次性凭据（建号生成的口令 / 重置后的口令）---------------------------
//
// 它进的是**对话框而不是 toast**：一个 4 秒后消失、还没来得及复制的口令，等于没显示。
// 复制走 confirm.js 那套三段降级（明文 HTTP 下 clipboard API 不存在）。
const secret = ref(null)

async function copySecret() {
  const text = secret.value && secret.value.password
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
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.top = '-1000px'
    document.body.appendChild(ta)
    ta.select()
    ta.setSelectionRange(0, text.length)
    const ok = document.execCommand('copy')
    document.body.removeChild(ta)
    if (ok) { toast('已复制到剪贴板'); return }
  } catch { /* 落到最后一段 */ }
  const el = document.getElementById('user-secret-value')
  if (el) {
    const range = document.createRange()
    range.selectNodeContents(el)
    const sel = window.getSelection()
    sel.removeAllRanges()
    sel.addRange(range)
  }
  toastError('自动复制失败：口令已选中，请按 Ctrl+C 复制')
}

// --- 展示 -----------------------------------------------------------------
// Go 的零值时间表示"从未"。直接格式化会得到 1/1/1，而"从未"才是这句话的意思。
function fmtTime(t) {
  if (!t) return '从未'
  const d = new Date(t)
  if (Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1) return '从未'
  return d.toLocaleString()
}

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

const columns = [
  // html: true —— 用户名列里拼了 <strong> 与"待改密"徽标。漏掉这个标记不会报错，
  // 它会把标签当**文本**显示出来（`StaticText "<strong>ivy</strong> …"`），也就是
  // "看起来是 HTML 源码的表格"。同一个错在 T22 的"启用"列犯过一次。
  { key: 'username', label: '用户名', html: true },
  { key: 'role',     label: '角色',     html: true },
  { key: 'status',   label: '状态',     html: true },
  { key: 'lastLogin', label: '最近登录' },
  { key: 'created',  label: '创建时间' },
  { key: 'keys',     label: '密钥',     align: 'right' },
  { key: 'usage',    label: '今日用量', html: true },
  { key: 'ops',      label: '操作',     html: true },
]

const rows = computed(() => {
  const users = (data.value && data.value.users) || []
  return users.map((u) => {
    const usage = u.usage_today || {}
    // 用量**带日期**。这两个计数器每天归零，而"3 req"单独看会被读成累计值——
    // 它不是。日期是这句话的一部分，不是脚注。
    const usageText = usage.requests
      ? `${usage.requests} req / ${usage.tokens} tok` +
        (usage.estimated ? '（含估算）' : '') +
        ` <span class="muted-inline">${esc(usage.day || '')}</span>`
      : '—'
    // "启用中/总数" 而不是单个数字：3 把里 1 把被撤销是一个要知道的事实，
    // 而只显示 3 会让人以为三把都能用。
    const keyText = u.key_count ? `${u.enabled_key_count}/${u.key_count}` : '无'
    const pending = u.must_change_password
      ? ' <span class="badge badge--warning">待改密</span>'
      : ''
    return {
      id: u.id,
      username: `<strong>${esc(u.username)}</strong>${pending}`,
      role: u.role === 'admin'
        ? '<span class="badge badge--accent">管理员</span>'
        : '<span class="badge badge--neutral">普通账户</span>',
      status: u.status === 'active'
        ? '<span class="badge badge--success">启用中</span>'
        : '<span class="badge badge--neutral">已停用</span>',
      lastLogin: esc(fmtTime(u.last_login_at)),
      created: esc(fmtTime(u.created_at)),
      keys: keyText,
      usage: usageText,
      // 四个按钮，全部可点——包括那些会被服务端以 409 last_admin 拒的。理由见文件头。
      ops:
        `<button class="row-btn" data-act="role" data-id="${esc(u.id)}" data-role="${esc(u.role)}">` +
        `${u.role === 'admin' ? '降为普通账户' : '升为管理员'}</button> ` +
        `<button class="row-btn" data-act="status" data-id="${esc(u.id)}" data-status="${esc(u.status)}">` +
        `${u.status === 'active' ? '停用' : '启用'}</button> ` +
        `<button class="row-btn" data-act="reset" data-id="${esc(u.id)}">重置口令</button> ` +
        `<button class="row-btn row-btn--danger" data-act="delete" data-id="${esc(u.id)}">删除</button>`,
    }
  })
})

const summary = computed(() => {
  const d = data.value
  if (!d) return ''
  return `共 ${d.count} 个账户 · ${d.admins} 个管理员 · ${d.enabled} 个启用中`
})

// --- 行内操作 -------------------------------------------------------------
//
// **服务端拒绝时原样显示它的消息。** 409 last_admin 那句话是有信息的（说清了是哪一条
// 操作、为什么、以及只能从服务器上修），把它换成一句自己的话就是把信息丢了。
async function onOps(e) {
  const btn = e.target.closest('button[data-act]')
  if (!btn || btn.disabled) return
  const id = btn.dataset.id
  const act = btn.dataset.act
  const user = ((data.value && data.value.users) || []).find((u) => u.id === id)
  const name = (user && user.username) || id

  if (act === 'role') {
    const next = btn.dataset.role === 'admin' ? 'user' : 'admin'
    const ok = await confirmDialog({
      title: next === 'user' ? '降为普通账户？' : '升为管理员？',
      body: next === 'user'
        ? `「${name}」将失去管理能力：看不到其他账户的密钥与请求，也不能改路由策略。`
        : `「${name}」将能看到全部密钥与全部请求。`,
      confirmText: next === 'user' ? '降级' : '升为管理员',
      danger: next === 'user',
    })
    if (!ok) return
    try {
      await api(`/users/${encodeURIComponent(id)}`, { method: 'PATCH', body: { role: next } })
      toast(`「${name}」已${next === 'user' ? '降为普通账户' : '升为管理员'}`)
    } catch (err) {
      toastError(`${err.message}`)
    }
    load()
    return
  }

  if (act === 'status') {
    const next = btn.dataset.status === 'active' ? 'disabled' : 'active'
    const ok = await confirmDialog({
      title: next === 'disabled' ? '停用这个账户？' : '启用这个账户？',
      body: next === 'disabled'
        ? `「${name}」的会话与密钥会立即失效。账户与历史记录保留。`
        : `「${name}」可以重新登录。它需要改过的口令才能进来（若此前被要求改密）。`,
      confirmText: next === 'disabled' ? '停用' : '启用',
      danger: next === 'disabled',
    })
    if (!ok) return
    try {
      await api(`/users/${encodeURIComponent(id)}`, { method: 'PATCH', body: { status: next } })
      toast(next === 'disabled' ? `「${name}」已停用，其会话立即失效` : `「${name}」已启用`)
    } catch (err) {
      toastError(`${err.message}`)
    }
    load()
    return
  }

  if (act === 'reset') {
    const ok = await confirmDialog({
      title: '重置这个账户的口令？',
      body: `服务端会生成一个新口令并显示一次。「${name}」的全部现有会话立即失效。`,
      confirmText: '重置',
    })
    if (!ok) return
    try {
      const res = await api(`/users/${encodeURIComponent(id)}/password`, { method: 'POST', body: {} })
      secret.value = { password: res.password, username: name, kind: 'reset' }
    } catch (err) {
      toastError(`${err.message}`)
    }
    load()
    return
  }

  // 删除：不可恢复，所以确认框里要把这件事和"停用"分开讲清楚。
  const ok = await confirmDialog({
    title: '永久删除这个账户？',
    body: (user && user.key_count
      ? `「${name}」名下还有 ${user.key_count} 把密钥，服务端会拒绝删除。`
      : `「${name}」会被永久删除，审计记录里引用它的 id 将无法再解析。`) +
      '如果只是想让它不能登录，用「停用」——那是可恢复的。',
    confirmText: '永久删除',
    danger: true,
  })
  if (!ok) return
  try {
    await api(`/users/${encodeURIComponent(id)}`, { method: 'DELETE' })
    toast(`已删除「${name}」`)
  } catch (err) {
    toastError(`${err.message}`)
  }
  load()
}

// --- 建号 -----------------------------------------------------------------
//
// 口令**留空就由服务端生成**。这不是为了省事：让人自己设一个初始口令，等于让它经手
// （聊天记录、密码管理器、便签）。服务端生成 + 只显示一次，是这道题的标准解法。
const form = ref({ username: '', role: 'user', password: '' })
const busy = ref(false)
const formError = ref('')

const roleOptions = [
  { value: 'user', label: '普通账户' },
  { value: 'admin', label: '管理员' },
]

async function onCreate() {
  formError.value = ''
  const username = form.value.username.trim()
  if (!username) { formError.value = '用户名不能为空'; return }
  busy.value = true
  try {
    const body = { username, role: form.value.role }
    const pw = form.value.password
    // 留空 = 不发 password 字段（而不是发空串）：空串会被当成"设了一个空口令"。
    if (pw) body.password = pw
    const res = await api('/users', { method: 'POST', body })
    form.value = { username: '', role: 'user', password: '' }
    if (res.password) {
      // 服务端生成了口令：只这一次，连服务端自己都取不回（它只存哈希）。
      secret.value = { password: res.password, username: res.user.username, kind: 'create' }
    } else {
      toast(`已创建 ${res.user.username}`)
    }
    load()
  } catch (err) {
    formError.value = err.message
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}（下方是上一次成功读到的数据）</p>

    <!-- 一次性口令。放对话框而不是卡片：关掉就没了，而它是唯一一次能看到的机会。 -->
    <BaseDialog
      v-if="secret"
      :title="secret.kind === 'create' ? '生成的初始口令（只显示这一次）' : '新口令（只显示这一次）'"
      confirm-label="我已保存"
      @confirm="secret = null"
      @cancel="secret = null"
    >
      <p class="muted">{{ secret.username }} · 它第一次登录时会被要求改成自己的。</p>
      <div class="secret-row">
        <code id="user-secret-value" class="secret">{{ secret.password }}</code>
        <BaseButton size="sm" @click="copySecret">复制</BaseButton>
      </div>
      <p class="warn">关掉之后无法再次查看——服务端只保存哈希。</p>
    </BaseDialog>

    <BaseCard flush>
      <div class="topline">
        <span class="scope">{{ summary }}</span>
        <span class="muted">{{ loadedAt ? '更新于 ' + loadedAt.toLocaleTimeString() : '读取中…' }}</span>
      </div>
      <div class="users" @click="onOps">
        <BaseTable :columns="columns" :rows="rows" empty="（没有账户）" />
      </div>
    </BaseCard>

    <BaseCard title="新建账户">
      <p class="muted desc">
        口令留空则由服务端生成，并只显示一次——让人自己设一个初始口令，等于让它经手。
      </p>
      <form class="form-grid" @submit.prevent="onCreate">
        <BaseInput id="u-name" v-model="form.username" label="用户名" placeholder="小写字母、数字、-、_" />
        <BaseSelect v-model="form.role" label="角色" :options="roleOptions" />
        <BaseInput
          id="u-pw"
          v-model="form.password"
          label="初始口令"
          type="password"
          autocomplete="new-password"
          hint="留空 = 服务端生成"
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
  flex-wrap: wrap;
  padding: var(--sp-3) var(--sp-4);
}
.scope { color: var(--text-muted); font-size: var(--fs-sm); }
.desc { margin: 0 0 var(--sp-3); }
.users :deep(.table-wrap) { border-top: 1px solid var(--border); }
.secret-row { display: flex; gap: var(--sp-3); align-items: center; margin: var(--sp-3) 0; }
.secret {
  flex: 1;
  min-width: 0;
  overflow-x: auto;
  white-space: nowrap;
  padding: var(--sp-2);
  background: var(--surface-sunk);
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  font-size: var(--fs-sm);
}
.warn { color: var(--warning); font-size: var(--fs-sm); margin: 0; }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: var(--sp-3) 0 0; }
</style>
