// 用对话框换一句"确定吗"，返回 Promise<boolean>。渲染方是 ConfirmHost.vue，
// 它挂在 App.vue 里一次，而这里是纯逻辑。
//
// 不用原生 confirm()：它会阻塞整个 JS 事件循环（连对话框自己的关闭动画都做不了），
// 样式不可控，而且在很多环境里被当作打断而不是提问。BaseDialog 已经解决了这几点，
// 这里只负责把它的 confirm/cancel 两个事件包成一次等待。
//
// 为什么是 Promise 而不是回调：调用点几乎总是
//
//   if (!(await confirmDialog({...}))) return
//   try { ... } catch { ... }
//
// 这个形状里，"用户说不"和"请求失败"是两条完全不同的路径，混在一个返回值里就分不开了。

import { ref } from 'vue'

export const confirmState = ref(null)

export function confirmDialog({ title, body, confirmText = '确定', danger = false }) {
  // 一次只处理一个。真的会有第二个调用吗？平时不会，但错误路径上可能（例如一个操作
  // 失败弹了错误提示，同时另一个对话框还没关）。用后来的覆盖前面的会让前一个 Promise
  // 永远挂着——所以这里让被覆盖的那个立即以 false 结算：没有人会等一个永远不 resolve
  // 的 Promise，那会让调用点的 await 之后的一切都不执行。
  if (confirmState.value) {
    const prev = confirmState.value
    confirmState.value = null
    prev.resolve(false)
  }
  return new Promise((resolve) => {
    confirmState.value = { title, body, confirmText, danger, resolve }
  })
}

/** 由 ConfirmHost 调用。true = 确认，false = 取消或关闭。 */
export function answerConfirm(value) {
  const s = confirmState.value
  confirmState.value = null
  if (s) s.resolve(value)
}
