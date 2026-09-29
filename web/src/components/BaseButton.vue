<script setup>
// 三种外观 × 两种语义。克制是有意的：变体一多，每个页面的按钮就会长得不一样，
// 而"哪个按钮是危险操作"必须一眼可辨。
defineProps({
  variant: { type: String, default: 'solid' },  // solid | ghost | danger
  size:    { type: String, default: 'md' },     // sm | md
  type:    { type: String, default: 'button' },// button | submit
  disabled: { type: Boolean, default: false },
  active:  { type: Boolean, default: false },  // 用于分段控件的当前项
  block:   { type: Boolean, default: false },
})
</script>

<template>
  <button
    :type="type"
    :class="['btn', `btn--${variant}`, `btn--${size}`, { 'is-active': active, 'is-block': block }]"
    :disabled="disabled"
  >
    <slot />
  </button>
</template>

<style scoped>
.btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: var(--sp-2);
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm);
  background: var(--surface);
  color: var(--text);
  font-size: var(--fs-sm);
  line-height: 1.2;
  padding: 7px 14px;
  cursor: pointer;
  white-space: nowrap;
  transition: background-color 0.12s ease, border-color 0.12s ease;
}
.btn:hover:not(:disabled) { background: var(--surface-sunk); }
.btn--sm { padding: 4px 10px; font-size: var(--fs-xs); }
.btn.is-block { width: 100%; }
.btn:disabled { opacity: 0.5; cursor: not-allowed; }

.btn--solid {
  background: var(--accent);
  border-color: var(--accent);
  color: #fff;
}
.btn--solid:hover:not(:disabled) { background: var(--accent-hover); border-color: var(--accent-hover); }

.btn--ghost { background: transparent; }

/* danger 不只用红色：边框也要红，否则一排 ghost 按钮里它就找不到了。 */
.btn--danger {
  color: var(--danger);
  border-color: #f0c2be;
  background: var(--surface);
}
.btn--danger:hover:not(:disabled) { background: var(--danger-tint); }

.btn.is-active {
  background: var(--accent-tint);
  border-color: var(--accent);
  color: var(--accent-text);
}
</style>
