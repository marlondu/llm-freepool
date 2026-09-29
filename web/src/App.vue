// 应用外壳：三种互斥的视图状态。
//
// 未登录只见登录卡、必须改密时只剩改密卡、正常才是控制台本身（FR-14.3 / FR-14.12）。
// 用**整块替换**而不是弹窗，是因为一个还没选过自己口令的账户不该被递上策略编辑器。
//
// 样式是临时的：T20 换成设计系统。这里只保证不塌、能看清。

<script setup>
import { onMounted, ref, computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { session, can, visibleTabs, loadSession, login, logout, changePassword } from './session.js'
import { setUnauthenticatedHandler } from './api.js'

const route = useRoute()
const router = useRouter()

const loginMode = ref('password')
const username = ref('')
const password = ref('')
const token = ref('')
const busy = ref(false)
const error = ref('')

const currentPassword = ref('')
const newPassword = ref('')

const tabs = computed(() => visibleTabs())
const identity = computed(() => {
  if (!session.me) return ''
  // token 会话没有账户可命名，控制台如实说"以 token 登录"而不是显示一个空名字。
  return session.me.token_session
    ? '以 admin token 登录（无账户身份）'
    : `${session.me.username}（${session.me.role}）`
})

// 任何请求拿到 401 都回到登录态，不必等下一次轮询。
setUnauthenticatedHandler(() => {
  session.me = null
  session.state = 'anonymous'
})

// 会话就绪后，把路由落到第一个**可见**的标签页：落在一个被能力门藏起来的页面上，
// 页面会是空的，而空页面看起来像坏了。
watch(
  () => session.state,
  async (state) => {
    if (state !== 'ready') return
    const visible = visibleTabs()
    if (!visible.length) return
    const current = visible.find((t) => t.route === route.path)
    if (!current) router.replace(visible[0].route)
  },
)

async function onLogin() {
  error.value = ''
  busy.value = true
  try {
    await login(
      loginMode.value === 'password'
        ? { username: username.value.trim(), password: password.value }
        : { token: token.value },
    )
    password.value = ''
    token.value = ''
  } catch (err) {
    error.value = err.message
  } finally {
    busy.value = false
  }
}

async function onChangePassword() {
  error.value = ''
  busy.value = true
  try {
    await changePassword({
      current_password: currentPassword.value,
      new_password: newPassword.value,
    })
    currentPassword.value = ''
    newPassword.value = ''
  } catch (err) {
    error.value = err.message
  } finally {
    busy.value = false
  }
}

async function onLogout() {
  await logout()
  password.value = ''
  token.value = ''
}

onMounted(loadSession)
</script>

<template>
  <div class="shell">
    <header v-if="session.state === 'ready'" class="topbar">
      <strong class="brand">llm-api-gateway</strong>
      <span class="muted">{{ identity }}</span>
      <button class="ghost" @click="onLogout">退出</button>
    </header>

    <!-- 未登录 -->
    <section v-if="session.state === 'anonymous'" class="card">
      <h1>登录</h1>
      <div class="row">
        <button :class="loginMode === 'password' ? 'active' : 'ghost'" @click="loginMode = 'password'">
          账号登录
        </button>
        <button :class="loginMode === 'token' ? 'active' : 'ghost'" @click="loginMode = 'token'">
          使用 admin token
        </button>
      </div>
      <form @submit.prevent="onLogin">
        <template v-if="loginMode === 'password'">
          <input v-model="username" type="text" placeholder="用户名" autocomplete="username" />
          <input v-model="password" type="password" placeholder="口令" autocomplete="current-password" />
        </template>
        <input v-else v-model="token" type="password" placeholder="admin token" autocomplete="off" />
        <button type="submit" :disabled="busy">{{ busy ? '登录中…' : '登录' }}</button>
      </form>
      <p v-if="error" class="error">{{ error }}</p>
      <p v-if="session.error" class="error">{{ session.error }}</p>
    </section>

    <!-- 待改密：整个界面只剩这一张卡 -->
    <section v-else-if="session.state === 'must-change'" class="card">
      <h1>请先修改口令</h1>
      <p class="muted">
        这个账户的口令是系统生成的，必须换成只有你知道的口令才能继续使用控制台。
      </p>
      <form @submit.prevent="onChangePassword">
        <input v-model="currentPassword" type="password" placeholder="当前口令" autocomplete="current-password" />
        <input v-model="newPassword" type="password" placeholder="新口令" autocomplete="new-password" />
        <button type="submit" :disabled="busy">{{ busy ? '提交中…' : '修改并继续' }}</button>
      </form>
      <p v-if="error" class="error">{{ error }}</p>
    </section>

    <!-- 正常控制台 -->
    <template v-else-if="session.state === 'ready'">
      <nav class="tabs">
        <RouterLink v-for="t in tabs" :key="t.key" :to="t.route" class="tab">
          {{ t.label }}
        </RouterLink>
      </nav>
      <main class="main">
        <RouterView />
      </main>
    </template>

    <p v-else class="muted">正在检查会话…</p>
  </div>
</template>

<style>
/* 临时样式，T20 换成设计系统。只保证可读与不塌。 */
:root { color-scheme: light; }
* { box-sizing: border-box; }
body {
  margin: 0;
  font: 14px/1.6 system-ui, -apple-system, "Segoe UI", "Noto Sans CJK SC", sans-serif;
  color: #1f2328;
  background: #f6f7f9;
}
.shell { max-width: 1100px; margin: 0 auto; padding: 24px 16px 48px; }
.topbar { display: flex; align-items: center; gap: 12px; padding-bottom: 12px; border-bottom: 1px solid #e3e6ea; }
.brand { font-size: 16px; }
.muted { color: #6b7280; }
.error { color: #b42318; }
.card { background: #fff; border: 1px solid #e3e6ea; border-radius: 6px; padding: 20px; margin: 16px 0; }
.row { display: flex; gap: 8px; margin-bottom: 12px; }
.tabs { display: flex; flex-wrap: wrap; gap: 6px; margin: 16px 0; }
.tab {
  padding: 6px 12px; border: 1px solid #e3e6ea; border-radius: 4px;
  text-decoration: none; color: #1f2328; background: #fff;
}
.tab.router-link-active { background: #1f6feb; border-color: #1f6feb; color: #fff; }
form { display: flex; flex-direction: column; gap: 8px; max-width: 380px; }
input { padding: 8px 10px; border: 1px solid #d6d9de; border-radius: 4px; font: inherit; }
button {
  padding: 8px 14px; border: 1px solid #1f6feb; border-radius: 4px;
  background: #1f6feb; color: #fff; font: inherit; cursor: pointer;
}
button.ghost { background: #fff; color: #1f2328; border-color: #d6d9de; }
button.active { background: #1f6feb; color: #fff; }
button:disabled { opacity: 0.6; cursor: default; }
</style>
