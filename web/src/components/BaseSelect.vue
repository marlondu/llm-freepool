<script setup>
import { computed, useId } from 'vue'

const props = defineProps({
  // multiple 时 modelValue 是**数组**。两种形状都放进来而不是分两个组件：
  // 差异只在取值那一步，而"多选返回什么形状"是最容易写错的地方——写错的表现是
  // 界面能选、存下去的是一个字符串。
  modelValue: { type: [String, Number, Array], default: '' },
  label: { type: String, default: '' },
  options: { type: Array, required: true },   // [{ value, label, disabled? }]
  disabled: { type: Boolean, default: false },
  multiple: { type: Boolean, default: false },
  // Declared so the <select> gets it rather than the wrapping <label>: a control
  // with no id or name is reported by Chrome's Issues panel, and "the field has no
  // name" is exactly the kind of finding that hides a real one.
  id: { type: String, default: '' },
})
// Callers that need a stable hook pass one; otherwise generate. The label wraps the
// select, so the accessible name does not depend on this id.
const autoId = useId()
const controlId = computed(() => props.id || autoId)
const emit = defineEmits(['update:modelValue'])

// 选中项由每个 <option> 的 selected 决定，而不是把数组绑到 <select> 的 value 上。
//
// Vue 对 `:value` 的处理是 `el.value = value`，而 `<select multiple>` 的 value 是
// 一个**字符串**：数组会被拼成 "a,b"，匹配不到任何 option，于是已保存的多选项一个
// 都不显示。组件看起来正常（选项都在），只是保存过的值不见了；而这里下一次保存
// 用的正是控件里的值——静默把白名单清空。
const selected = computed(() => {
  const v = props.modelValue
  if (Array.isArray(v)) return v.map(String)
  return [String(v)]
})
function isSelected(value) {
  return selected.value.includes(String(value))
}

function onChange(e) {
  if (!props.multiple) { emit('update:modelValue', e.target.value); return }
  // selectedOptions 而不是 e.target.value：后者在多选下只返回**第一项**。
  emit('update:modelValue', Array.from(e.target.selectedOptions).map((o) => o.value))
}
</script>

<template>
  <label class="field">
    <span v-if="label" class="field__label">{{ label }}</span>
    <select
      :id="controlId"
      class="field__select"
      :disabled="disabled"
      :multiple="multiple"
      @change="onChange"
    >
      <option
        v-for="o in options"
        :key="o.value"
        :value="o.value"
        :selected="isSelected(o.value)"
        :disabled="o.disabled"
      >
        {{ o.label }}
      </option>
    </select>
  </label>
</template>

<style scoped>
.field { display: flex; flex-direction: column; gap: var(--sp-1); }
.field__label { font-size: var(--fs-xs); color: var(--text-muted); }
/* 多选时原生 select 的高度与单选不同，所以留足内边距让两行选项不被裁掉。 */
.field__select[multiple] { padding: 5px 10px; }

.field__select {
  padding: 7px 10px;
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm);
  background: var(--surface);
  color: var(--text);
  font: inherit;
  font-size: var(--fs-sm);
}
</style>
