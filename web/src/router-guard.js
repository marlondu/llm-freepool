// 路由守卫。
//
// 解决的是一个具体的洞：**导航按能力过滤了，但地址栏没有。** 一个普通账户在控制台里
// 手输 #/users，原本会渲染出用户管理页——服务端随后对每个请求回 403，于是页面看着
// 加载了、内容全是错。服务端拦住是底线（那是真正的强制），但界面上出现一个"存在却
// 不能用"的页面，是在告诉运维"这个功能坏了"。
//
// 所以路由守卫做的是：如果目标是一个调用者没有的标签页，就把他送到第一个他有的
// 标签页。这不是安全措施，是让界面与权限一致。

import { session, firstVisibleTab, tabForRoute } from './session.js'

export function installRouteGuard(router) {
  let ready = null
  router.beforeEach(async (to) => {
    // 首次导航时会话还在加载：等它加载完再判断，否则会把一个"还不知道能不能看"的
    // 路由判成不可见，把所有人都踢到总览页。
    if (session.state === 'unknown') {
      if (!ready) {
        const { loadSession } = await import('./session.js')
        ready = loadSession()
      }
      await ready
    }
    // 会话是待改密状态时不路由：整个界面此时只剩改密卡，导航到哪一页都没有意义。
    if (session.state !== 'ready') return true

    const tab = tabForRoute(to.path)
    if (!tab) return true // 非标签页路由（组件总览），不参与能力门
    const first = firstVisibleTab()
    if (!first) return true
    // 已经能看到这个标签页，放行。
    if (session.me.capabilities.includes(tab.cap)) return true
    return first.route
  })
}
