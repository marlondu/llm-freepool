// llm-api-gateway console: no build step, no dependencies.
//
// Every operation goes through /admin/api/*, which is authenticated; the static
// files themselves hold no secrets.

const API = "/admin/api";
const CSRF = { "X-Gateway-CSRF": "1" };

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));

let activeTab = "dashboard";
let timer = null;

/* --- transport ----------------------------------------------------------- */

async function api(path, { method = "GET", body } = {}) {
  const opts = { method, headers: {}, credentials: "same-origin" };
  if (method !== "GET") Object.assign(opts.headers, CSRF);
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const resp = await fetch(API + path, opts);
  const text = await resp.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = { raw: text }; }
  if (resp.status === 401) {
    showLogin();
    throw new Error("unauthenticated");
  }
  if (!resp.ok) {
    const msg = data && data.error ? data.error.message : resp.statusText;
    throw new Error(msg || `HTTP ${resp.status}`);
  }
  return data;
}

function toast(message, isError = false) {
  const el = $("#toast");
  el.textContent = message;
  el.className = isError ? "error" : "";
  el.classList.remove("hidden");
  clearTimeout(el._t);
  el._t = setTimeout(() => el.classList.add("hidden"), 4000);
}

const esc = (v) => String(v ?? "").replace(/[&<>"']/g, (c) =>
  ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

function table(headers, rows) {
  if (!rows.length) return `<p class="muted">（空）</p>`;
  const head = headers.map((h) => `<th>${esc(h)}</th>`).join("");
  const body = rows.map((r) => `<tr>${r.map((c) => `<td>${c}</td>`).join("")}</tr>`).join("");
  return `<table><thead><tr>${head}</tr></thead><tbody>${body}</tbody></table>`;
}

/* --- auth --------------------------------------------------------------- */

function showLogin() {
  $("#login").classList.remove("hidden");
  $("#nav").classList.add("hidden");
  $("#main").classList.add("hidden");
  $("#logout").classList.add("hidden");
  if (timer) { clearInterval(timer); timer = null; }
}

function showApp() {
  $("#login").classList.add("hidden");
  $("#nav").classList.remove("hidden");
  $("#main").classList.remove("hidden");
  $("#logout").classList.remove("hidden");
  if (timer) clearInterval(timer);
  timer = setInterval(() => render(activeTab, true), 5000);
}

$("#login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  $("#login-error").textContent = "";
  try {
    await api("/login", { method: "POST", body: { token: $("#login-token").value } });
    $("#login-token").value = "";
    showApp();
    render("dashboard");
  } catch (err) {
    $("#login-error").textContent = err.message;
  }
});

$("#logout").addEventListener("click", async () => {
  try { await api("/logout", { method: "POST" }); } catch { /* ignore */ }
  showLogin();
});

/* --- tabs --------------------------------------------------------------- */

$$("#nav button").forEach((btn) => {
  btn.addEventListener("click", () => {
    $$("#nav button").forEach((b) => b.classList.toggle("active", b === btn));
    render(btn.dataset.tab);
  });
});

function render(tab, quiet = false) {
  activeTab = tab;
  $$(".tab").forEach((el) => el.classList.toggle("hidden", el.id !== `tab-${tab}`));
  const fn = {
    dashboard: renderDashboard,
    sources: renderSources,
    models: renderModels,
    keys: renderKeys,
    policy: renderPolicy,
    tasks: renderTasks,
    requests: renderRequests,
  }[tab];
  if (fn) fn(quiet).catch((err) => { if (err.message !== "unauthenticated") toast(err.message, true); });
}

/* --- dashboard ---------------------------------------------------------- */

async function renderDashboard() {
  const s = await api("/status");
  $("#meta").textContent = `v${s.version} · uptime ${s.uptime_seconds}s · ${s.models} 模型 · ${s.api_keys} keys`;
  const states = Object.entries(s.pool || {});
  $("#dashboard-cards").innerHTML = states
    .map(([k, v]) => `<div class="card stat"><span class="num">${v}</span><span class="muted">${esc(k)}</span></div>`)
    .join("") || `<p class="muted">池为空</p>`;

  $("#dashboard-sources").innerHTML = table(
    ["源", "总数", "成功", "失败", "错误率", "可用", "凭证", "协议"],
    (s.sources || []).map((src) => {
      const h = (s.source_health || []).find((x) => x.source_id === src.id) || {};
      const rate = h.calls ? `${(100 * h.error_rate).toFixed(1)}%` : "-";
      const creds = src.missing_secret
        ? `<span class="error">缺少密钥（${esc((src.key_envs || []).join(", "))}）</span>`
        : `${src.credentials}`;
      return [
        esc(src.id), h.calls ?? 0, h.success ?? 0, h.failures ?? 0, rate, h.available ?? 0, creds,
        esc((src.protocols || []).join("+")),
      ];
    }),
  );

  const budget = Object.entries(s.budget_today || {});
  $("#dashboard-budget").innerHTML = table(
    ["源", "今日已用 L2", "上限"],
    budget.map(([id, used]) => [esc(id), used, s.probe?.daily_l2_limit_per_source ?? "-"]),
  );
}

/* --- sources ------------------------------------------------------------ */

async function renderSources() {
  const { sources } = await api("/sources");
  $("#sources-table").innerHTML = table(
    ["id", "类型", "base_url", "协议", "启用", "凭证", "模型", "今日 L2", "操作"],
    sources.map((s) => [
      esc(s.id), esc(s.type), esc(s.base_url), esc((s.protocols || []).join("+")),
      s.enabled ? "✅" : "⛔",
      `${s.credentials}`,
      s.models, s.budget_today,
      `<button data-act="test" data-id="${esc(s.id)}" class="ghost">测试</button>
       <button data-act="discover" data-id="${esc(s.id)}" class="ghost">抓取</button>
       <button data-act="toggle" data-id="${esc(s.id)}" data-enabled="${s.enabled}" class="ghost">${s.enabled ? "停用" : "启用"}</button>
       <button data-act="delete" data-id="${esc(s.id)}" class="warn">删除</button>`,
    ]),
  );

  $$("#sources-table button").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const id = btn.dataset.id;
      try {
        if (btn.dataset.act === "test") {
          const res = await api("/sources/test", { method: "POST", body: { id } });
          toast(res.ok ? `${id}: 凭据有效（剩余 ${res.limit_remaining ?? "?"}）` : `${id}: ${res.error || "失败"}`, !res.ok);
        } else if (btn.dataset.act === "discover") {
          const res = await api("/sources/discover", { method: "POST", body: { id } });
          toast(`${id}: 免费模型 ${res.free}（新增 ${res.inserted}，更新 ${res.updated}）`);
          renderSources();
        } else if (btn.dataset.act === "toggle") {
          await api("/sources", { method: "POST", body: { ...findSource(sources, id), enabled: btn.dataset.enabled !== "true" } });
          renderSources();
        } else if (btn.dataset.act === "delete") {
          if (!confirm(`删除源 ${id} 及其全部模型条目？`)) return;
          await api("/sources/delete", { method: "POST", body: { id } });
          toast(`已删除 ${id}`);
          renderSources();
        }
      } catch (err) { toast(err.message, true); }
    });
  });
}

// findSource converts an API row back into the writable config shape.
function findSource(sources, id) {
  const s = sources.find((x) => x.id === id) || {};
  return {
    id: s.id, name: s.name, type: s.type, base_url: s.base_url,
    api_key_env: s.api_key_env, extra_api_key_envs: s.extra_key_envs || [],
    extra_headers: s.extra_headers || {}, enabled: s.enabled,
    rpm_limit: s.rpm_limit || 0, weight: s.weight || 0,
    protocols: s.protocols || [], free_rules: s.free_rules || undefined,
  };
}

$("#source-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  const extra = (fd.get("extra_api_key_envs") || "").split(",").map((v) => v.trim()).filter(Boolean);
  const protocols = $$("#source-form select[name=protocols] option:checked").map((o) => o.value);
  const body = {
    id: (fd.get("id") || "").trim(),
    name: (fd.get("name") || "").trim(),
    type: fd.get("type"),
    base_url: (fd.get("base_url") || "").trim(),
    api_key_env: (fd.get("api_key_env") || "").trim(),
    extra_api_key_envs: extra,
    protocols,
    rpm_limit: Number(fd.get("rpm_limit") || 0),
    enabled: fd.get("enabled") === "on",
  };
  try {
    await api("/sources", { method: "POST", body });
    toast(`已保存源 ${body.id || body.name}`);
    e.target.reset();
    renderSources();
  } catch (err) { toast(err.message, true); }
});

/* --- models ------------------------------------------------------------- */

async function renderModels() {
  const params = new URLSearchParams();
  const state = $("#model-state").value;
  const source = $("#model-source").value.trim();
  if (state) params.set("state", state);
  if (source) params.set("source", source);
  if ($("#model-free").checked) params.set("free", "true");

  const data = await api(`/models?${params}`);
  $("#models-table").innerHTML = table(
    ["模型", "源", "状态", "免费依据", "ctx", "调用", "成功率", "p50", "熔断", "操作"],
    data.models.map((m) => [
      `<span title="${esc(m.id)}">${esc(m.model_id)}</span>`,
      esc(m.source), esc(m.state) + (m.manual?.pinned ? " 📌" : "") + (m.manual?.disabled ? " ⛔" : ""),
      esc(m.free_evidence),
      m.context_length || "-",
      m.calls || 0,
      m.calls ? `${Math.round((100 * m.success) / m.calls)}%` : "-",
      m.p50_ms ? `${m.p50_ms}ms` : "-",
      m.breaker?.state ? esc(m.breaker.state) : "-",
      `<button data-act="probe" data-id="${esc(m.id)}" class="ghost">探测</button>
       <button data-act="pin" data-id="${esc(m.id)}" data-on="${!m.manual?.pinned}" class="ghost">${m.manual?.pinned ? "取消置顶" : "置顶"}</button>
       <button data-act="disable" data-id="${esc(m.id)}" data-on="${!m.manual?.disabled}" class="ghost">${m.manual?.disabled ? "启用" : "禁用"}</button>
       ${m.breaker?.state ? `<button data-act="reset" data-id="${esc(m.id)}" class="ghost">重置熔断</button>` : ""}`,
    ]),
  );

  $$("#models-table button").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const id = btn.dataset.id;
      try {
        if (btn.dataset.act === "probe") {
          const report = await api("/models/probe", { method: "POST", body: { id, force: true } });
          const r = (report.results || [])[0];
          toast(r ? `${r.verdict}（${r.level}）` : "没有可探测的条目", r && r.verdict !== "pass");
          renderModels();
        } else if (btn.dataset.act === "pin") {
          await api("/models/update", { method: "POST", body: { id, pinned: btn.dataset.on === "true" } });
          renderModels();
        } else if (btn.dataset.act === "disable") {
          await api("/models/update", { method: "POST", body: { id, disabled: btn.dataset.on === "true" } });
          renderModels();
        } else if (btn.dataset.act === "reset") {
          await api("/models/update", { method: "POST", body: { id, reset_breaker: true } });
          renderModels();
        }
      } catch (err) { toast(err.message, true); }
    });
  });
}

$("#model-refresh").addEventListener("click", () => renderModels().catch((e) => toast(e.message, true)));
$("#model-probe-all").addEventListener("click", async () => {
  try {
    const report = await api("/models/probe", { method: "POST", body: { all: true, force: true } });
    toast(`探测完成：${report.probed} 次（预算跳过 ${report.skipped_budget}）`);
    renderModels();
  } catch (err) { toast(err.message, true); }
});
$("#model-export").addEventListener("click", async () => {
  const data = await api("/models/export");
  const blob = new Blob([JSON.stringify(data, null, 2)], { type: "application/json" });
  const a = document.createElement("a");
  a.href = URL.createObjectURL(blob);
  a.download = "pool.json";
  a.click();
  URL.revokeObjectURL(a.href);
});
$("#model-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  const body = {
    source_id: (fd.get("source_id") || "").trim(),
    base_url: (fd.get("base_url") || "").trim(),
    model_id: (fd.get("model_id") || "").trim(),
    display_name: (fd.get("display_name") || "").trim(),
    context_length: Number(fd.get("context_length") || 0),
    tools: fd.get("tools") === "on",
    vision: fd.get("vision") === "on",
    assumed_free: fd.get("assumed_free") === "on",
    state: fd.get("state") || "",
  };
  try {
    await api("/models", { method: "POST", body });
    toast(`已添加 ${body.model_id}`);
    e.target.reset();
    renderModels();
  } catch (err) { toast(err.message, true); }
});
$("#model-import-run").addEventListener("click", async () => {
  try {
    const payload = JSON.parse($("#model-import").value || "{}");
    const res = await api("/models/import", { method: "POST", body: payload });
    toast(`导入 ${res.imported} 条（${res.mode}）`);
    renderModels();
  } catch (err) { toast(err.message, true); }
});

/* --- keys --------------------------------------------------------------- */

async function renderKeys() {
  const { keys } = await api("/keys");
  $("#keys-table").innerHTML = table(
    ["标签", "前缀", "启用", "白名单", "RPM", "日上限", "今日请求", "今日 tokens", "过期", "操作"],
    keys.map((k) => [
      esc(k.label || "-"), esc(k.prefix), k.enabled ? "✅" : "⛔",
      esc((k.model_allowlist || []).join(", ") || "全部"),
      k.rpm_limit || "-", k.daily_token_cap || "-",
      k.usage?.requests ?? 0, k.usage?.tokens ?? 0,
      k.expires_at ? new Date(k.expires_at).toLocaleString() : "永久",
      `<button data-id="${esc(k.id)}" class="warn">撤销</button>`,
    ]),
  );
  $$("#keys-table button").forEach((btn) => {
    btn.addEventListener("click", async () => {
      if (!confirm("撤销该 key？使用它的客户端会立即失效。")) return;
      try {
        await api(`/keys/${btn.dataset.id}`, { method: "DELETE" });
        toast("已撤销");
        renderKeys();
      } catch (err) { toast(err.message, true); }
    });
  });
}

$("#key-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  const body = {
    label: (fd.get("label") || "").trim(),
    model_allowlist: (fd.get("model_allowlist") || "").split(",").map((v) => v.trim()).filter(Boolean),
    rpm_limit: Number(fd.get("rpm_limit") || 0),
    daily_token_cap: Number(fd.get("daily_token_cap") || 0),
    ttl_seconds: Number(fd.get("ttl_seconds") || 0),
  };
  try {
    const res = await api("/keys", { method: "POST", body });
    const box = $("#key-secret");
    box.classList.remove("hidden");
    box.innerHTML = `<h3>这是唯一一次显示该密钥</h3>
      <p><code>${esc(res.secret)}</code></p>
      <p class="muted">${esc(res.key.label || "")} · 前缀 ${esc(res.key.prefix)} · 请立即保存</p>`;
    e.target.reset();
    renderKeys();
  } catch (err) { toast(err.message, true); }
});

/* --- policy ------------------------------------------------------------- */

async function renderPolicy() {
  const p = await api("/policy");
  const f = $("#policy-form");
  const w = p.weights || {}, pen = p.penalties || {}, b = p.breaker || {}, pr = p.probe || {};
  f.only_free.checked = !!p.only_free;
  f.require_probe_pass.checked = !!p.require_probe_pass;
  f.max_attempts.value = p.max_attempts ?? 2;
  f.w_newest.value = w.newest ?? 0.35;
  f.w_success.value = w.success ?? 0.25;
  f.w_latency.value = w.latency ?? 0.2;
  f.w_context.value = w.context_fit ?? 0.1;
  f.w_manual.value = w.manual ?? 0.1;
  f.p_rate.value = pen.rate_limit ?? 0.5;
  f.p_fail.value = pen.recent_fail ?? 0.3;
  f.b_samples.value = b.min_samples ?? 5;
  f.b_rate.value = b.error_rate ?? 0.6;
  f.b_cool.value = b.cooldown_seconds ?? 120;
  f.b_max.value = b.max_cooldown_seconds ?? 900;
  f.probe_enabled.checked = !!pr.enabled;
  f.probe_limit.value = pr.daily_l2_limit_per_source ?? 10;
  f.probe_l1.checked = !!pr.trust_l1;
}

$("#policy-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = e.target;
  const body = {
    only_free: f.only_free.checked,
    require_probe_pass: f.require_probe_pass.checked,
    max_attempts: Number(f.max_attempts.value),
    weights: {
      newest: Number(f.w_newest.value), success: Number(f.w_success.value),
      latency: Number(f.w_latency.value), context_fit: Number(f.w_context.value),
      manual: Number(f.w_manual.value),
    },
    penalties: { rate_limit: Number(f.p_rate.value), recent_fail: Number(f.p_fail.value) },
    breaker: {
      min_samples: Number(f.b_samples.value), error_rate: Number(f.b_rate.value),
      cooldown_seconds: Number(f.b_cool.value), max_cooldown_seconds: Number(f.b_max.value),
    },
    probe: {
      enabled: f.probe_enabled.checked,
      daily_l2_limit_per_source: Number(f.probe_limit.value),
      trust_l1: f.probe_l1.checked,
    },
  };
  try {
    await api("/policy", { method: "PUT", body });
    toast("策略已保存并生效");
    renderPolicy();
  } catch (err) { toast(err.message, true); }
});

/* --- tasks -------------------------------------------------------------- */

async function renderTasks() {
  const data = await api("/tasks");
  $("#tasks-table").innerHTML = table(
    ["任务", "间隔", "操作"],
    (data.jobs || []).map((j) => [
      esc(j.name), esc(j.interval),
      `<button data-task="${esc(j.name)}" class="ghost">立即运行</button>`,
    ]),
  );
  $("#tasks-history").innerHTML = table(
    ["任务", "开始", "耗时", "结果"],
    (data.history || []).slice(0, 20).map((h) => [
      esc(h.job), new Date(h.started_at).toLocaleString(),
      `${(h.duration / 1e6).toFixed(0)}ms`,
      h.error ? `<span class="error">${esc(h.error)}</span>` : "ok",
    ]),
  );
  $$("#tasks-table button").forEach((btn) => {
    btn.addEventListener("click", async () => {
      try {
        const run = await api("/tasks/run", { method: "POST", body: { name: btn.dataset.task } });
        toast(run.error ? `失败：${run.error}` : "运行完成", !!run.error);
        renderTasks();
      } catch (err) { toast(err.message, true); }
    });
  });
}

/* --- requests ----------------------------------------------------------- */

async function renderRequests() {
  const data = await api("/requests?limit=30");
  $("#requests-table").innerHTML = table(
    ["时间", "协议", "请求模型", "实际模型", "得分", "尝试", "状态", "延迟", "id"],
    (data.requests || []).map((d) => [
      new Date(d.at).toLocaleTimeString(),
      esc(d.protocol), esc(d.requested_model), esc(d.chosen_model || "-"),
      d.score ? d.score.toFixed(3) : "-",
      (d.attempts || []).map((a) => esc(a.outcome)).join(" → ") || "-",
      d.status, d.latency_ms ? `${d.latency_ms}ms` : "-",
      `<code>${esc(d.request_id)}</code>`,
    ]),
  );
}

$("#requests-refresh").addEventListener("click", () => renderRequests().catch((e) => toast(e.message, true)));
$("#request-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  try {
    const d = await api(`/requests/${encodeURIComponent($("#request-id").value.trim())}`);
    $("#request-detail").innerHTML = `<pre>${esc(JSON.stringify(d, null, 2))}</pre>`;
  } catch (err) {
    $("#request-detail").innerHTML = `<p class="error">${esc(err.message)}</p>`;
  }
});

/* --- boot --------------------------------------------------------------- */

(async function boot() {
  try {
    await api("/status");
    showApp();
    render("dashboard");
  } catch {
    showLogin();
  }
})();