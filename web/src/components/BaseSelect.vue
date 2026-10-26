<script setup>
const props = defineProps({
  // multiple 时 modelValue 是**数组**。两种形状都放进来而不是分两个组件：
  // 差异只在取值那一步，而"多选返回什么形状"是最容易写错的地方——写错的表现是
  // 界面能选、存下去的是一个字符串。
  modelValue: { type: [String, Number, Array], default: '' },
  label: { type: String, default: '' },
  options: { type: Array, required: true },   // [{ value, label, disabled? }]
  disabled: { type: Boolean, default: false },
  multiple: { type: Boolean, default: false },
})
const emit = defineEmits(['update:modelValue'])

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
      class="field__select"
      :value="modelValue"
      :disabled="disabled"
      :multiple="multiple"
      @change="onChange"
    >
      <option v-for="o in options" :key="o.value" :value="o.value" :disabled="o.disabled">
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
