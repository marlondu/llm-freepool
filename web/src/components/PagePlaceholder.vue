// 未实现页面的占位。
//
// M9 分批交付，每页在自己的任务里替换这个组件（T20~T26）。占位组件存在的意义是
// **让构建始终是绿的**：一批做完就能上线，而不是攒到最后一次性替换所有页面。
//
// 它也顺手说明了为什么导航的可见性在 App.vue 里按能力过滤而不在路由表里：一个被
// 能力门藏起来的标签页不该有路由记录，否则"界面看不到但直接输 URL 能进"会成为一种
// 半吊子的权限——真正的强制在服务端，但控制台不该给出可发现的入口。

<script setup>
import BaseCard from './BaseCard.vue'

defineProps({
  title: { type: String, required: true },
  planned: { type: String, required: true },
})
</script>

<template>
  <BaseCard :title="title">
    <p class="muted">
      本页在 M9 的 {{ planned }} 里实现。当前批次只交付骨架与设计系统。
    </p>
  </BaseCard>
</template>

<style scoped>
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
</style>
