// 全局单例的 5 秒心跳。
//
// **为什么不是每个页面自己开一个 setInterval。** 旧控制台是每页一个定时器，切页就
// 销毁重建。这里刻意不做那样：切页时定时器被拆掉又建起来，**下一次 tick 要重新等满
// 5 秒**。而运维切页切得比 5 秒快是常态（看一眼模型池、切到请求追溯看一眼、再回来），
// 于是在这种使用节奏下定时器**永远等不满**——页面看着像不刷新了。这不是 bug 而是
// "看着像 bug"，这类最难查。
//
// 所以定时器只有一个，活在应用级；页面通过 subscribe 挂一个回调，卸载时退订。
// 切页换的是回调，不是时钟。顺带的性质：页面在后台标签页里也照常跳，回来时数据是新的。
//
// 用 setInterval 而不是 setTimeout 递归：后者每轮重建，页面挂载顺序会决定首拍时间，
// 而首拍时间没有理由影响用户看到什么。
//
// 首次 subscribe 时才启动，之后不再重启——见 stop() 那段为什么"空闲也不停"。

let timer = null
let subscribers = new Set()

/** 轮询间隔。5s 是旧控制台的取值，运维的预期是"放着不管五秒内会有变化"。 */
export const TICK_MS = 5000

/** 挂一个回调，返回退订函数。回调不传参——心跳本身没有信息，它只是"该刷新了"。 */
export function subscribe(fn) {
  subscribers.add(fn)
  if (timer === null) start()
  return () => {
    subscribers.delete(fn)
  }
}

/**
 * 停掉时钟。只在**整个控制台不再有身份**时调用（登出）。
 *
 * 刻意**不**做成"没有订阅者就停"：那样从总览切到一个不轮询的页面时定时器会被销毁，
 * 切回来时重建，下一次 tick 又要重新等满 5 秒——正是本文件开头要避免的那件事。空闲的
 * 定时器不打任何请求（没有订阅者就没有回调要跑），留着它没有代价。
 */
export function stop() {
  if (timer !== null) {
    clearInterval(timer)
    timer = null
  }
  subscribers = new Set()
}

function start() {
  if (timer !== null) return
  timer = setInterval(() => {
    // 复制一份再遍历：回调里可能退订自己（页面卸载、或一次刷新里改了订阅），
    // 直接遍历 Set 会在遍历中修改它。
    for (const fn of [...subscribers]) {
      try {
        fn()
      } catch {
        // 一个订阅者抛错不该让其余页面的刷新一起停掉——那是"总览页的一个格式化错误
        // 导致请求追溯页也不刷新"这种极难定位的故障。
      }
    }
  }, TICK_MS)
}