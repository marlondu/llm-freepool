// 会话状态：我是谁、我能做什么。
//
// 能力清单来自 GET /admin/api/session，服务端读的是权限守卫用的**同一张表**。
// 这里刻意不保存 role 并据此判断——那等于把 §3.2 的权限矩阵抄一份到前端，而没人会在
// 矩阵变化时去改它；它的失败方式是静默的：控件还在、每次点击 403、运维于是判断
// "网关坏了"。问服务端之后，矩阵仍然是唯一写权限的地方，将来给某个角色加一项能力，
// 对应的控件会自己出现，这里一行都不用改。
//
// internal/web 与 internal/admin 的测试守着这条：web/src/ 里不允许出现按角色分支。

import { reactive } from 'vue'
import { api, ApiError } from './api.js'
import access from './gateway-access.json'

export const session = reactive({
  /** null = 未知；{} = 空闲 */
  me: null,
  loading: true,
  error: '',
  /** 'unknown' | 'anonymous' | 'must-change' | 'ready' */
  state: 'unknown',
})

/** 当前身份有没有某项能力。没有会话时一律为 false。 */
export function can(cap) {
  if (!cap || !session.me) return false
  return session.me.capabilities.includes(cap)
}

/** 可见的标签页，顺序与声明一致。 */
export function visibleTabs() {
  return access.tabs.filter((t) => can(t.cap))
}

/** 需要能力的动作；cap 为 null 的（附 why）视为永远可见。 */
export function allows(actionId) {
  const action = access.actions.find((a) => a.id === actionId)
  if (!action) return false
  if (action.cap === null) return true
  return can(action.cap)
}

/** 拉取当前身份，并把状态切到对应的视图分支。 */
export async function loadSession() {
  session.loading = true
  session.error = ''
  try {
    session.me = await api('/session')
    session.state = session.me.must_change_password ? 'must-change' : 'ready'
  } catch (err) {
    if (err instanceof ApiError && err.isUnauthenticated) {
      session.me = null
      session.state = 'anonymous'
    } else {
      session.error = err.message
      session.state = 'anonymous'
    }
  } finally {
    session.loading = false
  }
}

export async function login({ username, password, token }) {
  const body = token ? { token } : { username, password }
  const out = await api('/login', { method: 'POST', body })
  // 口令与 token 用完立刻清空：留在 DOM 里的口令等于留在截图里的口令。
  await loadSession()
  return out
}

export async function changePassword({ current_password, new_password }) {
  await api('/password', {
    method: 'POST',
    body: { current_password, new_password },
  })
  // 改密会 bump session epoch 使旧 cookie 失效，所以必须重新拉一次会话。
  await loadSession()
}

export async function logout() {
  try {
    await api('/logout', { method: 'POST' })
  } catch {
    // 登出失败也要把界面切回登录态：一个登不掉的会话比一个多余的 401 更糟。
  }
  session.me = null
  session.state = 'anonymous'
}
