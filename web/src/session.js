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

// 会话轮询间隔。旧控制台是 5s，这里用 30s，理由是两者要回答的问题不同：
//
// 5s 那次轮询的是**页面数据**，那是运维盯着的东西。/session 回答的是"我还是谁、
// 我还能做什么"，而**真正的强制在服务端每一次请求上**——账户被停用时，下一次 API
// 调用就会 401，不需要控制台知道。所以这里要解决的只是"角色变了界面要跟着变"，
// 那是显示问题，30s 完全够，而 5s 会让每个打开的控制台每分钟多打 11 个请求。
const SESSION_POLL_MS = 30000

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

/** 第一个可见的标签页。没有可见标签页时返回 null。 */
export function firstVisibleTab() {
  return visibleTabs()[0] || null
}

/** 该路由是不是一个需要能力的标签页；是的话返回它，否则 null。 */
export function tabForRoute(path) {
  return access.tabs.find((t) => t.route === path) || null
}

/** 拉取当前身份，并把状态切到对应的视图分支。 */
// 正在进行的首次加载。启动时有**两个**入口都想加载会话：路由守卫必须等它才能判断
// 目标路由可不可见，App.vue 的 onMounted 又要它来切换三态。两者并发，于是启动会打出
// 两个 /session。线上验收时从 chrome-devtools 的网络面板里逮到的。
//
// 去重放在这一层而不是让某一方不要调，是因为"同一个动作被触发两次"不止这一种来法：
// 连点两下按钮、StrictMode 之外将来加的某个 watch，都可能是第二个调用者。放在这里，
// 无论谁来都只有一个请求。
let inflight = null

async function fetchSession() {
  session.loading = true
  session.error = ''
  try {
    const me = await api('/session')
    // 服务端对"浏览器根本没有会话 cookie"这种情况回 200 + authenticated:false，
    // 而不是 401：401 会被浏览器记成一条 console error，而首屏那条红色恰好是
    // 每次验收都要人肉排除的噪声。cookie 存在但验不过的仍然是 401（那是真的
    // "会话没了"），走下面的分支。
    if (me && me.authenticated === false) {
      session.me = null
      session.state = 'anonymous'
    } else {
      session.me = me
      session.state = me.must_change_password ? 'must-change' : 'ready'
    }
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

export function loadSession() {
  if (inflight) return inflight
  inflight = fetchSession().finally(() => {
    // 清掉后下次调用会真的重新请求——改密完成后要立刻重读一次能力清单，
    // 而改密后调用的不是并发，inflight 早就是 null。
    inflight = null
  })
  return inflight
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

/**
 * 定期重读会话。
 *
 * 存在的理由不是"显得实时"，而是两个具体的失效：管理员降级或停用一个账户后，
 * 打开着的控制台会继续显示旧的角色与旧的操作按钮——**直到用户点了某个被拒绝的
 * 按钮**才知道。30s 是这个显示延迟的取值，不是安全边界（安全边界在服务端）。
 */
let pollTimer = null

export function startSessionPoll() {
  stopSessionPoll()
  pollTimer = setInterval(() => {
    // 只在就绪时轮询：未登录时重复打 /session 只会多出一串 401，而那正是浏览器
    // 控制台里唯一那条"报错"，白占 T28 的验收注意力。
    if (session.state !== 'ready') return
    api('/session')
      .then((me) => {
        session.me = me
        // 轮询途中被要求改密（管理员重置了口令）时，立刻塌缩到改密页。
        if (me.must_change_password) session.state = 'must-change'
      })
      .catch((err) => {
        // 会话没了就回登录态；setUnauthenticatedHandler 已经替 401 做了这件事，
        // 这里只处理网络抖动，不该把用户踢出界面。
        if (err instanceof ApiError && err.isUnauthenticated) {
          session.me = null
          session.state = 'anonymous'
        }
      })
  }, SESSION_POLL_MS)
}

export function stopSessionPoll() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

export async function logout() {
  try {
    await api('/logout', { method: 'POST' })
  } catch {
    // 登出失败也要把界面切回登录态：一个登不掉的会话比一个多余的 401 更糟。
  }
  stopSessionPoll()
  session.me = null
  session.state = 'anonymous'
}

/**
 * 把"服务端说这个账户必须改密"这件事接到界面上。
 *
 * /session 本身在强制改密的允许清单里，所以正常路径下我们靠它的
 * must_change_password 字段就知道该显示改密页（loadSession 已处理）。但**其它
 * 端点不在清单里**：一个待改密账户如果打开了某个页面（浏览器里还留着上一次的
 * 标签），那些请求会得到 403 password_change_required。这时界面必须塌缩成改密卡，
 * 而不是把服务端的拒绝原样显示成一个看不懂的提示。
 */
export function noteApiError(err) {
  if (err instanceof ApiError && err.mustChangePassword) {
    stopSessionPoll()
    session.state = 'must-change'
    return true
  }
  return false
}
