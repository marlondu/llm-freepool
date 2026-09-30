<script setup>
// 组件总览。
//
// 它存在的理由是 T20 的验收本身：设计系统如果只能通过"等所有页面做完"来评审，
// 那么在 T20~T26 之间它就没有任何可看的东西，改一个间距也没有对照物。
//
// 它是**静态**的：不调任何 API、不读任何状态，因此不声明能力也仍然安全——
// 但它仍然在 gateway-access.json 的 pages 里声明，理由写在那边：任何路由都该在
// 声明文件里出现，"它没碰数据所以不用管"是那种一开始说得通、后来被人照抄的例外。

import { ref } from 'vue'
import BaseButton from '../components/BaseButton.vue'
import BaseInput from '../components/BaseInput.vue'
import BaseSelect from '../components/BaseSelect.vue'
import BaseTable from '../components/BaseTable.vue'
import BaseCard from '../components/BaseCard.vue'
import BaseBadge from '../components/BaseBadge.vue'
import BaseDialog from '../components/BaseDialog.vue'
import AccessGate from '../components/AccessGate.vue'
import { toast } from '../toast.js'

const text = ref('')
const pw = ref('')
const choice = ref('a')
const confirmOpen = ref(false)

const columns = [
  { key: 'model', label: '模型' },
  { key: 'source', label: '源' },
  { key: 'state', label: '状态', html: true },
  { key: 'calls', label: '调用', align: 'right' },
  { key: 'p50', label: 'p50', align: 'right' },
]
const rows = [
  { id: 1, model: 'vendor/model-a:free', source: 'openrouter', state: '<span class="badge badge--success">available</span>', calls: 128, p50: '940ms' },
  { id: 2, model: 'vendor/model-b:free', source: 'openrouter', state: '<span class="badge badge--warning">degraded</span>', calls: 12, p50: '3100ms' },
  { id: 3, model: 'vendor/model-c:free', source: 'modelscope', state: '<span class="badge badge--danger">quarantined</span>', calls: 0, p50: '-' },
]
</script>

<template>
  <div>
    <BaseCard title="组件总览" desc="设计系统的全部可见形态都在这一页。改 tokens.js 后刷这个页面即可对照。">
      <p class="muted">
        这一页不调任何 API，因此它证明的只是视觉一致性；功能验收在各页面自己的任务里做。
      </p>
    </BaseCard>

    <BaseCard title="按钮" desc="solid / ghost / danger × sm / md">
      <div class="row">
        <BaseButton>主要操作</BaseButton>
        <BaseButton variant="ghost">次要</BaseButton>
        <BaseButton variant="danger">删除</BaseButton>
        <BaseButton size="sm">小号</BaseButton>
        <BaseButton variant="ghost" size="sm">小号次要</BaseButton>
        <BaseButton :disabled="true">不可用</BaseButton>
        <BaseButton active>分段控件当前项</BaseButton>
      </div>
    </BaseCard>

    <BaseCard title="输入" desc="用 form-grid 而不是 flex-end 对齐：带 hint / error 的字段高度不同，flex 会让基线错开">
      <div class="form-grid">
        <BaseInput v-model="text" label="文本" placeholder="占位符" />
        <BaseInput v-model="pw" label="口令" type="password" hint="辅助说明" />
        <BaseInput label="错误态" value="不可用的值" error="这一项为什么不能用" />
        <BaseInput label="等宽" value="key_069196a31aa8" monospace />
        <BaseSelect
          v-model="choice"
          label="下拉"
          :options="[
            { value: 'a', label: '选项 A' },
            { value: 'b', label: '选项 B' },
            { value: 'c', label: '选项 C（不可选）', disabled: true },
          ]"
        />
      </div>
    </BaseCard>

    <BaseCard title="状态徽标" desc="取代原来的 emoji 图标：浅色底上对比度可控，跨机器字形一致">
      <div class="row">
        <BaseBadge label="available" tone="success" />
        <BaseBadge label="degraded" tone="warning" />
        <BaseBadge label="quarantined" tone="danger" />
        <BaseBadge label="candidate" tone="accent" />
        <BaseBadge label="manual" tone="info" />
        <BaseBadge label="disabled" tone="neutral" />
      </div>
    </BaseCard>

    <BaseCard title="表格" desc="无斑马纹、轻分隔线、行悬停；窄屏时表格在卡内横向滚动" flush>
      <BaseTable :columns="columns" :rows="rows" row-key="id" empty="（没有条目）" />
    </BaseCard>

    <BaseCard title="提示">
      <div class="row">
        <BaseButton @click="toast('这是一条普通提示')">普通提示</BaseButton>
        <BaseButton @click="toast('操作成功', { tone: 'success' })">成功</BaseButton>
        <BaseButton variant="danger" @click="toast('操作失败：目标仍在使用中，key_069196a3', { tone: 'danger', sticky: true })">
          失败（不会自动消失）
        </BaseButton>
        <BaseButton variant="ghost" @click="confirmOpen = true">确认对话框</BaseButton>
      </div>
    </BaseCard>

    <BaseCard title="能力门" desc="AccessGate 按 gateway-access.json 里的声明决定是否渲染，不看角色名">
      <p class="muted">
        下面这一块要求 <code>users:manage</code>（仅管理员）。用一个普通账户登录后刷新本页，
        它会消失——而服务端在 T10 起就会拒绝该账户的对应请求。两边一致才是这套机制的目的。
      </p>
      <div class="row">
        <AccessGate action="user-form">
          <BaseButton variant="solid">只有管理员看得到这个按钮</BaseButton>
        </AccessGate>
        <AccessGate action="key-form">
          <BaseButton variant="ghost">两个角色都看得到（矩阵明文给了这个能力）</BaseButton>
        </AccessGate>
        <AccessGate action="source-form" fallback="（你不能编辑源，所以这里只有一句话）">
          <BaseButton variant="danger">只有管理员看得到删除源</BaseButton>
        </AccessGate>
      </div>
    </BaseCard>

    <BaseCard title="排版">
      <h1>页面标题 20px</h1>
      <h2>区块标题 16px</h2>
      <p>正文 14px。控制台的段落都很短，长文本主要出现在表格与提示里。</p>
      <p class="muted">辅助说明 13px，用于列头与提示。</p>
      <p class="faint">最弱 12px，用于占位符与单位。</p>
      <p class="mono">key_069196a31aa811c568dccc1c55efdeca844978f6f13f3462</p>
    </BaseCard>

    <BaseDialog
      v-if="confirmOpen"
      title="删除这个密钥？"
      confirm-label="删除"
      danger
      @confirm="confirmOpen = false; toast('已删除', { tone: 'success' })"
      @cancel="confirmOpen = false"
    >
      用它的客户端会立即失效，此操作不可撤销。Esc 也可以关闭。
    </BaseDialog>
  </div>
</template>

<style scoped>
/* 徽标类名在 BaseBadge 的 scoped 样式里，总览页用 v-html 渲染它们，
   拿不到那个 scope 属性，所以这里的表格单元格里用的是全局类名副本。
   这是一个真实的重复：把 BaseBadge 的样式提成全局的才是正解，但那是设计系统
   定稿时的事，当前只在总览页里手写一份并注明来源。 */
.badge {
  display: inline-block; padding: 1px var(--sp-2); border-radius: 999px;
  font-size: var(--fs-xs); line-height: 1.6; border: 1px solid transparent;
}
.badge--success { background: var(--success-tint); color: var(--success); }
.badge--warning { background: var(--warning-tint); color: var(--warning); }
.badge--danger  { background: var(--danger-tint);  color: var(--danger); }

/* 这里只剩排版示例需要的语义类；间距与布局都走 tokens.js 的全局工具。 */
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.faint { color: var(--text-faint); font-size: var(--fs-xs); }
</style>
