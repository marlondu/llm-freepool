// 设计令牌：颜色、间距、字阶、圆角、阴影。
//
// 只有这一份定义。组件里写具体数值而不是变量，是设计系统失效最常见的方式——
// 到那时"改一个圆角要改七个文件"，而没人会因为七个文件而放弃改圆角。
//
// 范围刻意窄（D20）：浅色一套、无组件库、无 CSS 框架。理由是控制台只有 8 个页面，
// 用不到组件库的九成，而组件库自带的设计语言会把下面这套变量稀释掉。

export const tokens = `
/* --- 颜色 ---
   中性灰阶偏冷，配合"清新"的目标：底色不用纯白，纯白配纯黑对比过强，长时间读表格累。 */
:root {
  --bg:            #f6f8fa;   /* 页面底 */
  --surface:       #ffffff;   /* 卡片、输入框 */
  --surface-sunk:  #f2f4f7;   /* 表头、只读区 */
  --border:        #e3e7ed;
  --border-strong: #cfd5de;

  --text:          #171a21;
  --text-muted:    #5f6773;   /* 辅助信息、列头 */
  --text-faint:    #8b93a1;   /* 占位符、单位 */

  --accent:        #2f6feb;
  --accent-hover:  #2560d8;
  --accent-tint:   #eaf1fe;   /* 选中项底色 */
  --accent-text:   #1c4fbb;   /* 强调色文字，保证在白底上够对比 */

  --success:       #0e7a44;
  --success-tint:  #e6f5ec;
  --warning:       #9a5b00;
  --warning-tint:  #fdf2e0;
  --danger:        #b42318;
  --danger-tint:   #fdeceb;
  --info:          #0b6a8f;
  --info-tint:     #e5f2f7;

  --focus:         #2f6feb;   /* 焦点环颜色 */
}

/* --- 间距 ---
   只有六档。档位一多，"该用 12 还是 14"就变成每次都要想的问题。 */
:root {
  --sp-1:  4px;
  --sp-2:  8px;
  --sp-3: 12px;
  --sp-4: 16px;
  --sp-5: 24px;
  --sp-6: 32px;
}

/* --- 字阶 ---
   五档，13px 是表格正文的默认——比常见的 14px 小一号，但表格的列宽因此能多放内容。 */
:root {
  --fs-xs:   12px;  /* 辅助说明、列头 */
  --fs-sm:   13px;  /* 表格正文、按钮 */
  --fs-base: 14px;  /* 正文 */
  --fs-lg:   16px;  /* 区块标题 */
  --fs-xl:   20px;  /* 页面标题 */
  /* 只有统计数字用得到：比页面标题还大一档，用来让"20 个可用"在余光里也能读到。
     它不参与正文层级，所以单独一档而不是继续往上加。 */
  --fs-2xl:  28px;
  --lh:      1.55;
}

/* --- 圆角与阴影 ---
   各一档。"克制"在这里是具体的：不设第二级阴影，因为第二级通常意味着"作者不确定
   该用多少"。 */
:root {
  --radius:    6px;
  --radius-sm: 4px;
  --shadow:    0 1px 2px rgba(16, 24, 40, 0.04);
}

* { box-sizing: border-box; }

html { color-scheme: light; }

body {
  margin: 0;
  background: var(--bg);
  color: var(--text);
  font: var(--fs-base) / var(--lh) system-ui, -apple-system, "Segoe UI",
        "PingFang SC", "Noto Sans CJK SC", "Microsoft YaHei", sans-serif;
  -webkit-font-smoothing: antialiased;
}

/* 焦点环只在键盘导航时出现。
   :focus-visible 而不是 :focus——后者会在鼠标点击后也留一个环，而没有人觉得那好看，
   但键盘用户需要它。 */
:focus-visible {
  outline: 2px solid var(--focus);
  outline-offset: 2px;
  border-radius: var(--radius-sm);
}
:focus:not(:focus-visible) { outline: none; }

h1, h2, h3 { margin: 0; font-weight: 600; }
h1 { font-size: var(--fs-xl); }
h2 { font-size: var(--fs-lg); }
h3 { font-size: var(--fs-base); }
p  { margin: 0; }

a { color: var(--accent-text); }

/* --- 徽标 ---
   这里是全局的，不是组件里的 scoped 样式。原因：表格单元格的徽标是通过 v-html
   注入的，而 **scoped CSS 不作用于 v-html 的内容**——把它们留在组件里会得到一个
   看着"能用"但在表格里没有任何样式的徽标（这个 bug 真出现过）。
   状态徽标需要同时以组件和 HTML 片段两种形态出现，所以它的样式必须是全局的。 */
.badge {
  display: inline-block;
  padding: 1px var(--sp-2);
  border-radius: 999px;
  font-size: var(--fs-xs);
  line-height: 1.6;
  white-space: nowrap;
  border: 1px solid transparent;
}
.badge--neutral { background: var(--surface-sunk); color: var(--text-muted); border-color: var(--border); }
.badge--accent  { background: var(--accent-tint); color: var(--accent-text); }
.badge--success { background: var(--success-tint); color: var(--success); }
.badge--warning { background: var(--warning-tint); color: var(--warning); }
.badge--danger  { background: var(--danger-tint); color: var(--danger); }
.badge--info    { background: var(--info-tint); color: var(--info); }

/* 配额条。同样因为 v-html 注入而必须是全局的（理由见上面 .badge 那段）。
   用 inline-block 容器 + 百分比宽度的填充，而不是 <progress>：progress 的样式在
   各平台上差异大且无法用令牌统一，而这里要的是"跟界面同一套颜色"。 */
.meter {
  display: inline-block;
  width: 90px;
  height: 6px;
  border-radius: 999px;
  background: var(--surface-sunk);
  border: 1px solid var(--border);
  vertical-align: middle;
  overflow: hidden;
}
.meter__fill { display: block; height: 100%; }
.meter__fill--accent  { background: var(--accent); }
.meter__fill--warning { background: var(--warning); }
.meter__fill--danger  { background: var(--danger); }

/* 表格单元格里的次要说明。同样因为 v-html 而必须全局（理由见 .badge）。
   命名带 -inline 后缀是为了和组件里的 .muted 区分开：后者是 scoped 的，
   两者看起来一样但一个生效一个不生效——同名会让人以为是样式坏了。 */
.muted-inline { color: var(--text-muted); font-size: var(--fs-xs); }

/* 表格行内的小按钮。同理必须全局——它们是 v-html 注入的，而表格里的行内操作
   （任务的"立即运行"、后续 T26 的探测/置顶）都走这条路。与 BaseButton 的区别是
   尺寸更小、边框更轻：行内操作不该和页面级按钮抢注意力。 */
.row-btn {
  font: inherit;
  font-size: var(--fs-xs);
  line-height: 1.6;
  padding: 1px var(--sp-2);
  border-radius: var(--radius-sm);
  border: 1px solid var(--border);
  background: var(--surface);
  color: var(--accent-text);
  cursor: pointer;
  white-space: nowrap;
}
.row-btn:hover:not(:disabled) { background: var(--accent-tint); }
.row-btn:disabled { opacity: 0.5; cursor: default; }
.row-btn--danger { color: var(--danger); }
.row-btn--danger:hover:not(:disabled) { background: var(--danger-tint); }

/* --- 布局工具 ---
   只有三个，因为布局是"每页都会重写"的那部分。给它们起名并放进全局，比让每个页面
   各自发明一套 flex 规则更容易保持一致。

   表单用 grid 而不是 flex-end 对齐：字段会因为有没有 hint / error 而高度不同，
   flex 的 align-items: flex-end 会让它们的基线错开（第二个 bug 就是这么来的）。
   grid 让每一行自己排版，高矮不影响别人。 */
.stack       { display: flex; flex-direction: column; gap: var(--sp-3); }
.row         { display: flex; align-items: center; gap: var(--sp-2); flex-wrap: wrap; }
.form-grid   { display: grid; gap: var(--sp-3); grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); }
.form-grid > * { align-self: start; }
/* 提交按钮：占满整行再右对齐。
   只写 justify-self: end 不够——按钮是最后一个网格项，而 auto-fit 算出的列数会随宽度
   变，于是它有时落在最后一个字段**右边**（看着像那个字段的附属按钮），有时独占一行
   贴在**左边**（看着像表格的续行）。占满整行把它钉在右端，两种宽度下位置才一致。 */
.form-grid > .form-submit { grid-column: 1 / -1; justify-self: end; }

/* 表格内出现的长串（模型 id、请求 id）在窄屏会把整列撑开。
   断行而不是省略号：这些值运维经常要选中复制，省略号会让复制到残缺的值。 */
code, .mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 0.92em;
  word-break: break-all;
}
`

// 注入到文档里。放在 JS 而不是单独 .css 文件，是为了控制台的入口只有一个
// index.html + 一个 bundle：多一个 <link> 就多一个可能 404 的引用。
export function installTokens() {
  if (document.getElementById('gw-tokens')) return
  const style = document.createElement('style')
  style.id = 'gw-tokens'
  style.textContent = tokens
  document.head.appendChild(style)
}
