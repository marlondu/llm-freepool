// 入口：路由表 + 挂载。
//
// 路由用 **hash 模式**（createWebHashHistory）。原因是实测过的：internal/web 的
// handler 对 /admin/ 下任何未知路径返回 Go 的裸 404 而不是回 index.html，所以
// history 模式需要服务端加 SPA 回退。hash 模式服务端零改动，而深链接与刷新都正常。

import { createApp } from 'vue'
import { createRouter, createWebHashHistory } from 'vue-router'
import App from './App.vue'
import access from './gateway-access.json'
import { installTokens } from './tokens.js'
import { installRouteGuard } from './router-guard.js'

import Overview from './pages/Overview.vue'
import Sources from './pages/Sources.vue'
import Models from './pages/Models.vue'
import Keys from './pages/Keys.vue'
import Policy from './pages/Policy.vue'
import Tasks from './pages/Tasks.vue'
import Requests from './pages/Requests.vue'
import Users from './pages/Users.vue'
import Gallery from './pages/Gallery.vue'

// 组件表按 gateway-access.json 的 key 建立，而不是各写各的路径。
// 标签页的**可见性**由能力清单决定（App.vue 里按 can() 过滤），路由表只负责
// 路径到组件的映射——把可见性也塞进这里会变成第二份声明。
const pages = {
  dashboard: Overview,
  sources: Sources,
  models: Models,
  keys: Keys,
  policy: Policy,
  tasks: Tasks,
  requests: Requests,
  users: Users,
  gallery: Gallery,
}

const router = createRouter({
  history: createWebHashHistory(),
  // tabs 与 pages 都注册：tabs 进导航且按能力过滤，pages 只作为可达路由。
  // 两者都来自声明文件，所以「新增一个页面忘了声明」在测试里会失败。
  routes: [...access.tabs, ...access.pages].map((t) => ({
    path: t.route,
    name: t.key,
    component: pages[t.key],
  })),
})

// 守卫先装：第一次导航就会经过它，而它需要等会话加载完才能判断可见性。
installRouteGuard(router)

// 设计令牌必须在挂载前注入：组件的 scoped 样式在挂载时才生效，而它们引用的
// CSS 变量需要在第一帧就存在，否则会闪一下无样式的页面。
installTokens()

createApp(App).use(router).mount('#app')
