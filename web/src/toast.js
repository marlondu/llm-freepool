// 轻量 toast。
//
// 不做成组件库那套，是因为控制台需要的是"告诉我刚才那件事成了没有"，而绝大多数
// 提示的寿命是"看一眼就够"。一个进 DOM 就自己消失的提示，比一个需要点掉的弹窗
// 少一次交互。
//
// 有一点是刻意的：耗时超过 6 秒的提示**不会**自动消失。操作失败时，那条消息往往
// 需要被读完（错误信息里带路径、带 id），而它已经消失了，是这类 UI 最常见的
// 恼人之处。

import { reactive } from 'vue'

let nextId = 1

export const toasts = reactive({ items: [] })

// sticky 用于失败提示：它一直留着，直到下一条同类提示把它替换掉。
export function toast(message, { tone = 'neutral', sticky = false } = {}) {
  const id = nextId++
  toasts.items.push({ id, message, tone, sticky })
  if (!sticky) {
    setTimeout(() => dismiss(id), 4000)
  }
  return id
}

export function toastError(message) {
  return toast(message, { tone: 'danger', sticky: true })
}

export function dismiss(id) {
  const i = toasts.items.findIndex((t) => t.id === id)
  if (i >= 0) toasts.items.splice(i, 1)
}
