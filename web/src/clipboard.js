// 复制到剪贴板。三段降级，因为 console 跑在明文 HTTP 上时 `navigator.clipboard`
// 根本不存在（docs/DEPLOY.md §5.1 记着 TLS 未启用）：
//
//   1. Clipboard API —— 仅安全上下文（HTTPS / localhost）可用；
//   2. 隐藏 textarea + execCommand('copy') —— 老 API，明文下仍然可用；
//   3. 把指定元素的内容全选好，让人按 Ctrl+C —— 在所有环境都成立。
//
// 第三段不是"失败"，而是唯一不依赖浏览器权限的办法；调用方拿 false 时应该用
// toastError 告诉用户"已选中，请按 Ctrl+C"，而不是只说"复制失败"。
//
// Keys.vue 与 Users.vue 原先各自抄了一份这段逻辑，第三份（策略页的代码示例）
// 差一点又抄一遍。三处会各自坏掉的代码，收在这里一份。

/**
 * @param {string} text 要复制的文本
 * @param {{selectId?: string}} opts 第三段降级时要选中的元素 id
 * @returns {Promise<boolean>} true 表示浏览器已受理复制
 */
export async function copyText(text, { selectId = '' } = {}) {
  if (!text) return false

  try {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text)
      return true
    }
  } catch { /* 落到下一段 */ }

  try {
    const ta = document.createElement('textarea')
    ta.value = text
    // 必须在文档里且可见才能选中；用 fixed 定位移出视口，而不是 display:none
    // （display:none 的元素不可选中，execCommand 会静默失败）。
    ta.setAttribute('readonly', '')
    ta.style.position = 'fixed'
    ta.style.top = '-1000px'
    document.body.appendChild(ta)
    ta.select()
    ta.setSelectionRange(0, text.length)
    const ok = document.execCommand('copy')
    document.body.removeChild(ta)
    if (ok) return true
  } catch { /* 落到最后一段 */ }

  // 最后一段：选中目标元素的内容，用户按 Ctrl+C 即可。
  const el = selectId ? document.getElementById(selectId) : null
  if (el) {
    const range = document.createRange()
    range.selectNodeContents(el)
    const sel = window.getSelection()
    sel.removeAllRanges()
    sel.addRange(range)
  }
  return false
}
