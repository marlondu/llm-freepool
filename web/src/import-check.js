// 导入前的客户端预校验，把 Go 的 terse 消息变成一句能定位的话。
//
// 服务端的错误是 `invalid_entries` + `json: cannot unmarshal object into Go value of
// type []pool.Entry`——它准确，但对一个正打算粘贴 200 行 JSON 的运维来说没有任何用处：
// 哪个条目不对、是不是包了一层，全得自己猜。
//
// 这里做三件事，并把结果交给调用方**逐条**显示：
//   1. 是不是合法 JSON；
//   2. 顶层形状 —— 数组，还是 `{entries: [...]}`（导出端点的产物，见 handleModelsImport）；
//   3. 逐条看必填字段，并报出**第几条**。
//
// 刻意**不**做"更多校验"（比如 base_url 的格式）：那是服务端的职责，而前端多一套校验
// 规则就多一份会漂移的副本。预校验的边界是"形状"，不是"语义"。

// 池条目的必填字段。source_id 与 model_id 构成池的主键，缺任何一个都无法落库。
const REQUIRED = ['source_id', 'model_id']

// 单次最多列出多少条问题。200 条全错时列出前 8 条 + 总数，比全列或只列第一条都有用。
const MAX_REPORT = 8

function kindOf(v) {
  if (Array.isArray(v)) return '数组'
  if (v === null) return 'null'
  return typeof v
}

export function validateImport(text) {
  const raw = (text || '').trim()
  if (!raw) return { ok: false, entries: null, problems: ['没有内容可导入'] }

  let data
  try {
    data = JSON.parse(raw)
  } catch (err) {
    // JSON.parse 的位置信息（"at position 42"）是有用的，所以留着。
    return { ok: false, entries: null, problems: [`不是合法的 JSON：${err.message}`] }
  }

  let entries
  if (Array.isArray(data)) {
    entries = data
  } else if (data && Array.isArray(data.entries)) {
    // 导出端点的产物是 {entries: [...]}。服务端两种都接受，所以前端也接受；
    // 但**形状对不上时要在这里说清楚**，否则用户只能收到那句 Go 的 terse 错误。
    entries = data.entries
  } else {
    return {
      ok: false,
      entries: null,
      problems: [`顶层应该是条目数组，或导出端点产出的 {"entries": [...]}，而这里是一个 ${kindOf(data)}`],
    }
  }

  if (entries.length === 0) {
    // 服务端对空数组回 invalid_entries / "no entries to import"，这里先说清楚。
    return { ok: false, entries: null, problems: ['没有条目可导入'] }
  }

  // 单趟遍历：既收集问题，又数清有多少条有问题。
  const problems = []
  let bad = 0
  entries.forEach((e, i) => {
    if (e === null || typeof e !== 'object' || Array.isArray(e)) {
      bad++
      if (problems.length < MAX_REPORT) problems.push(`第 ${i + 1} 条不是对象（是 ${kindOf(e)}）`)
      return
    }
    const missing = REQUIRED.filter((k) => !e[k] || !String(e[k]).trim())
    if (missing.length) {
      bad++
      if (problems.length < MAX_REPORT) problems.push(`第 ${i + 1} 条缺少 ${missing.join('、')}`)
    }
  })

  if (bad === 0) return { ok: true, entries, problems: [] }

  // 总数单独一行，而不是混在问题列表里：用户要回答的问题是"一共几条坏了"和"第一条为什么坏"。
  problems.push(`共 ${entries.length} 条，其中 ${bad} 条有问题`)
  return { ok: false, entries: null, problems }
}
