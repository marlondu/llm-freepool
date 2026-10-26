<script setup>
// 表格。刻意不做的三件事：
//
// 1. 不做斑马纹。两套背景色在密集数字表格里制造出莫尔纹，扫读反而更难。
// 2. 不排序。排序是一个交互决策（点了会重排、要点两次、什么时候恢复原序），
//    放进基础组件意味着每个页面都要重新想一遍，先留给 T23 的模型池页。
// 3. 不用虚拟滚动。控制台的表最大几百行；引入它换来的是"前 50 行之外的行在数据到齐前
//    是空的"，而数据本来就是一次性到的。
defineProps({
  columns: { type: Array, required: true },  // [{ key, label, align?, width? }]
  rows:    { type: Array, default: () => [] },
  empty:   { type: String, default: '（空）' },
  // 行的稳定标识。Vue 的 keyed diff 靠它，缺了会导致整表重渲染。
  rowKey:  { type: String, default: '' },
})
</script>

<template>
  <div class="table-wrap">
    <table class="table">
      <thead>
        <tr>
          <th
            v-for="c in columns"
            :key="c.key"
            :style="c.width ? { width: c.width } : null"
            :class="c.align ? `is-${c.align}` : null"
          >{{ c.label }}</th>
        </tr>
      </thead>
      <tbody>
        <tr v-for="(r, i) in rows" :key="rowKey ? r[rowKey] : i">
          <td v-for="c in columns" :key="c.key" :class="c.align ? `is-${c.align}` : null">
            <!-- 单元格内容可以是 HTML（比如徽标），所以这里用 v-html。
                 调用方必须自己转义 —— 这个取舍记在 BaseTable 的 doc 里，
                 不用组件层的"默认安全"来假装问题不存在。 -->
            <span v-if="c.html" v-html="r[c.key]"></span>
            <template v-else>{{ r[c.key] }}</template>
          </td>
        </tr>
      </tbody>
    </table>
    <p v-if="!rows.length" class="table__empty">{{ empty }}</p>
  </div>
</template>

<style scoped>
/* 横向滚动放在包裹层而不是表格上：窄屏时表格保持自己的列宽，由包裹层滚动，
   页面本身不出现横向滚动条（那会让整个页面的左右边界都在动）。 */
.table-wrap { overflow-x: auto; border: 1px solid var(--border); border-radius: var(--radius); background: var(--surface); }
.table { width: 100%; border-collapse: collapse; font-size: var(--fs-sm); }
.table th {
  text-align: left;
  font-weight: 500;
  color: var(--text-muted);
  background: var(--surface-sunk);
  padding: var(--sp-2) var(--sp-3);
  white-space: nowrap;
  border-bottom: 1px solid var(--border);
}
.table td { padding: var(--sp-2) var(--sp-3); border-bottom: 1px solid var(--border); vertical-align: top; }
.table tbody tr:last-child td { border-bottom: none; }
.table tbody tr:hover td { background: var(--surface-sunk); }
.table .is-right { text-align: right; font-variant-numeric: tabular-nums; }
.table .is-center { text-align: center; }
.table__empty { padding: var(--sp-4); color: var(--text-muted); text-align: center; }
</style>
