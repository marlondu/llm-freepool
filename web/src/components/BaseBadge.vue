<script setup>
// 状态徽标。取代原来界面里的 ✅ / ⛔ / 📌 emoji —— emoji 在浅色底上对比度不可控，
// 而且在不同平台上是不同的字形，跨机器看同一份状态会得到不同的印象。
defineProps({
  tone:  { type: String, default: 'neutral' }, // neutral|accent|success|warning|danger|info
  label: { type: String, required: true },
})
</script>

<template>
  <span class="badge" :class="`badge--${tone}`">{{ label }}</span>
</template>

<!-- 样式在 tokens.js 里且是全局的：表格单元格里同一个徽标是 v-html 注入的，
     scoped 样式到不了那里（那个 bug 真发生过）。 -->
