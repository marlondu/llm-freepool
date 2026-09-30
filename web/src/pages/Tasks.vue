<script setup>
import { ref, computed } from 'vue'
import { api } from '../api.js'
import { useResource } from '../useResource.js'
import { toast, toastError } from '../toast.js'
import { allows } from '../session.js'
import BaseCard from '../components/BaseCard.vue'
import BaseTable from '../components/BaseTable.vue'

// 周期任务（作业 + 运行历史，T23）。
//
// 这里是**唯一一个 T23 页面带写操作**的：作业表的"立即运行"。理由是它是"作业"这个概念
// 的组成部分——一张只有名字和间隔、没有"跑一下"按钮的作业表是不完整的，而按钮本身只有
// 一行请求。批量导入那种一整块表单留给 T26。
//
// **门开在按钮上，不在整张表上。** 这一页需要 tasks:read 就看得见作业，而触发运行另外
// 需要 tasks:run。所以没有 tasks:run 的人看到的是一张**没有"操作"列**的表，而不是一张
// 消失的表或一句"你没权限"——他问的问题是"这些作业是什么"，那个问题不需要写权限。
// 声明在 gateway-access.json 的 task-run 里（cap 是 tasks:run），这一页只说"要哪个动作"。

const { data, error, loadedAt, load } = useResource(() => api('/tasks'))

// 正在跑的任务名。必须是 ref 而不是 computed(() => new Set())——后者每次求值都返回
// **新**的 Set，.add() 落在没人引用的临时对象上，按钮的禁用态永远不变。
const running = ref(new Set())

const jobColumns = computed(() => {
  const cols = [
    { key: 'name', label: '任务' },
    { key: 'interval', label: '间隔' },
  ]
  if (allows('task-run')) cols.push({ key: 'run', label: '', html: true })
  return cols
})

function esc(s) {
  return String(s).replace(/[&<>"']/g, (c) => (
    { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c]
  ))
}

const jobRows = computed(() => {
  const jobs = (data.value && data.value.jobs) || []
  return jobs.map((j) => ({
    name: esc(j.name),
    // 间隔是服务端 time.Duration 的字符串（"30m0s" / "10m0s"）。原样显示而不是自己
    // 换算成"每 1800 秒"：这一列要回答的是"服务端认为的周期是多少"，而不是"换算成
    // 统一单位后是多少"。而它跟"下一次运行历史里的时间差"可以对上——那是运维真正
    // 要核对的东西。
    interval: esc(j.interval),
    // 任务名是配置里写的，进 HTML 属性要转义。
    run: allows('task-run')
      ? `<button class="row-btn" data-task="${esc(j.name)}"` +
        `${running.value.has(j.name) ? ' disabled' : ''}>` +
        `${running.value.has(j.name) ? '运行中…' : '立即运行'}</button>`
      : '',
  }))
})

const historyColumns = [
  { key: 'job',    label: '任务' },
  { key: 'start',  label: '开始' },
  { key: 'dur',    label: '耗时', align: 'right' },
  { key: 'result', label: '结果', html: true },
]

// 只留最近 20 条，与旧控制台一致。运行历史是 append-only 的，一天能出上千条，
// 而这一页要回答的问题是"刚才那次跑成了吗"，20 条足够。
const historyRows = computed(() => {
  const h = (data.value && data.value.history) || []
  return h.slice(0, 20).map((x) => ({
    job: esc(x.job),
    start: esc(new Date(x.started_at).toLocaleString()),
    dur: `${(x.duration / 1e6).toFixed(0)}ms`,
    // 服务端把任务失败记成一条带 error 的历史，而不是让它抛错——所以这一列要能同时
    // 表示"成了"和"错在哪"。错误文本进 HTML，要转义。
    result: x.error
      ? `<span class="badge badge--danger">失败</span> <span class="muted-inline">${esc(x.error)}</span>`
      : '<span class="badge badge--success">ok</span>',
  }))
})

// 按钮是 v-html 注入的，所以用**事件委托**而不是给每行加监听器：行是数据，每次心跳
// 都换一批，给数据绑监听器意味着每次刷新都要重建绑定，而漏了重建就是"按钮点了没反应"。
async function onRun(e) {
  const btn = e.target.closest('button[data-task]')
  if (!btn || btn.disabled) return
  const name = btn.dataset.task
  // 新 Set：直接 mutate 旧的不会触发 computed 重算（Vue 的 ref 只侦听顶层替换）。
  running.value = new Set(running.value).add(name)
  try {
    const run = await api('/tasks/run', { method: 'POST', body: { name } })
    // 服务端对任务失败返回 200 带 error 字段，而不是 5xx——所以这里必须看 body，
    // 只看 HTTP 状态会把"任务失败了"显示成"运行完成"。
    // toast 的第二个参数是**选项对象**。旧控制台的 toast(msg, isError) 签名已经
    // 改掉了，这里曾照抄旧写法——而 toast(msg, true) 会把 true 解构成 {tone: undefined,
    // sticky: undefined}，两个默认值双双生效，于是**错误提示显示成普通提示而且 4 秒
    // 就消失**。这类错误不报错、不抛异常，只是界面在说谎。
    if (run.error) toastError(`${name} 失败：${run.error}`)
    else toast(`${name} 运行完成`)
  } catch (err) {
    toastError(err.message)
  } finally {
    const next = new Set(running.value)
    next.delete(name)
    running.value = next
    load()
  }
}
</script>

<template>
  <div class="stack">
    <p v-if="error" class="error">{{ error }}（下方是上一次成功读到的数据）</p>

    <BaseCard title="作业">
      <template #actions>
        <span class="muted">{{ loadedAt ? '更新于 ' + loadedAt.toLocaleTimeString() : '读取中…' }}</span>
      </template>
      <!-- 委托挂在这张表上：只有"作业"表里有按钮，历史表没有。 -->
      <div class="jobs" @click="onRun">
        <BaseTable :columns="jobColumns" :rows="jobRows" row-key="name" empty="（没有周期任务）" />
      </div>
    </BaseCard>

    <BaseCard title="运行历史" flush desc="最近 20 次">
      <BaseTable :columns="historyColumns" :rows="historyRows" empty="（还没有运行记录）" />
    </BaseCard>
  </div>
</template>

<style scoped>
.jobs :deep(.table-wrap) { border: none; }
.muted { color: var(--text-muted); font-size: var(--fs-sm); }
.error { color: var(--danger); font-size: var(--fs-sm); margin: 0; }
</style>
