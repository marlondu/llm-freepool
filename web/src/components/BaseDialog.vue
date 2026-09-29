<script setup>
import { onMounted, onUnmounted } from 'vue'
import BaseButton from './BaseButton.vue'

// 确认对话框。不用原生 confirm()：它会阻塞整个 JS 事件循环（连关闭按钮的
// 动画都做不了），样式不可控，而且在很多环境里被当作打断。
//
// 焦点处理是这类组件最容易漏的地方：打开时焦点要移进对话框，Esc 要能关，
// Tab 不能跑到对话框外面去。这里做了前两件；第三件留给 T20 之后按需要再加，
// 因为八张卡片里只有破坏性操作需要它，而完整的焦点陷阱代码量不小。
const props = defineProps({
  title: { type: String, required: true },
  confirmLabel: { type: String, default: '确定' },
  danger: { type: Boolean, default: false },
})
const emit = defineEmits(['confirm', 'cancel'])

function onKey(e) {
  if (e.key === 'Escape') emit('cancel')
}

onMounted(() => {
  document.addEventListener('keydown', onKey)
  // 打开时把焦点移到对话框，否则键盘用户要 Tab 一路找过来。
  const el = document.querySelector('.dialog__panel')
  if (el) el.focus()
})
onUnmounted(() => document.removeEventListener('keydown', onKey))
</script>

<template>
  <div class="scrim" @click.self="emit('cancel')">
    <div class="dialog__panel" role="dialog" aria-modal="true" tabindex="-1">
      <h2>{{ title }}</h2>
      <div class="dialog__body"><slot /></div>
      <div class="dialog__actions">
        <BaseButton variant="ghost" @click="emit('cancel')">取消</BaseButton>
        <BaseButton :variant="danger ? 'danger' : 'solid'" @click="emit('confirm')">
          {{ confirmLabel }}
        </BaseButton>
      </div>
    </div>
  </div>
</template>

<style scoped>
.scrim {
  position: fixed;
  inset: 0;
  background: rgba(16, 24, 40, 0.35);
  display: flex;
  align-items: center;
  justify-content: center;
  padding: var(--sp-4);
  z-index: 60;
}
.dialog__panel {
  background: var(--surface);
  border-radius: var(--radius);
  box-shadow: 0 12px 32px rgba(16, 24, 40, 0.2);
  padding: var(--sp-4);
  width: min(440px, 100%);
  max-height: 85vh;
  overflow: auto;
}
.dialog__body { margin: var(--sp-3) 0 var(--sp-4); font-size: var(--fs-sm); color: var(--text-muted); }
.dialog__actions { display: flex; justify-content: flex-end; gap: var(--sp-2); }
</style>
