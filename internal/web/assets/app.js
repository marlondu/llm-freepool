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

// who is the server letting us be, and what may we do.
//
// The capability list comes from GET /admin/api/session, which reads the same map
// the guard consults. The console deliberately has no role table of its own: a
// second copy in JavaScript is a copy nobody updates, and it fails quietly — the
// control stays visible, every click answers 403, and the operator concludes the
// gateway is broken. Asking means the permission matrix stays the one place a
// permission is written down.
let me = null;

const can = (cap) => !!me && me.capabilities.includes(cap);

/* --- login channels ---------------------------------------------------- */

// Two ways in, because there are two. The account form is the normal path; the
// token is the break-glass path for when the account system is what is broken
// (FR-14.13). Neither hides the other.
let loginMode = "password";

function setLoginMode(mode) {
  loginMode = mode;
  $$("#login-modes button").forEach((b) => b.classList.toggle("active", b.dataset.mode === mode));
  const byPassword = mode === "password";
  $("#login-password-fields").classList.toggle("hidden", !byPassword);
  $("#login-token-fields").classList.toggle("hidden", byPassword);
  (byPassword ? $("#login-username") : $("#login-token")).focus();
}

$$("#login-modes button").forEach((btn) => {
  btn.addEventListener("click", () => setLoginMode(btn.dataset.mode));
});

/* --- views -------------------------------------------------------------- */

function showLogin() {
  me = null;
  $("#login").classList.remove("hidden");
  $("#must-change").classList.add("hidden");
  $("#nav").classList.add("hidden");
  $("#main").classList.add("hidden");
  $("#logout").classList.add("hidden");
  if (timer) { clearInterval(timer); timer = null; }
}

// applyCapabilities hides everything the caller may not do.
//
// It is a single pass over the document rather than per-tab logic, so a control
// added later is gated by writing data-cap on it and nothing else — and
// TestEveryControlDeclaresItsCapability in internal/web checks that a control
// which changes something is not left ungated.
function applyCapabilities() {
  $$("[data-cap]").forEach((el) => {
    el.classList.toggle("hidden", !can(el.dataset.cap));
  });
  // The nav may end up with no visible tab at all if the caller holds nothing the
  // console shows. Landing on a hidden tab would show an empty page, so the first
  // visible tab is chosen instead.
  const tabs = $$("#nav button").filter((b) => !b.classList.contains("hidden"));
  if (tabs.length && !tabs.some((b) => b.dataset.tab === activeTab)) {
    activeTab = tabs[0].dataset.tab;
  }
}

function showMustChange() {
  // Everything collapses to the one card. Not a modal: nothing else on the page
  // should be reachable at all, because an account that has not chosen its own
  // password has no business being offered the policy editor (FR-14.12).
  $("#login").classList.add("hidden");
  $("#nav").classList.add("hidden");
  $("#main").classList.add("hidden");
  $("#must-change").classList.remove("hidden");
  $("#logout").classList.remove("hidden");
  if (timer) { clearInterval(timer); timer = null; }
}

function showApp() {
  $("#login").classList.add("hidden");
  $("#must-change").classList.add("hidden");
  $("#nav").classList.remove("hidden");
  $("#main").classList.remove("hidden");
  $("#logout").classList.remove("hidden");
  $("#meta").textContent = me.token_session
    ? "以 admin token 登录（无账户身份）"
    : `${me.username}（${me.role}）`;
  if (timer) clearInterval(timer);
  timer = setInterval(() => render(activeTab, true), 5000);
}

// loadSession asks the server who we are and switches to the right view.
async function loadSession() {
  me = await api("/session");
  if (me.must_change_password) {
    showMustChange();
    return;
  }
  showApp();
  applyCapabilities();
  render(activeTab);
}

$("#login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  $("#login-error").textContent = "";
  const body = loginMode === "password"
    ? { username: $("#login-username").value.trim(), password: $("#login-password").value }
    : { token: $("#login-token").value };
  try {
    await api("/login", { method: "POST", body });
    // Cleared either way: a password left in a DOM field is a password left in a
    // screenshot, and the token is a full credential.
    $("#login-password").value = "";
    $("#login-token").value = "";
    await loadSession();
  } catch (err) {
    $("#login-error").textContent = err.message;
  }
});

$("#must-change-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const f = e.target;
  $("#must-change-error").textContent = "";
  try {
    await api("/password", {
      method: "POST",
      body: { current_password: f.current_password.value, new_password: f.new_password.value },
    });
    f.reset();
    // The change bumps the session epoch, which is what makes the old cookie
    // useless; loadSession re-establishes the view with the new one.
    await loadSession();
  } catch (err) {
    $("#must-change-error").textContent = err.message;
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
    users: renderUsers,
  }[tab];
  if (fn) fn(quiet).catch((err) => { if (err.message !== "unauthenticated") toast(err.message, true); });
}

/* --- dashboard ---------------------------------------------------------- */

async function renderDashboard() {
  const s = await api("/status");
  // The identity prefix is set by showApp from /session; this only fills in the
  // deployment numbers, so a status poll does not wipe who is logged in.
  const who = me && me.token_session ? "admin token" : me ? me.username : "";
  $("#meta").textContent = `${who ? who + " · " : ""}v${s.version} · uptime ${s.uptime_seconds}s · ${s.models} 模型 · ${s.api_keys} keys`;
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
  // The filtering by owner is the server's job (FR-14.7) and has been since the
  // ownership field landed; the console never filters a list of keys itself. The
  // line below says so, because "where are the other keys" is the first question an
  // ordinary account asks and the answer should not require reading the source.
  $("#keys-scope").textContent = can("keys:manage")
    ? "显示全部密钥，包括系统级（不属于任何账户）。"
    : "只显示你这个账户名下的密钥。";
  // The owner column is only meaningful to somebody who can see more than their own
  // keys, so it is not rendered at all for an ordinary account rather than rendered
  // with the same value on every row.
  const showOwner = can("keys:manage");
  const headers = ["标签", "前缀", "启用", "白名单", "RPM", "日上限", "今日请求", "今日 tokens", "过期", "操作"];
  if (showOwner) headers.splice(1, 0, "归属");
  $("#keys-table").innerHTML = table(
    headers,
    keys.map((k) => {
      const row = [esc(k.label || "-")];
      if (showOwner) row.push(k.owner_id ? `<code>${esc(k.owner_id)}</code>` : `<span class="muted">系统</span>`);
      row.push(
        esc(k.prefix), k.enabled ? "✅" : "⛔",
        esc((k.model_allowlist || []).join(", ") || "全部"),
        k.rpm_limit || "-", k.daily_token_cap || "-",
        k.usage?.requests ?? 0, k.usage?.tokens ?? 0,
        k.expires_at ? new Date(k.expires_at).toLocaleString() : "永久",
        `<button data-act="revoke" data-id="${esc(k.id)}" class="warn">撤销</button>
         <button data-act="delete" data-id="${esc(k.id)}" class="warn">删除</button>`,
      );
      return row;
    }),
  );
  $$("#keys-table button").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const id = btn.dataset.id;
      const isDelete = btn.dataset.act === "delete";
      if (!confirm(isDelete
        ? "永久删除该 key？用量记录一并消失，无法恢复。"
        : "撤销该 key？使用它的客户端会立即失效（仍可恢复）。")) return;
      try {
        if (isDelete) {
          await api("/keys/delete", { method: "POST", body: { id } });
          toast("已删除");
        } else {
          await api(`/keys/${id}`, { method: "DELETE" });
          toast("已撤销");
        }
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

/* --- users -------------------------------------------------------------- */

const fmtTime = (t) => (t ? new Date(t).toLocaleString() : "从未");

async function renderUsers() {
  const data = await api("/users");
  $("#users-summary").textContent =
    `共 ${data.count} 个账户 · ${data.admins} 个管理员 · ${data.enabled} 个启用中`;

  const mayManage = can("users:manage");
  const headers = ["用户名", "角色", "状态", "最近登录", "创建时间", "密钥", "今日用量", "操作"];
  $("#users-table").innerHTML = table(headers, (data.users || []).map((u) => {
    const usage = u.usage_today || {};
    // The counters reset at midnight UTC, so the day is shown next to them.
    // Without it, "3 requests" reads as a lifetime figure and it is not one.
    const usageText = usage.requests
      ? `${usage.requests} req / ${usage.tokens} tok${usage.estimated ? "（含估算）" : ""}<span class="muted"> ${esc(usage.day || "")}</span>`
      : "—";
    const keyText = u.key_count
      ? `${u.enabled_key_count}/${u.key_count} 启用`
      : "无";
    const actions = mayManage
      ? `<button data-act="role" data-id="${esc(u.id)}" data-role="${esc(u.role)}" class="ghost">${u.role === "admin" ? "降为 user" : "升为 admin"}</button>
         <button data-act="toggle" data-id="${esc(u.id)}" data-status="${esc(u.status)}" class="ghost">${u.status === "active" ? "停用" : "启用"}</button>
         <button data-act="reset" data-id="${esc(u.id)}" class="ghost">重置口令</button>
         <button data-act="delete" data-id="${esc(u.id)}" class="warn">删除</button>`
      : `<span class="muted">只读</span>`;
    return [
      `<strong>${esc(u.username)}</strong>${u.must_change_password ? ' <span class="error">待改密</span>' : ""}`,
      esc(u.role), esc(u.status), fmtTime(u.last_login_at), fmtTime(u.created_at),
      keyText, usageText, actions,
    ];
  }));

  if (!mayManage) return; // the buttons above are already inert
  $$("#users-table button").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const { act, id } = btn.dataset;
      try {
        if (act === "role") {
          const next = btn.dataset.role === "admin" ? "user" : "admin";
          if (!confirm(`把这个账户改为 ${next}？`)) return;
          await api(`/users/${id}`, { method: "PATCH", body: { role: next } });
          toast("角色已更改");
        } else if (act === "toggle") {
          const next = btn.dataset.status === "active" ? "disabled" : "active";
          await api(`/users/${id}`, { method: "PATCH", body: { status: next } });
          toast(next === "disabled" ? "已停用，其会话立即失效" : "已启用");
        } else if (act === "reset") {
          if (!confirm("重置口令？该账户的全部现有会话会立即失效。")) return;
          const res = await api(`/users/${id}/password`, { method: "POST", body: {} });
          showUserSecret(res, "新口令（只显示这一次）");
        } else if (act === "delete") {
          if (!confirm("删除这个账户？名下还有密钥时会被拒绝。")) return;
          await api(`/users/${id}`, { method: "DELETE" });
          toast("已删除");
        }
        renderUsers();
      } catch (err) { toast(err.message, true); }
    });
  });
}

$("#user-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const fd = new FormData(e.target);
  const body = { username: (fd.get("username") || "").trim(), role: fd.get("role") };
  const pw = (fd.get("password") || "").trim();
  if (pw) body.password = pw;
  try {
    const res = await api("/users", { method: "POST", body });
    e.target.reset();
    if (res.password) {
      // Generated: shown once, never again, not even by the server. That is the
      // whole point of generating it, so the console makes a point of saying so.
      showUserSecret(res, "生成的初始口令（只显示这一次）");
    } else {
      toast(`已创建 ${res.user.username}`);
    }
    renderUsers();
  } catch (err) { toast(err.message, true); }
});

// showUserSecret renders a one-time credential with an explicit copy affordance.
//
// It is shown rather than put in a toast because a toast disappears in four
// seconds, and a password that was displayed for four seconds and could not be
// copied is the same as a password that was never shown: the operator has to reset
// it again.
function showUserSecret(res, title) {
  const el = $("#user-secret");
  el.innerHTML = `<h3>${esc(title)}</h3>
    <p class="muted">${esc(res.user?.username || "")}</p>
    <p><code id="user-secret-value">${esc(res.password)}</code></p>
    <p class="muted">关掉这个卡片后无法再次查看——服务端只保存哈希。</p>`;
  el.classList.remove("hidden");
}

/* --- boot --------------------------------------------------------------- */

(async function boot() {
  // /session rather than /status: a 200 from status only proves a session exists,
  // while /session also answers "who" and "may what", which is what the whole
  // interface is built from. A session that is already logged in therefore lands on
  // the right view without the login form flashing first.
  try {
    await loadSession();
  } catch {
    showLogin();
    setLoginMode("password");
  }
})();