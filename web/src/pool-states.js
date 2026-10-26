// 池状态的展示元数据。总览页与模型池页都用它。
//
// 抽出来是因为这两页对同一个东西有**两种不同的需求**，而它们各自写一份必然漂移：
//
// - 总览页要五张卡，顺序与配色是**排查顺序**（可用的排最前，候选排最后），
//   因为总览是一眼扫过去的东西，位置要稳定。
// - 模型池页要一个下拉框，顺序与状态机的字母序一致（用户在筛选框里找的是"隔离是哪个"）。
//
// 至于顺序为什么不同：总览是"看"，筛选是"找"。看的时候要按严重程度排，找的时候
// 按名字排。这不是不一致，是两种用途各自的正确答案——所以只共享**配色**与标签，
// 顺序由各自决定。
//
// state 的取值来自 internal/pool 的五个常量（candidate/available/degraded/
// quarantined/disabled）。新增一个状态时这里会漏，而漏了的后果是那个状态显示成
// neutral 灰——不报错、只是看不出来。要防住得靠 T27 的交叉检查。

export const POOL_TONE = {
  available:   'success',
  degraded:    'warning',
  quarantined: 'danger',
  disabled:    'neutral',
  candidate:   'info',
}

export const POOL_LABEL = {
  available:   '可用',
  degraded:    '退化',
  quarantined: '隔离',
  disabled:    '禁用',
  candidate:   '候选',
}

/** 按排查顺序（最需要关注的在前）。总览页的卡片顺序用它。 */
export const POOL_ORDER = ['available', 'degraded', 'quarantined', 'disabled', 'candidate']

/** 按状态机的字母序。筛选下拉的选项顺序用它。 */
export const POOL_FILTER_OPTIONS = [
  { value: '', label: '全部状态' },
  { value: 'available', label: '可用' },
  { value: 'candidate', label: '候选' },
  { value: 'degraded', label: '退化' },
  { value: 'disabled', label: '禁用' },
  { value: 'quarantined', label: '隔离' },
]

/**
 * 给 v-html 用的徽标。label 是中文，title 里放原始 state 值。
 *
 * **为什么显示中文而把英文藏进 title。** 同一个 state 值在三个地方出现：API 响应、
 * 配置/状态文件、以及界面。排查时人手里往往只有其中一个（"状态是 degraded 那条"，
 * 而 degraded 只在 API 里出现过）。所以两个都得有：界面给中文让人读得懂，
 * title 给原始值让人搜得到——而界面上一处中文一处英文（总览是中文、表格是英文）
 * 看着像两个系统的数据。
 *
 * 调用方负责转义传入的 state 之外的任何动态内容。
 */
export function poolBadgeHTML(state) {
  const tone = POOL_TONE[state] || 'neutral'
  const label = POOL_LABEL[state] || state
  return `<span class="badge badge--${state}" title="${state}">${label}</span>`
}
