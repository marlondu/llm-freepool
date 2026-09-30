// 应用外壳：三种互斥的视图状态。
//
// 未登录只见登录卡、必须改密时只剩改密卡、正常才是控制台本身（FR-14.3 / FR-14.12）。
// 用**整块替换**而不是弹窗，是因为一个还没选过自己口令的账户不该被递上策略编辑器。
//
// 样式是临时的：T20 换成设计系统。这里只保证不塌、能看清。

<script setup>
import { onMounted, ref, computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  session, can, visibleTabs, loadSession, login, logout, changePassword,
  startSessionPoll, stopSessionPoll, noteApiError,
} from './session.js'
import { setUnauthenticatedHandler } from './api.js'
import { stop as stopTicker } from './ticker.js'
import BaseButton from './components/BaseButton.vue'
import BaseInput from './components/BaseInput.vue'
import BaseCard from './components/BaseCard.vue'
import ToastHost from './components/ToastHost.vue'
import ConfirmHost from './ConfirmHost.vue'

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

// 页面标题由外壳给，不由各页自己写。理由有二：一是八张卡各写一个同名标题，标题与导航
// 高亮项在视觉上重复了一遍；二是标题文字已经写在 gateway-access.json 里了，再抄一遍
// 就是第二份，改标签名的人不会记得回来改这里。
const currentTab = computed(() => tabs.value.find((t) => t.route === route.path) || null)

// 未登录 / 待改密 / 还在查会话：这三种状态下屏幕上只有一张卡（或者一行字），
// 没有导航也没有内容。它们用居中布局，而不是和应用一样的左对齐顶对齐——
// 登录页只有一张卡却贴在左上角，看起来像内容没加载出来。
const isAuthView = computed(() => session.state !== 'ready')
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
    if (state !== 'ready') {
      // 离开就绪态（登出、被停用、被要求改密）就停掉轮询：未登录时再打 /session
      // 只会多出一串 401，而那是浏览器控制台里唯一一条"报错"。
      stopSessionPoll()
      return
    }
    startSessionPoll()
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
    if (noteApiError(err)) return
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
    if (noteApiError(err)) return
    error.value = err.message
  } finally {
    busy.value = false
  }
}

async function onLogout() {
  stopSessionPoll()
  await logout()
  password.value = ''
  token.value = ''
}

onMounted(loadSession)
</script>

<template>
  <div class="shell" :class="{ 'shell--auth': isAuthView }">
    <header v-if="session.state === 'ready'" class="topbar">
      <strong class="brand">llm-api-gateway</strong>
      <!-- 身份与退出归成一组、靠右。分组而不是给身份加 margin-left:auto：
           前者是"这两件事都属于右上角"这个结构，后者是一个只对当前这三个子元素成立的
           推挤技巧——加第四个子元素（比如语言切换）时它会落到左边，而没人会想到
           问题出在那个 margin 上。 -->
      <div class="topbar__right">
        <span class="muted">{{ identity }}</span>
        <BaseButton variant="ghost" size="sm" @click="onLogout">退出</BaseButton>
      </div>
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
      <nav class="nav" aria-label="主导航">
        <RouterLink v-for="t in tabs" :key="t.key" :to="t.route" class="nav__item">
          {{ t.label }}
        </RouterLink>
      </nav>
      <main class="main">
        <h1 v-if="currentTab" class="page-title">{{ currentTab.label }}</h1>
        <RouterView />
      </main>
    </template>

    <p v-else class="muted">正在检查会话…</p>

    <ToastHost />
    <ConfirmHost />
  </div>
</template>

<style scoped>
/* 布局用 tokens.js 里的间距与颜色；这里只有三处组件表达不了的布局。 */
.shell { max-width: 1120px; margin: 0 auto; padding: var(--sp-5) var(--sp-4) var(--sp-6); }

/* 登录 / 改密 / 加载中：整屏只有一张卡，所以整屏居中。
   min-height 用 100vh 而不是 100dvh：后者在移动端浏览器上会因为地址栏收放而让内容
   上下跳动，而这里没有需要滚动的长内容，不值得为它换来一次跳动。 */
.shell--auth {
  min-height: 100vh;
  display: flex;
  flex-direction: column;
  justify-content: center;
  align-items: center;
  /* 卡片在窄屏要贴边，居中的同时不能压到屏幕两边。 */
  padding: var(--sp-4);
  /* 光学居中：内容略微上移，而不是恰好落在几何中心。
     人判断"居中"用的是视觉重心，而一张有标题和两个输入框的卡片，真正的视觉重心在
     几何中心偏上一点——正好压在线上会显得偏低。做法是给容器加下内边距：flex 的
     justify-content: center 把内容放在"内容框"的中心，而内容框被下内边距抬高了一截。
     14vh 是试出来的，再多就明显偏上、失去"居中"的意思。 */
  padding-bottom: 14vh;
}
/* 卡片自带 margin-bottom（列表页里它用来分隔相邻卡片），而 margin 不参与 flex
   居中的计算——盒子带着 16px 下边距，整屏只有一张卡时它就比几何中心低 8px。
   肉眼能看出来，所以登录态单独取消它。子组件的根元素会带上父作用域，这条选择器
   不需要 :deep()。 */
.shell--auth .narrow { margin-bottom: 0; }

.topbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  /* 品牌与右侧那组之间的最小间隔。窄屏时身份那一长串（"以 admin token 登录（无账户身份）"）
     会换行，这时靠这个 gap 保持呼吸感，而不是让它贴着品牌。 */
  gap: var(--sp-3);
  padding-bottom: var(--sp-3);
  border-bottom: 1px solid var(--border);
}
/* 窄屏上这一组自己换行，而不是把品牌挤到只剩一个字。 */
.topbar__right {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  flex-wrap: wrap;
  gap: var(--sp-3);
  min-width: 0;
}
.brand { font-size: var(--fs-lg); flex: none; }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin-top: var(--sp-3); }

.narrow { width: 100%; max-width: 420px; }
.form { display: flex; flex-direction: column; gap: var(--sp-3); align-items: stretch; }
.form > :last-child { align-self: flex-start; }

/* 页面标题。给路由守卫的落点一个落点：手输一个不存在或无权的地址时，标题为空而内容区
   也是空的，那与"加载中"和"坏了"三者在视觉上分不开。守卫会把无权路由弹走，所以这里
   为空只可能是加载中，不需要额外的提示。 */
.page-title { margin: 0 0 var(--sp-4); font-size: var(--fs-xl); }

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
