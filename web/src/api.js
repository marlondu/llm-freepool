// 唯一的 fetch 封装。
//
// 整个控制台只有这里发请求，为的是把三件容易散落的事收在一处：CSRF 头、错误信封的
// 解读、以及 401 时的降级。三件事都散进各组件的后果不是难看，而是**不一致**——某个
// 页面忘了带 CSRF，它的报错就与别的页面不同形状，而用户分不清那是权限问题还是自己
// 漏了什么。

const API = '/admin/api'
const CSRF = { 'X-Gateway-CSRF': '1' }

// ApiError 带状态码与机器可读的错误码，调用方需要区分"没登录"和"不许做"时用它，
// 而不是去猜文案。
export class ApiError extends Error {
  constructor(status, code, message) {
    super(message || `HTTP ${status}`)
    this.status = status
    this.code = code
  }

  // 未登录：会话不存在、过期、或账户已被停用。
  get isUnauthenticated() {
    return this.status === 401
  }

  // 身份有效但不被允许做这件事。与 401 必须分开：控制台要据此回到登录框，
  // 而 403 只该提示"你没有这个权限"，把用户送去登录框是帮倒忙。
  get isForbidden() {
    return this.status === 403
  }

  // 服务端的强制改密闸门（T7 / FR-14.3）。它也是一个 403，但含义完全不同：
  // 不是权限不足，是"这个账户还没选过自己的口令"。
  get mustChangePassword() {
    return this.status === 403 && this.code === 'password_change_required'
  }
}

// onUnauthenticated 由 App 注册：任何请求得到 401 时把界面切回登录态。
let onUnauthenticated = null
export function setUnauthenticatedHandler(fn) {
  onUnauthenticated = fn
}

export async function api(path, { method = 'GET', body } = {}) {
  const opts = { method, headers: {}, credentials: 'same-origin' }
  if (method !== 'GET') Object.assign(opts.headers, CSRF)
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json'
    opts.body = JSON.stringify(body)
  }

  let resp
  try {
    resp = await fetch(API + path, opts)
  } catch {
    // 网络层失败（网关没起来、被中间设备掐断）。这不是 HTTP 错误，fetch 直接抛，
    // 而一个只认状态码的调用方会把它显示成空白。
    throw new ApiError(0, 'network', '无法连接到网关')
  }

  const text = await resp.text()
  let data = null
  if (text) {
    try {
      data = JSON.parse(text)
    } catch {
      throw new ApiError(resp.status, 'bad_response', '网关返回了非 JSON 响应')
    }
  }

  if (!resp.ok) {
    const err = data && data.error ? data.error : {}
    if (resp.status === 401 && onUnauthenticated) onUnauthenticated()
    throw new ApiError(resp.status, err.code || '', err.message || resp.statusText)
  }
  return data
}
