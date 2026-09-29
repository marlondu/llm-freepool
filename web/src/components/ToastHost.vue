<script setup>
import { toasts, dismiss } from '../toast.js'
</script>

<template>
  <!-- aria-live 让屏幕阅读器念出新提示。这是"无障碍"里最便宜也最常被漏掉的一项：
       视觉上"弹了个东西"，对读屏用户是完全静默的。 -->
  <div class="toasts" role="status" aria-live="polite">
    <div
      v-for="t in toasts.items"
      :key="t.id"
      class="toast"
      :class="`toast--${t.tone}`"
    >
      <span class="toast__msg">{{ t.message }}</span>
      <button class="toast__x" aria-label="关闭提示" @click="dismiss(t.id)">×</button>
    </div>
  </div>
</template>

<style scoped>
.toasts {
  position: fixed;
  right: var(--sp-4);
  bottom: var(--sp-4);
  display: flex;
  flex-direction: column;
  gap: var(--sp-2);
  max-width: min(520px, calc(100vw - 32px));
  z-index: 50;
}
.toast {
  display: flex;
  align-items: flex-start;
  gap: var(--sp-2);
  padding: var(--sp-2) var(--sp-3);
  background: var(--surface);
  border: 1px solid var(--border);
  border-left-width: 3px;
  border-radius: var(--radius-sm);
  box-shadow: 0 4px 12px rgba(16, 24, 40, 0.12);
  font-size: var(--fs-sm);
}
.toast--neutral { border-left-color: var(--border-strong); }
.toast--success { border-left-color: var(--success); }
.toast--accent  { border-left-color: var(--accent); }
.toast--danger  { border-left-color: var(--danger); }
.toast__msg { flex: 1; word-break: break-word; }
.toast__x {
  border: none;
  background: none;
  color: var(--text-faint);
  font-size: 16px;
  line-height: 1;
  cursor: pointer;
  padding: 0 2px;
}
.toast__x:hover { color: var(--text); }
</style>
