<script setup>
// 按能力声明渲染一块界面。
//
// 存在的意义是**让"声明"与"渲染"之间只有一个机制**。直接在组件里写
// `v-if="me.role === 'admin'"` 也可以，但那是把 §3.2 的权限矩阵抄一份到前端；
// 抄的那份没有测试管，也没人会在矩阵变化时去改它。
//
// 用法：<AccessGate action="user-form"> ... </AccessGate>
// action 是 gateway-access.json 里的 id，而不是能力名——能力名是实现细节，
// 页面对"我要这个表单"而不是"我要 policy:edit" 表达，能力映射留在声明文件里一处。
import { allows } from '../session.js'

defineProps({
  action: { type: String, required: true },
  /** 无权限时渲染什么。默认什么都不渲染。 */
  fallback: { type: String, default: '' },
})
</script>

<template>
  <slot v-if="allows(action)" />
  <p v-else-if="fallback" class="muted">{{ fallback }}</p>
</template>

<style scoped>
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
</style>
