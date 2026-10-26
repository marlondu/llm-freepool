<script setup>
defineProps({
  title: { type: String, default: '' },
  desc:  { type: String, default: '' },
  // flush 去掉内边距，给表格用 —— 表格自带边框和背景，再套一层内边距会显得多两层框。
  flush: { type: Boolean, default: false },
})
</script>

<template>
  <section class="card" :class="{ 'is-flush': flush }">
    <header v-if="title || $slots.actions" class="card__head">
      <div>
        <h2 v-if="title">{{ title }}</h2>
        <p v-if="desc" class="card__desc">{{ desc }}</p>
      </div>
      <div v-if="$slots.actions" class="card__actions"><slot name="actions" /></div>
    </header>
    <slot />
  </section>
</template>

<style scoped>
.card {
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: var(--shadow);
  padding: var(--sp-4);
  margin-bottom: var(--sp-4);
}
.card.is-flush { padding: 0; }
.card.is-flush .card__head { padding: var(--sp-4) var(--sp-4) 0; }
.card__head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--sp-3);
  margin-bottom: var(--sp-3);
}
.card.is-flush .card__head { margin-bottom: var(--sp-3); }
.card__desc { font-size: var(--fs-xs); color: var(--text-muted); margin-top: var(--sp-1); }
.card__actions { display: flex; gap: var(--sp-2); flex-shrink: 0; }
</style>
