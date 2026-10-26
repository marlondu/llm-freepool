<script setup>
// confirmDialog 的渲染方。全应用只挂一个（App.vue 里），所以同一时刻最多一个对话框。
import { confirmState, answerConfirm } from './confirm.js'
import BaseDialog from './components/BaseDialog.vue'
</script>

<template>
  <BaseDialog
    v-if="confirmState"
    :title="confirmState.title"
    :confirm-label="confirmState.confirmText"
    :danger="confirmState.danger"
    @confirm="answerConfirm(true)"
    @cancel="answerConfirm(false)"
  >
    <p v-if="confirmState.body" class="body">{{ confirmState.body }}</p>
    <slot />
  </BaseDialog>
</template>

<style scoped>
.body { margin: 0; }
</style>
