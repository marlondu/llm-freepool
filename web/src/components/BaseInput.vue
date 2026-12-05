<script setup>
import { computed, useAttrs, useId } from 'vue'

// 原生 input 的薄封装：只做尺寸与错误态的样式，语义（label、type、autocomplete）
// 一律透传。封装原生控件时最容易犯的错是为了"统一"而重写它的行为，结果丢掉
// 浏览器的密码管理器、自动填充和无障碍语义。
const props = defineProps({
  modelValue: { type: [String, Number], default: '' },
  label:    { type: String, default: '' },
  type:     { type: String, default: 'text' },
  error:    { type: String, default: '' },
  hint:     { type: String, default: '' },
  disabled: { type: Boolean, default: false },
  monospace:{ type: Boolean, default: false },
  // Declared rather than left to fall through so the control always gets one, and
  // only the control: a fallthrough id would also land on the wrapping <label> and
  // duplicate it. Without an id Chrome's Issues panel reports every field as
  // anonymous, which is one of the silent-but-noisy findings T28 flags.
  id:       { type: String, default: '' },
})
const emit = defineEmits(['update:modelValue'])
defineOptions({ inheritAttrs: false })
const attrs = useAttrs()

// Callers may supply an id when they need to point at the field from elsewhere;
// otherwise a stable generated one keeps the control named and the error span
// referenceable. useId() is per app instance, so two dialogs do not collide.
const autoId = useId()
const id = computed(() => props.id || autoId)
</script>

<template>
  <label class="field" :class="{ 'is-disabled': disabled }">
    <span v-if="label" class="field__label">{{ label }}</span>
    <input
      v-bind="attrs"
      :id="id"
      :type="type"
      :value="modelValue"
      :disabled="disabled"
      :aria-invalid="error ? 'true' : undefined"
      :aria-describedby="error ? `${id}-err` : undefined"
      class="field__input"
      :class="{ 'is-error': error, 'is-mono': monospace }"
      @input="emit('update:modelValue', $event.target.value)"
    />
    <span v-if="error" :id="`${id}-err`" class="field__error">{{ error }}</span>
    <span v-else-if="hint" class="field__hint">{{ hint }}</span>
  </label>
</template>

<style scoped>
.field { display: flex; flex-direction: column; gap: var(--sp-1); }
.field.is-disabled { opacity: 0.6; }
.field__label { font-size: var(--fs-xs); color: var(--text-muted); }
.field__input {
  width: 100%;
  padding: 7px 10px;
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm);
  background: var(--surface);
  color: var(--text);
  font: inherit;
  font-size: var(--fs-sm);
}
.field__input::placeholder { color: var(--text-faint); }
.field__input.is-error { border-color: var(--danger); }
.field__input.is-mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
.field__error { font-size: var(--fs-xs); color: var(--danger); }
.field__hint  { font-size: var(--fs-xs); color: var(--text-muted); }
</style>
