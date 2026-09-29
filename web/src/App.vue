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
import BaseButton from './components/BaseButton.vue'
import BaseInput from './components/BaseInput.vue'
import BaseCard from './components/BaseCard.vue'
import ToastHost from './components/ToastHost.vue'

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
      <BaseButton variant="ghost" size="sm" @click="onLogout">退出</BaseButton>
    </header>

    <!-- 未登录：整个界面只有这一张卡 -->
    <BaseCard v-if="session.state === 'anonymous'" class="narrow" title="登录">
      <template #actions>
        <BaseButton
          size="sm"
          :variant="loginMode === 'password' ? 'solid' : 'ghost'"
          @click="loginMode = 'password'"
        >账号登录</BaseButton>
        <BaseButton
          size="sm"
          :variant="loginMode === 'token' ? 'solid' : 'ghost'"
          @click="loginMode = 'token'"
        >使用 admin token</BaseButton>
      </template>

      <form class="form" @submit.prevent="onLogin">
        <template v-if="loginMode === 'password'">
          <BaseInput id="login-username" v-model="username" label="用户名" autocomplete="username" />
          <BaseInput id="login-password" v-model="password" label="口令" type="password" autocomplete="current-password" />
        </template>
        <BaseInput
          v-else
          id="login-token"
          v-model="token"
          label="admin token"
          hint="GW_ADMIN_TOKEN，或首次启动时写入 state/admin-token 的值"
          autocomplete="off"
        />
        <BaseButton type="submit" :disabled="busy">{{ busy ? '登录中…' : '登录' }}</BaseButton>
      </form>
      <p v-if="error" class="error">{{ error }}</p>
      <p v-if="session.error && !error" class="error">{{ session.error }}</p>
    </BaseCard>

    <!-- 待改密：整个界面塌缩成这一张卡，而不是弹窗。
         一个还没选过自己口令的账户不该被递上策略编辑器（FR-14.12）。 -->
    <BaseCard v-else-if="session.state === 'must-change'" class="narrow" title="请先修改口令">
      <p class="muted">
        这个账户的口令是系统生成的，必须换成只有你知道的口令才能继续使用控制台。
      </p>
      <form class="form" @submit.prevent="onChangePassword">
        <BaseInput
          id="cur-pw"
          v-model="currentPassword"
          label="当前口令"
          type="password"
          autocomplete="current-password"
        />
        <BaseInput
          id="new-pw"
          v-model="newPassword"
          label="新口令"
          type="password"
          autocomplete="new-password"
          hint="改完之后这个账户的其它会话会立即失效"
        />
        <BaseButton type="submit" :disabled="busy">{{ busy ? '提交中…' : '修改并继续' }}</BaseButton>
      </form>
      <p v-if="error" class="error">{{ error }}</p>
    </BaseCard>

    <!-- 正常控制台 -->
    <template v-else-if="session.state === 'ready'">
      <nav class="nav">
        <RouterLink v-for="t in tabs" :key="t.key" :to="t.route" class="nav__item">
          {{ t.label }}
        </RouterLink>
      </nav>
      <main class="main">
        <RouterView />
      </main>
    </template>

    <p v-else class="muted">正在检查会话…</p>

    <ToastHost />
  </div>
</template>

<style scoped>
/* 布局用 tokens.js 里的间距与颜色；这里只有三处组件表达不了的布局。 */
.shell { max-width: 1120px; margin: 0 auto; padding: var(--sp-5) var(--sp-4) var(--sp-6); }

.topbar {
  display: flex;
  align-items: center;
  gap: var(--sp-3);
  padding-bottom: var(--sp-3);
  border-bottom: 1px solid var(--border);
}
.brand { font-size: var(--fs-lg); }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin-top: var(--sp-3); }

.narrow { max-width: 420px; }
.form { display: flex; flex-direction: column; gap: var(--sp-3); align-items: stretch; }
.form > :last-child { align-self: flex-start; }

.nav { display: flex; flex-wrap: wrap; gap: var(--sp-1); margin: var(--sp-4) 0; }
.nav__item {
  padding: 5px 12px;
  border-radius: var(--radius-sm);
  color: var(--text-muted);
  text-decoration: none;
  font-size: var(--fs-sm);
  border: 1px solid transparent;
}
.nav__item:hover { background: var(--surface-sunk); color: var(--text); }
.nav__item.router-link-active {
  background: var(--accent-tint);
  border-color: var(--border);
  color: var(--accent-text);
  font-weight: 500;
}
</style>
