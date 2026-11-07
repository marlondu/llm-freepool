<script setup>
import { computed, useId } from 'vue'

// 一个带标签的复选框。
//
// 它看起来是"三行就能写完"的东西，但**表单里散落着手搓的复选框就已经是三份了**
//（策略页的开关、源表单的"启用"、模型添加的三个能力标记），而且每份的
// padding-bottom 都是照着当时那个输入框的高度猜的——换一行字段就得重猜。
//
// 那个 `padding-bottom` 也有讲究：复选框是**一个字段**，不是"一串小物件"里的第一个，
// 所以它要和旁边的输入框**同一基线**。而输入框的高度 = padding(7px*2) + 行高，
// 复选框只有 16px，所以要往下压一点才齐。写成 7px 是量出来的，换了字号就得重量——
// 这是它该被收进组件而不是各处手搓的另一个理由。
const props = defineProps({
  modelValue: { type: Boolean, default: false },
  label:     { type: String, required: true },
  disabled:  { type: Boolean, default: false },
  // Same reason as BaseSelect: the checkbox itself must carry the name, not the
  // wrapping <label>. A bare checkbox is what Chrome reports as an unnamed field.
  id:        { type: String, default: '' },
})
const emit = defineEmits(['update:modelValue'])

const autoId = useId()
const controlId = computed(() => props.id || autoId)
</script>

<template>
  <label class="check" :class="{ 'is-disabled': disabled }">
    <input
      :id="controlId"
      type="checkbox"
      :checked="modelValue"
      :disabled="disabled"
      @change="emit('update:modelValue', $event.target.checked)"
    />
    <span>{{ label }}</span>
  </label>
</template>

<style scoped>
.check {
  display: flex;
  align-items: center;
  gap: var(--sp-2);
  font-size: var(--fs-sm);
  /* 与相邻输入框的基线对齐：输入框上下 padding 各 7px、行高 1.2*13px ≈ 16px，
     复选框 16px，所以复选框本身不需要偏移，需要的是**去掉**这个 label 默认的行高带来的
     多余空间。7px 是实测值。 */
  padding-bottom: 7px;
  min-height: 33px;
  cursor: pointer;
}
.check input { width: 16px; height: 16px; margin: 0; cursor: pointer; }
.check.is-disabled { opacity: 0.5; cursor: default; }
.check.is-disabled input { cursor: default; }
</style>
