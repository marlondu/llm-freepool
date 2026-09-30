// 一个"从 API 取数据、跟着全局心跳刷新"的资源。
//
// 抽出来是因为**五个页面要同一套行为**，而这套行为里有几条是"看着像小事、实际很容易写错"
// 的：
//
// 1. **刷新失败不清空数据。** 运维靠这些页面盯着网关，它在网络抖一下时变成"加载失败"
//    比"数字停在 20 秒前"更让人以为网关出事了。旧控制台是整块 innerHTML 替换，抖一下
//    页面就空了。
// 2. **离开页面要退订心跳。** 不退订就会向已销毁的组件写数据。
// 3. **服务端说"必须改密"时不要显示那句拒绝**，而要塌缩成改密卡（noteApiError）。
//
// 这三条里第 1 条是最容易被"重写一遍"丢掉的——每页自己写一遍 load 时，手边只有 happy
// path，很容易写成 `data.value = await api(...)` 然后在 catch 里顺手清空。

import { ref, onMounted, onUnmounted } from 'vue'
import { api, ApiError } from './api.js'
import { subscribe } from './ticker.js'
import { noteApiError } from './session.js'

/**
 * @param {() => Promise<any>} fetcher 返回 /admin/api 下的数据
 * @param {{poll?: boolean, transform?: (v: any) => any}} opts
 *        poll=false 的页面只在挂载时取一次（数据不会自己变的静态列表）。
 */
export function useResource(fetcher, { poll = true } = {}) {
  const data = ref(null)
  const error = ref('')
  const loading = ref(true)
  const loadedAt = ref(null)
  // 请求序号：轮询与手动刷新可能重叠（点"刷新"时正好赶上一次 tick）。晚回来的那次
  // 响应不该覆盖早回来的——两次读的是同一个端点，数据只差几毫秒，覆盖不掉什么，
  // 但**错误**会：一个失败一个成功时，界面不该显示"失败"却摆着新数据。
  let seq = 0

  async function load() {
    const mine = ++seq
    try {
      const value = await fetcher()
      if (mine !== seq) return
      data.value = value
      error.value = ''
      loadedAt.value = new Date()
    } catch (err) {
      if (mine !== seq) return
      // 强制改密是"身份变了"，不是"这一页取数失败"——交给会话层处理并返回 false，
      // 调用方就不该再把这条错误显示出来（那个界面马上要被换掉了）。
      if (noteApiError(err)) return
      error.value = err instanceof ApiError ? err.message : String((err && err.message) || err)
    } finally {
      if (mine === seq) loading.value = false
    }
  }

  let unsubscribe = null
  onMounted(() => {
    load()
    if (poll) unsubscribe = subscribe(load)
  })
  onUnmounted(() => {
    if (unsubscribe) unsubscribe()
  })

  return { data, error, loading, loadedAt, load }
}

/**
 * 把一组筛选条件编成 query 参数，**跳过空值**。
 *
 * 跳过是必须的而不是优化：后端 `q.Get("x") == "true"` 这类判断对空串是安全的，但
 * `filter.State = pool.State(state)` 不是——空串会变成一个**名为空的状态**去匹配，
 * 于是"不筛选"变成"筛不出任何东西"。这个坑在 /models 的 state 上真实存在。
 *
 * 参数名与后端一一对应，改动这里必须同时改 handler 的 doc 注释（那边列了完整的签名）。
 */
export function query(params) {
  const q = new URLSearchParams()
  for (const [k, v] of Object.entries(params)) {
    if (v === '' || v === null || v === undefined || v === false) continue
    q.set(k, v === true ? 'true' : String(v))
  }
  const s = q.toString()
  return s ? `?${s}` : ''
}
