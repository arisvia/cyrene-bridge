// Cyrene Bridge Side Panel Console

const PERMS = [
  { key: "read", label: "读取 (read)", canAllow: true },
  { key: "write", label: "写入 (write)", canAllow: true },
  { key: "delete", label: "删除 (delete)", canAllow: true },
  { key: "push", label: "推送 (push)", canAllow: false },
  { key: "command", label: "命令 (command)", canAllow: false },
];

let appState = null;
let auditEntries = [];
let openLogJobId = "";
let openLogJobText = "";
const expandedPolicyKeys = new Set();
let currentTasksList = [];
let toastTimer = null;

function rpc(msg) {
  return new Promise((resolve, reject) => {
    chrome.runtime.sendMessage(msg, (res) => {
      if (chrome.runtime.lastError) {
        reject(new Error(chrome.runtime.lastError.message));
        return;
      }
      if (!res?.ok) {
        reject(new Error(res?.error || "请求失败"));
        return;
      }
      resolve(res.data);
    });
  });
}

function esc(s) {
  return String(s ?? "")
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;");
}

function shortId(id) {
  if (!id || id.length <= 14) return id || "";
  return `${id.slice(0, 8)}…${id.slice(-4)}`;
}

function fmtTime(unixSec) {
  if (!unixSec) return "-";
  const d = new Date(unixSec * 1000);
  const pad = (n) => String(n).padStart(2, "0");
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function fmtDiff(diff) {
  return String(diff || "")
    .split("\n")
    .slice(0, 80)
    .map((line) => {
      const safe = esc(line);
      if (line.startsWith("+") && !line.startsWith("+++"))
        return `<span class="diff-add">${safe}</span>`;
      if (line.startsWith("-") && !line.startsWith("---"))
        return `<span class="diff-del">${safe}</span>`;
      if (line.startsWith("@@"))
        return `<span class="diff-hunk">${safe}</span>`;
      return safe;
    })
    .join("\n");
}

function showToast(text, durationMs) {
  const el = document.getElementById("toast");
  el.textContent = text;
  el.classList.remove("hidden");
  if (toastTimer) clearTimeout(toastTimer);
  const ms = durationMs ?? (String(text || "").length > 28 || /失败|错误/.test(text) ? 4200 : 2400);
  toastTimer = setTimeout(() => el.classList.add("hidden"), ms);
}

function decisionLabel(opt) {
  switch (opt) {
    case "allow_once":
      return "允许本次";
    case "allow_similar":
      return "允许同类命令";
    case "allow_all":
      return "总是允许";
    case "deny":
      return "拒绝";
    case "cancel":
      return "取消";
    default:
      return opt;
  }
}

// ------------------------------------------------------------------ Render

const ICO = {
  zap: `<svg class="ico" style="width:11px;height:11px;margin-right:3px;" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><polygon points="13 2 3 14 12 14 11 22 21 10 12 10 13 2"></polygon></svg>`,
  copy: `<svg class="ico" style="width:11.5px;height:11.5px;opacity:0.78;" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="9" y="9" width="13" height="13" rx="2"></rect><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"></path></svg>`,
  lock: `<svg class="ico" style="width:12px;height:12px;color:var(--muted);" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="11" width="18" height="11" rx="2"></rect><path d="M7 11V7a5 5 0 0 1 10 0v4"></path></svg>`,
};

const THEME_META = {
  auto: {
    label: "自动",
    next: "dark",
    svg: `<svg class="ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="9"></circle><path d="M12 3a9 9 0 0 1 0 18z" fill="currentColor" stroke="none"></path></svg>`,
  },
  dark: {
    label: "深色",
    next: "light",
    svg: `<svg class="ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"></path></svg>`,
  },
  light: {
    label: "浅色",
    next: "auto",
    svg: `<svg class="ico" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="4"></circle><line x1="12" y1="2" x2="12" y2="4.5"></line><line x1="12" y1="19.5" x2="12" y2="22"></line><line x1="4.22" y1="4.22" x2="5.98" y2="5.98"></line><line x1="18.02" y1="18.02" x2="19.78" y2="19.78"></line><line x1="2" y1="12" x2="4.5" y2="12"></line><line x1="19.5" y1="12" x2="22" y2="12"></line><line x1="4.22" y1="19.78" x2="5.98" y2="18.02"></line><line x1="18.02" y1="5.98" x2="19.78" y2="4.22"></line></svg>`,
  },
};

let currentThemePref = "auto";
const sysLightMQ = window.matchMedia("(prefers-color-scheme: light)");
function applyTheme(pref) {
  currentThemePref = THEME_META[pref] ? pref : "auto";
  const resolved =
    currentThemePref === "light" || (currentThemePref === "auto" && sysLightMQ.matches)
      ? "light"
      : "dark";
  document.documentElement.dataset.theme = resolved;
  const meta = THEME_META[currentThemePref];
  const btn = document.getElementById("btn-theme-cycle");
  const iconHost = document.getElementById("theme-icon");
  if (iconHost) iconHost.innerHTML = meta.svg;
  if (btn) {
    btn.title = `主题：${meta.label}（点击切换为${THEME_META[meta.next].label}）`;
    btn.classList.toggle("is-on", currentThemePref !== "auto");
  }
}
function syncQuickToggle(id, enabled, label) {
  const btn = document.getElementById(id);
  if (!btn) return;
  btn.classList.toggle("is-on", !!enabled);
  btn.title = `${label}：${enabled ? "已开启" : "已关闭"}（点击切换）`;
}
sysLightMQ.addEventListener("change", () => {
  if (currentThemePref === "auto") applyTheme("auto");
});
applyTheme("auto");

// Memoize serialized section inputs so frequent state pushes (e.g. petMessage /
// activity / heartbeat updates) do not rebuild unchanged DOM subtrees.
const lastRenderKeys = Object.create(null);
function renderChanged(key, value) {
  const sig = JSON.stringify(value);
  if (lastRenderKeys[key] === sig) return false;
  lastRenderKeys[key] = sig;
  return true;
}

function renderState() {
  if (!appState) return;

  // Settings sync
  const urlInput = document.getElementById("input-bridge-url");
  if (document.activeElement !== urlInput) {
    urlInput.value = appState.bridgeUrl || "";
  }
  syncQuickToggle("btn-toggle-island", appState.settings?.islandEnabled !== false, "灵动岛");
  syncQuickToggle("btn-toggle-pet", appState.settings?.petEnabled !== false, "Gemini-chan 桌宠");
  document.getElementById("chk-thinking").checked = appState.settings?.thinkingDetectEnabled !== false;
  document.getElementById("chk-notify").checked = appState.settings?.notificationsEnabled !== false;
  document.getElementById("chk-metrics").checked = appState.settings?.metricsEnabled !== false;
  applyTheme(appState.settings?.theme || "auto");

  // Hero status
  document.getElementById("hero-status-text").textContent = appState.petMessage || "";

  const chip = document.getElementById("status-chip");
  const chipLabel = document.getElementById("status-chip-label");
  chip.className = "status-chip";
  if (!appState.connected) {
    chip.classList.add("err");
    chipLabel.textContent = "后端离线";
  } else if (!appState.authenticated) {
    chip.classList.add("warn");
    chipLabel.textContent = "待登录";
  } else {
    chip.classList.add("ok");
    const execMode = getExecutionMode(appState.status);
    chipLabel.textContent =
      execMode === "unattended"
        ? "已连接 · 无人值守"
        : execMode === "sota"
        ? "已连接 · SOTA"
        : "已连接";
  }

  document.getElementById("btn-logout").classList.toggle("hidden", !appState.authenticated);
  document.getElementById("offline-view").classList.toggle("hidden", appState.connected);
  document.getElementById("login-view").classList.toggle("hidden", !appState.connected || appState.authenticated);
  document.getElementById("console-view").classList.toggle("hidden", !appState.connected || !appState.authenticated);

  if (!appState.connected) {
    document.getElementById("offline-msg").textContent =
      appState.error || `无法连接 ${appState.bridgeUrl}，请确认 cyrene-bridge.exe 已启动。`;
    return;
  }
  if (!appState.authenticated) return;

  // Tab badges
  const approvals = appState.approvals || [];
  const aprBadge = document.getElementById("badge-approvals");
  aprBadge.textContent = String(approvals.length);
  aprBadge.classList.toggle("hidden", approvals.length === 0);

  const runningCount = (appState.jobs || []).filter((j) => j.status === "running").length;
  const jobBadge = document.getElementById("badge-jobs");
  jobBadge.textContent = String(runningCount);
  jobBadge.classList.toggle("hidden", runningCount === 0);

  // Execution mode card sync (standard / sota / unattended)
  renderExecutionMode(appState.status);

  const workspaces = appState.status?.workspaces || [];
  const connections = appState.status?.connections || [];
  const jobs = appState.jobs || [];

  if (renderChanged("approvals", approvals)) renderApprovals(approvals);
  if (renderChanged("pairing", [appState.status?.pairing, appState.status?.public_url, appState.status?.local_url])) {
    renderPairing(appState.status);
  }
  if (renderChanged("connections", connections)) renderConnections(connections);
  if (renderChanged("workspaces", workspaces)) {
    renderWorkspaces(workspaces);
    syncAuditWorkspaceFilter(workspaces);
  }
  if (renderChanged("selectors", [workspaces, connections])) {
    syncGitAndEnvWorkspaceSelectors(workspaces);
  }
  if (renderChanged("policies", [appState.status?.policies, workspaces, connections])) renderPolicies(appState.status);
  if (renderChanged("jobs", jobs)) renderJobs(jobs);
}

function renderApprovals(list) {
  const el = document.getElementById("approvals-list");
  if (!list.length) {
    el.innerHTML = `<div class="card muted small">暂无待审批请求。</div>`;
    return;
  }
  const batchBar =
    list.length >= 2
      ? `
      <div class="card-head" style="padding:6px 8px;border-radius:10px;background:rgba(99,102,241,0.12);border:1px solid rgba(129,140,248,0.28);">
        <span class="small" style="font-weight:600;">共 ${list.length} 项待审批</span>
        <div style="display:flex;gap:6px;">
          <button class="btn btn-primary btn-sm" type="button" data-batch-decide="allow_once">全部允许 (${list.length})</button>
          <button class="btn btn-danger btn-sm" type="button" data-batch-decide="deny">全部拒绝</button>
        </div>
      </div>
    `
      : "";
  el.innerHTML = batchBar + list
    .map((a) => {
      const btns = (a.allow_options || ["allow_once", "deny"])
        .map((opt) => {
          const cls =
            opt === "deny" || opt === "cancel"
              ? "btn-danger"
              : opt === "allow_once"
              ? "btn-primary"
              : "btn-secondary";
          return `<button class="btn ${cls} btn-sm" data-decide="${esc(a.id)}" data-opt="${esc(opt)}">${esc(decisionLabel(opt))}</button>`;
        })
        .join("");

      const detail = a.command
        ? `<div class="code-box" style="display:flex;align-items:flex-start;justify-content:space-between;gap:8px;"><span style="word-break:break-all;">$ ${esc(a.command)}</span><button class="ghost-btn" type="button" style="flex-shrink:0;padding:2px 6px;font-size:10.5px;" data-copy-cmd="${esc(a.command)}">复制</button></div>`
        : a.diff
        ? `<div class="code-box">${fmtDiff(a.diff)}</div>`
        : "";

      const expSec = a.expires_at ? Math.max(0, Math.floor(Number(a.expires_at) - Date.now() / 1000)) : 0;
      const expText = expSec > 0
        ? `剩 ${Math.floor(expSec / 60)}m${String(expSec % 60).padStart(2, "0")}s`
        : `截止 ${fmtTime(a.expires_at)}`;

      return `
        <div class="card approval-card">
          <div class="card-head">
            <div style="display:flex;align-items:center;gap:6px;flex-wrap:wrap;">
              <strong>${esc(a.action)}</strong>
              <span class="pill-badge">${esc(a.workspace_id || "-")}</span>
              <span class="pill-badge ${esc(a.risk || "unknown")}">${esc(a.risk || "ask")}</span>
            </div>
            <span class="muted small mono">${esc(expText)}</span>
          </div>
          ${a.impact ? `<div class="small">${esc(a.impact)}</div>` : ""}
          ${detail}
          <div style="display:flex;flex-wrap:wrap;gap:6px;">${btns}</div>
        </div>
      `;
    })
    .join("");

  el.querySelectorAll("[data-copy-cmd]").forEach((btn) => {
    btn.addEventListener("click", () => {
      navigator.clipboard.writeText(btn.getAttribute("data-copy-cmd") || "").then(() => {
        showToast("已复制命令");
      });
    });
  });

  el.querySelectorAll("[data-batch-decide]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const decision = btn.getAttribute("data-batch-decide");
      const ids = list.map((a) => a.id).filter(Boolean);
      el.querySelectorAll("[data-batch-decide]").forEach((b) => (b.disabled = true));
      try {
        const res = await rpc({ type: "APPROVAL_DECIDE_BATCH", ids, decision });
        showToast(decision === "deny" ? `已批量拒绝 ${res?.ok ?? ids.length} 项` : `已批量允许 ${res?.ok ?? ids.length} 项`);
      } catch (err) {
        showToast(`批量审批失败：${err.message}`);
        el.querySelectorAll("[data-batch-decide]").forEach((b) => (b.disabled = false));
      }
    });
  });

  el.querySelectorAll("[data-decide]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      btn.disabled = true;
      try {
        await rpc({
          type: "APPROVAL_DECIDE",
          id: btn.getAttribute("data-decide"),
          decision: btn.getAttribute("data-opt"),
        });
        showToast("已提交审批结果");
      } catch (err) {
        showToast(`失败：${err.message}`);
        btn.disabled = false;
      }
    });
  });
}

function renderPairing(status) {
  const open = Boolean(status?.pairing?.open);
  const btn = document.getElementById("btn-toggle-pairing");
  btn.textContent = open ? "关闭配对窗口" : "开启配对窗口";
  btn.className = `btn btn-sm ${open ? "btn-danger" : "btn-primary"}`;

  const until = status?.pairing?.open_until;
  document.getElementById("pairing-status-text").textContent = open
    ? `已开启 · 截止 ${fmtTime(until)}`
    : "已关闭";

  const pending = status?.pairings || [];
  const box = document.getElementById("pending-pairings");
  if (!pending.length) {
    box.innerHTML = "";
    return;
  }
  box.innerHTML = pending
    .map(
      (p) => `
      <div class="card-head" style="padding-top:6px;border-top:1px solid var(--border);">
        <div class="small">
          <div>待确认配对 · <code>${esc(shortId(p.id))}</code></div>
          <div class="muted">${esc(p.client_name || "MCP Client")} · 过期 ${fmtTime(p.expires_at)}</div>
        </div>
        <button class="btn btn-danger btn-sm" data-reject-pair="${esc(p.id)}">拒绝</button>
      </div>
    `
    )
    .join("");

  box.querySelectorAll("[data-reject-pair]").forEach((b) => {
    b.addEventListener("click", () => {
      rpc({ type: "PAIRING_REJECT", id: b.getAttribute("data-reject-pair") })
        .then(() => showToast("已拒绝该配对请求"))
        .catch((e) => showToast(e.message));
    });
  });
}

function renderConnections(conns) {
  document.getElementById("conn-count").textContent = `${conns.length} 个`;
  const el = document.getElementById("connections-list");
  if (!conns.length) {
    el.innerHTML = `<div class="muted small">暂无已配对客户端。</div>`;
    return;
  }
  el.innerHTML = conns
    .map(
      (c) => `
      <div class="card-head" style="padding:6px 0;border-bottom:1px solid var(--border);">
        <div>
          <div style="display:flex;align-items:center;gap:6px;">
            <strong>${esc(c.client_name || "Gemini / MCP")}</strong>
            <span class="id-chip mono" data-copy="${esc(c.id)}" title="点击复制完整连接 ID"><span>${esc(shortId(c.id))}</span>${ICO.copy}</span>
          </div>
          <div class="muted small">连接于 ${fmtTime(c.first_seen || c.created_at)}${c.last_seen && c.last_seen !== c.first_seen ? ` · 活跃 ${fmtTime(c.last_seen)}` : ""}</div>
        </div>
        <button class="btn btn-danger btn-sm" data-revoke-conn="${esc(c.id)}">撤销</button>
      </div>
    `
    )
    .join("");

  bindCopyChips(el);
  el.querySelectorAll("[data-revoke-conn]").forEach((btn) => {
    btn.addEventListener("click", () => {
      if (!confirm("撤销此连接并终止其运行中的命令？")) return;
      rpc({ type: "REVOKE_CONNECTION", connection_id: btn.getAttribute("data-revoke-conn") })
        .then(() => showToast("已撤销连接"))
        .catch((e) => showToast(e.message));
    });
  });
}

function renderWorkspaces(list) {
  const el = document.getElementById("workspaces-list");
  if (!list.length) {
    el.innerHTML = `<div class="muted small">尚未注册工作区。</div>`;
    return;
  }
  el.innerHTML = list
    .map(
      (w) => {
        const gitBadge = w.git_repo && w.git_branch
          ? `<button class="git-branch-pill" type="button" data-open-git-ws="${esc(w.id)}" title="查看 ${esc(w.id)} 的 Git 分支与提交"><span>${esc(w.git_branch)}</span>${w.git_dirty > 0 ? `<span style="opacity:.8;">·${w.git_dirty}</span>` : ""}</button>`
          : "";
        return `
      <div style="padding:6px 0;border-bottom:1px solid var(--border);">
        <div class="card-head">
          <div style="display:flex;align-items:center;gap:6px;flex-wrap:wrap;">
            <strong>${esc(w.id)}</strong>
            ${w.is_default ? `<span class="pill-badge ok">默认</span>` : ""}
            ${gitBadge}
          </div>
          <div class="ws-actions">
            ${!w.is_default ? `<button class="ghost-btn" data-set-default-ws="${esc(w.id)}" data-ws-path="${esc(w.path)}">设为默认</button>` : ""}
            <button class="ghost-btn" style="color:#f87171;" data-remove-ws="${esc(w.id)}" title="移除此工作区注册（不删除磁盘文件）">移除</button>
          </div>
        </div>
        <div class="mono small muted" style="word-break:break-all;cursor:pointer;" data-copy-path="${esc(w.path)}" title="点击复制路径">${esc(w.path)}</div>
      </div>
    `;
      }
    )
    .join("");

  el.querySelectorAll("[data-set-default-ws]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const id = btn.getAttribute("data-set-default-ws");
      const path = btn.getAttribute("data-ws-path");
      rpc({ type: "SET_DEFAULT_WORKSPACE", id, path })
        .then(() => showToast(`已设 ${id} 为默认工作区`))
        .catch((e) => showToast(`切换失败：${e.message}`));
    });
  });

  el.querySelectorAll("[data-remove-ws]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const id = btn.getAttribute("data-remove-ws");
      if (!confirm(`移除工作区「${id}」？（不删除本地文件）`)) return;
      rpc({ type: "REMOVE_WORKSPACE", id })
        .then(() => showToast(`已移除工作区 ${id}`))
        .catch((e) => showToast(`移除失败：${e.message}`));
    });
  });

  el.querySelectorAll("[data-copy-path]").forEach((node) => {
    node.addEventListener("click", () => {
      navigator.clipboard.writeText(node.getAttribute("data-copy-path") || "").then(() => {
        showToast("已复制工作区路径");
      });
    });
  });

  el.querySelectorAll("[data-open-git-ws]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const wsId = btn.getAttribute("data-open-git-ws");
      switchPermSubTab("git", wsId);
    });
  });
}

let activePermSubTab = "ws-perms";

function syncSelectOptions(id, items, { emptyLabel, allLabel, defaultValue } = {}) {
  const sel = document.getElementById(id);
  if (!sel) return;
  const prev = sel.value;
  let html = "";
  if (allLabel !== undefined) {
    html =
      `<option value="">${esc(allLabel)}</option>` +
      items.map((it) => `<option value="${esc(it.value)}">${esc(it.label)}</option>`).join("");
  } else if (items.length) {
    html = items.map((it) => `<option value="${esc(it.value)}">${esc(it.label)}</option>`).join("");
  } else {
    html = `<option value="">${esc(emptyLabel || "无")}</option>`;
  }
  if (sel.innerHTML !== html) {
    sel.innerHTML = html;
  }
  if (prev && items.some((it) => it.value === prev)) {
    sel.value = prev;
  } else if (allLabel !== undefined) {
    sel.value = "";
  } else if (defaultValue) {
    sel.value = defaultValue;
  }
}

function syncGitAndEnvWorkspaceSelectors(workspaces) {
  const wsItems = workspaces.map((w) => ({ value: w.id, label: w.id }));
  const defWs = workspaces.find((w) => w.is_default)?.id || workspaces[0]?.id || "";
  syncSelectOptions("git-ws-select", wsItems, { emptyLabel: "无工作区", defaultValue: defWs });
  syncSelectOptions("env-scope", wsItems, { allLabel: "全局" });
  syncSelectOptions("trash-ws-select", wsItems, { allLabel: "全部工作区" });
  syncSelectOptions("prefix-ws-select", wsItems, { emptyLabel: "无工作区", defaultValue: defWs });
  syncSelectOptions("tasks-ws-select", wsItems, { emptyLabel: "无工作区", defaultValue: defWs });

  const conns = appState?.status?.connections || [];
  const connItems = conns.map((c) => ({
    value: c.id,
    label: `${c.client_name || "MCP"} (${shortId(c.id)})`,
  }));
  syncSelectOptions("prefix-conn-select", connItems, {
    emptyLabel: "无连接",
    defaultValue: conns[0]?.id || "",
  });
}

function switchPermSubTab(name, focusWsId) {
  activePermSubTab = name;
  document.querySelectorAll("#perm-sub-seg .sub-seg-btn").forEach((b) => {
    b.classList.toggle("active", b.getAttribute("data-subtab") === name);
  });
  document.querySelectorAll("#tab-permissions .sub-pane").forEach((p) => {
    p.classList.toggle("active", p.id === `sub-${name}`);
  });
  if (name === "git") {
    const sel = document.getElementById("git-ws-select");
    if (focusWsId && sel) sel.value = focusWsId;
    loadGitSummary(focusWsId || sel?.value || "");
  } else if (name === "env") {
    loadEnvVars();
  } else if (name === "trash") {
    loadTrash();
  }
}

let activeOverviewSubTab = "ov-main";
function switchOverviewSubTab(name) {
  activeOverviewSubTab = name;
  document.querySelectorAll("#overview-sub-seg .sub-seg-btn").forEach((b) => {
    b.classList.toggle("active", b.getAttribute("data-subtab") === name);
  });
  document.querySelectorAll("#tab-overview .sub-pane").forEach((p) => {
    p.classList.toggle("active", p.id === `sub-${name}`);
  });
}

let activeJobsSubTab = "jobs-runs";
function switchJobsSubTab(name) {
  activeJobsSubTab = name;
  document.querySelectorAll("#jobs-sub-seg .sub-seg-btn").forEach((b) => {
    b.classList.toggle("active", b.getAttribute("data-subtab") === name);
  });
  document.querySelectorAll("#tab-jobs .sub-pane").forEach((p) => {
    p.classList.toggle("active", p.id === `sub-${name}`);
  });
  if (name === "jobs-prefixes") loadPrefixes();
  if (name === "jobs-tasks") loadTasks();
}

async function loadTrash() {
  const el = document.getElementById("trash-list");
  if (!el) return;
  const wsId = document.getElementById("trash-ws-select")?.value || "";
  el.innerHTML = `<div class="muted small">加载中…</div>`;
  try {
    const data = await rpc({ type: "TRASH_LIST", workspace_id: wsId });
    const entries = data?.entries || [];
    if (!entries.length) {
      el.innerHTML = `<div class="muted small">回收站为空。</div>`;
      return;
    }
    el.innerHTML = entries
      .map(
        (t) => `
      <div class="trash-row">
        <div class="trash-meta">
          <div class="mono trash-path">${esc(t.orig_path)}</div>
          <div class="muted small">${esc(t.workspace_id)} · ${fmtTime(t.deleted_at)}</div>
        </div>
        <button class="btn btn-secondary btn-sm" type="button" data-restore-trash="${esc(t.id)}">还原</button>
      </div>
    `
      )
      .join("");

    el.querySelectorAll("[data-restore-trash]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        btn.disabled = true;
        try {
          const res = await rpc({ type: "TRASH_RESTORE", id: btn.getAttribute("data-restore-trash") });
          showToast(`已还原：${res?.restored || ""}`);
          loadTrash();
        } catch (err) {
          showToast(`还原失败：${err.message}`);
          btn.disabled = false;
        }
      });
    });
  } catch (err) {
    el.innerHTML = `<div class="err-banner">加载失败：${esc(err.message)}</div>`;
  }
}

async function loadGitSummary(wsId) {
  const el = document.getElementById("git-summary-body");
  if (!el) return;
  el.innerHTML = `<div class="muted small">正在读取仓库状态…</div>`;
  try {
    const data = await rpc({ type: "GIT_SUMMARY", workspace_id: wsId || "" });
    renderGitSummary(data);
  } catch (err) {
    el.innerHTML = `<div class="err-banner">读取失败：${esc(err.message)}</div>`;
  }
}

function renderGitSummary(d) {
  const el = document.getElementById("git-summary-body");
  if (!el) return;
  if (!d || !d.is_repo) {
    el.innerHTML = `<div class="muted small">当前工作区不是 Git 仓库。</div>`;
    return;
  }
  const ab =
    d.ahead || d.behind
      ? `<span class="pill-badge">${d.ahead ? `↑${d.ahead}` : ""}${d.ahead && d.behind ? " " : ""}${d.behind ? `↓${d.behind}` : ""}</span>`
      : "";
  const dirtyPill =
    d.dirty_count > 0
      ? `<span class="pill-badge warn">${d.dirty_count} 个变更</span>`
      : `<span class="pill-badge ok">工作树干净</span>`;

  const fileRows = [
    ...(d.staged || []).map((f) => `<div class="git-file-row"><span class="git-status-tag staged" title="已暂存">S</span><span class="mono">${esc(f)}</span></div>`),
    ...(d.modified || []).map((f) => `<div class="git-file-row"><span class="git-status-tag modified" title="已修改">M</span><span class="mono">${esc(f)}</span></div>`),
    ...(d.untracked || []).map((f) => `<div class="git-file-row"><span class="git-status-tag untracked" title="未跟踪">?</span><span class="mono">${esc(f)}</span></div>`),
  ];

  const commitsHTML = (d.commits || []).length
    ? d.commits
        .map(
          (c) => `
        <div class="git-commit-row">
          <div class="git-commit-top">
            <span class="git-hash">${esc(c.hash)}</span>
            <span class="git-subject" title="${esc(c.subject)}">${esc(c.subject)}</span>
          </div>
          <div class="muted small">${esc(c.author)} · ${esc(c.rel_date)}</div>
        </div>
      `
        )
        .join("")
    : `<div class="muted small">暂无提交记录。</div>`;

  el.innerHTML = `
    <div class="git-meta-bar">
      <span class="git-branch-pill" style="cursor:default;">${esc(d.branch || "HEAD")}</span>
      ${d.upstream ? `<span class="muted small mono">→ ${esc(d.upstream)}</span>` : ""}
      ${ab}
      ${dirtyPill}
    </div>
    ${fileRows.length ? `<div class="git-section-title">未提交变更（${fileRows.length}）</div><div class="stack" style="gap:4px;">${fileRows.join("")}</div>` : ""}
    <div class="git-section-title">最近提交</div>
    <div class="stack" style="gap:5px;">${commitsHTML}</div>
  `;
}

async function loadEnvVars() {
  const el = document.getElementById("env-list");
  if (!el) return;
  try {
    const data = await rpc({ type: "ENV_LIST" });
    renderEnvVars(data?.vars || []);
  } catch (err) {
    el.innerHTML = `<div class="err-banner">加载失败：${esc(err.message)}</div>`;
  }
}

function renderEnvVars(vars) {
  const el = document.getElementById("env-list");
  if (!el) return;
  if (!vars.length) {
    el.innerHTML = `<div class="muted small">暂无环境变量（自动脱敏注入）。</div>`;
    return;
  }
  el.innerHTML = vars
    .map(
      (v) => `
      <div class="env-row">
        <div class="env-info">
          <div class="env-key-line">
            <strong class="mono small">${esc(v.key)}</strong>
            <span class="pill-badge${v.scope ? "" : " ok"}">${v.scope ? esc(v.scope) : "全局"}</span>
          </div>
          <div class="env-masked mono">${esc(v.masked || "••••••••")}</div>
        </div>
        <button class="btn btn-danger btn-sm" type="button" data-del-env-scope="${esc(v.scope)}" data-del-env-key="${esc(v.key)}">删除</button>
      </div>
    `
    )
    .join("");

  el.querySelectorAll("[data-del-env-key]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const scope = btn.getAttribute("data-del-env-scope") || "";
      const key = btn.getAttribute("data-del-env-key") || "";
      try {
        await rpc({ type: "ENV_DELETE", scope, key });
        showToast(`已删除 ${key}`);
        loadEnvVars();
      } catch (err) {
        showToast(`删除失败：${err.message}`);
      }
    });
  });
}

function renderPolicies(status) {
  const el = document.getElementById("policies-list");
  const conns = status?.connections || [];
  const workspaces = status?.workspaces || [];
  const rawPolicies = status?.policies;

  if (!conns.length || !workspaces.length) {
    el.innerHTML = `<div class="card muted small">请先完成设备配对并注册工作区。</div>`;
    return;
  }

  const policyMap = new Map();
  if (Array.isArray(rawPolicies)) {
    for (const p of rawPolicies) {
      policyMap.set(`${p.connection_id}::${p.workspace_id}`, p);
    }
  } else if (rawPolicies && typeof rawPolicies === "object") {
    for (const [connId, list] of Object.entries(rawPolicies)) {
      if (!Array.isArray(list)) continue;
      for (const p of list) {
        policyMap.set(`${p.connection_id || connId}::${p.workspace_id}`, p);
      }
    }
  }

  const cards = [];
  const totalPairs = conns.length * workspaces.length;
  for (const c of conns) {
    for (const w of workspaces) {
      const key = `${c.id}::${w.id}`;
      const p = policyMap.get(key);
      const rev = p?.revision || 0;
      const isOpen = totalPairs <= 2 || expandedPolicyKeys.has(key);

      const rows = PERMS.map((pm) => {
        const cur = p?.[pm.key] || p?.permissions?.[pm.key] || "deny";
        const options = pm.canAllow ? ["deny", "ask", "allow"] : ["deny", "ask"];
        const labels = { deny: "拒绝", ask: "询问", allow: "允许" };
        const segs = options
          .map(
            (opt) => `
            <button
              class="seg-btn ${cur === opt ? `active-${opt}` : ""}"
              data-grant-conn="${esc(c.id)}"
              data-grant-ws="${esc(w.id)}"
              data-grant-perm="${esc(pm.key)}"
              data-grant-dec="${opt}"
            >${labels[opt]}</button>
          `
          )
          .join("");
        return `
          <div class="perm-row">
            <span class="perm-name">${esc(pm.label)} ${!pm.canAllow ? `<span title="高危操作最高为询问" style="display:inline-flex;">${ICO.lock}</span>` : ""}</span>
            <div class="seg-group">${segs}</div>
          </div>
        `;
      }).join("");

      cards.push(`
        <div class="card">
          <details class="policy-details" data-pol-key="${esc(key)}" ${isOpen ? "open" : ""}>
            <summary class="card-head">
              <div style="display:flex;align-items:center;gap:6px;flex-wrap:wrap;">
                <strong>${esc(w.id)}</strong>
                <span class="id-chip mono" data-copy="${esc(c.id)}" title="复制连接 ID"><span>${esc(shortId(c.id))}</span>${ICO.copy}</span>
                <span class="pill-badge">${rev > 0 ? `策略 v${rev}` : "未授权"}</span>
              </div>
              ${rev > 0 ? `<button class="btn btn-danger btn-sm" data-revoke-pol-conn="${esc(c.id)}" data-revoke-pol-ws="${esc(w.id)}">清空</button>` : ""}
            </summary>
            <div class="policy-presets">
              <span class="muted small">快捷预设：</span>
              <button class="ghost-btn" type="button" data-pol-preset="readonly" data-grant-conn="${esc(c.id)}" data-grant-ws="${esc(w.id)}">只读</button>
              <button class="ghost-btn" type="button" data-pol-preset="dev" data-grant-conn="${esc(c.id)}" data-grant-ws="${esc(w.id)}">标准开发</button>
            </div>
            <div>${rows}</div>
          </details>
        </div>
      `);
    }
  }

  el.innerHTML = cards.join("");
  bindCopyChips(el);

  el.querySelectorAll(".policy-details").forEach((det) => {
    det.addEventListener("toggle", () => {
      const k = det.getAttribute("data-pol-key");
      if (!k) return;
      if (det.open) expandedPolicyKeys.add(k);
      else expandedPolicyKeys.delete(k);
    });
  });

  el.querySelectorAll("[data-pol-preset]").forEach((btn) => {
    btn.addEventListener("click", async () => {
      const preset = btn.getAttribute("data-pol-preset");
      const connection_id = btn.getAttribute("data-grant-conn");
      const workspace_id = btn.getAttribute("data-grant-ws");
      const plan =
        preset === "readonly"
          ? { read: "allow", write: "deny", delete: "deny", push: "deny", command: "deny" }
          : { read: "allow", write: "allow", delete: "ask", push: "ask", command: "ask" };
      btn.disabled = true;
      try {
        for (const [permission, decision] of Object.entries(plan)) {
          await rpc({ type: "POLICY_GRANT", connection_id, workspace_id, permission, decision });
        }
        showToast(preset === "readonly" ? "已应用「只读」预设" : "已应用「标准开发」预设");
      } catch (e) {
        showToast(`应用失败：${e.message}`);
      } finally {
        btn.disabled = false;
      }
    });
  });

  el.querySelectorAll("[data-grant-perm]").forEach((btn) => {
    btn.addEventListener("click", () => {
      rpc({
        type: "POLICY_GRANT",
        connection_id: btn.getAttribute("data-grant-conn"),
        workspace_id: btn.getAttribute("data-grant-ws"),
        permission: btn.getAttribute("data-grant-perm"),
        decision: btn.getAttribute("data-grant-dec"),
      })
        .then(() => showToast("权限策略已更新"))
        .catch((e) => showToast(`更新失败：${e.message}`));
    });
  });

  el.querySelectorAll("[data-revoke-pol-conn]").forEach((btn) => {
    btn.addEventListener("click", () => {
      if (!confirm("撤销此工作区的所有权限？")) return;
      rpc({
        type: "POLICY_REVOKE",
        connection_id: btn.getAttribute("data-revoke-pol-conn"),
        workspace_id: btn.getAttribute("data-revoke-pol-ws"),
      })
        .then(() => showToast("已清空该工作区授权"))
        .catch((e) => showToast(e.message));
    });
  });
}

function renderJobs(jobs) {
  const el = document.getElementById("jobs-list");
  if (!jobs.length) {
    el.innerHTML = `<div class="card muted small">暂无命令记录。</div>`;
    return;
  }
  el.innerHTML = jobs
    .slice(0, 30)
    .map((j) => {
      const isRun = j.status === "running";
      const isOpen = openLogJobId === j.id;
      return `
        <div class="card">
          <div class="card-head">
            <div style="display:flex;align-items:center;gap:6px;">
              <span class="pill-badge ${esc(j.status)}">${esc(j.status)}</span>
              <span class="pill-badge">${esc(j.workspace_id)}</span>
              ${j.exit_code !== undefined && j.exit_code !== null ? `<span class="muted small">exit ${j.exit_code}</span>` : ""}
            </div>
            <span class="audit-time">${fmtTime(j.started_at)}</span>
          </div>
          <div class="code-box">$ ${esc(j.command)}</div>
          <div style="display:flex;gap:6px;justify-content:flex-end;">
            <button class="btn btn-secondary btn-sm" data-job-log="${esc(j.id)}">${isOpen ? "收起输出" : "查看输出"}</button>
            ${isRun ? `<button class="btn btn-danger btn-sm" data-job-stop="${esc(j.id)}">停止</button>` : ""}
          </div>
          <div class="code-box ${isOpen ? "" : "hidden"}" id="job-log-${esc(j.id)}">${isOpen ? esc(openLogJobText || "加载输出中…") : ""}</div>
        </div>
      `;
    })
    .join("");

  el.querySelectorAll("[data-job-stop]").forEach((b) => {
    b.addEventListener("click", () => {
      rpc({ type: "JOB_STOP", id: b.getAttribute("data-job-stop") })
        .then(() => showToast("已发送停止信号"))
        .catch((e) => showToast(e.message));
    });
  });

  el.querySelectorAll("[data-job-log]").forEach((b) => {
    b.addEventListener("click", async () => {
      const id = b.getAttribute("data-job-log");
      const box = document.getElementById(`job-log-${id}`);
      if (!box.classList.contains("hidden")) {
        openLogJobId = "";
        openLogJobText = "";
        box.classList.add("hidden");
        b.textContent = "查看输出";
        return;
      }
      openLogJobId = id;
      openLogJobText = "加载输出中…";
      b.textContent = "收起输出";
      box.classList.remove("hidden");
      box.textContent = openLogJobText;
      try {
        const log = await rpc({ type: "JOB_LOG", id });
        const out = [log.stdout, log.stderr ? `[stderr]\n${log.stderr}` : ""]
          .filter(Boolean)
          .join("\n\n");
        openLogJobText = out || "(无输出)";
        if (openLogJobId === id) box.textContent = openLogJobText;
      } catch (e) {
        openLogJobText = `加载失败：${e.message}`;
        if (openLogJobId === id) box.textContent = openLogJobText;
      }
    });
  });
}

function syncAuditWorkspaceFilter(workspaces) {
  const wsItems = workspaces.map((w) => ({ value: w.id, label: w.id }));
  syncSelectOptions("filter-ws", wsItems, { allLabel: "全部工作区" });
}

async function loadAudit() {
  try {
    const data = await rpc({
      type: "AUDIT_LIST",
      workspace_id: document.getElementById("filter-ws").value,
      outcome: document.getElementById("filter-outcome").value,
      tool: document.getElementById("filter-tool").value.trim(),
    });
    auditEntries = data?.entries || [];
    const el = document.getElementById("audit-list");
    if (!auditEntries.length) {
      el.innerHTML = `<div class="muted small" style="padding:8px;">暂无匹配的活动日志。</div>`;
      return;
    }
    el.innerHTML = auditEntries
      .map(
        (e) => `
        <div class="audit-row">
          <div class="audit-top">
            <div class="audit-left">
              <span class="pill-badge ${esc(e.outcome || "")}">${esc(e.outcome || "-")}</span>
              <strong class="mono audit-tool" title="${esc(e.tool || e.action || "-")}">${esc(e.tool || e.action || "-")}</strong>
              ${e.workspace_id ? `<span class="audit-ws" title="${esc(e.workspace_id)}">${esc(e.workspace_id)}</span>` : ""}
            </div>
            <span class="audit-time">${fmtTime(e.at || e.created_at)}</span>
          </div>
          ${e.summary ? `<div class="audit-summary">${esc(e.summary)}</div>` : ""}
        </div>
      `
      )
      .join("");
  } catch (err) {
    showToast(`加载日志失败：${err.message}`);
  }
}

async function loadPrefixes() {
  const conns = appState?.status?.connections || [];
  const workspaces = appState?.status?.workspaces || [];
  const box = document.getElementById("prefixes-list");
  if (!conns.length || !workspaces.length) {
    box.innerHTML = `<div class="muted small">暂无连接或工作区。</div>`;
    return;
  }
  box.innerHTML = `<div class="muted small">加载中…</div>`;
  const rows = [];
  for (const c of conns) {
    for (const w of workspaces) {
      try {
        const res = await rpc({
          type: "PREFIXES_GET",
          connection_id: c.id,
          workspace_id: w.id,
        });
        for (const prefix of res?.prefixes || []) {
          rows.push({ conn: c.id, ws: w.id, prefix });
        }
      } catch {}
    }
  }
  if (!rows.length) {
    box.innerHTML = `<div class="muted small">暂无允许前缀。</div>`;
    return;
  }
  box.innerHTML = rows
    .map(
      (r) => `
      <div class="card-head" style="padding:4px 0;border-bottom:1px solid var(--border);">
        <div class="small">
          <code class="mono">${esc(r.prefix)}</code>
          <span class="muted">(${esc(r.ws)} · ${esc(shortId(r.conn))})</span>
        </div>
        <button class="btn btn-danger btn-sm" data-rm-prefix="${esc(r.prefix)}" data-rm-conn="${esc(r.conn)}" data-rm-ws="${esc(r.ws)}">移除</button>
      </div>
    `
    )
    .join("");

  box.querySelectorAll("[data-rm-prefix]").forEach((b) => {
    b.addEventListener("click", () => {
      rpc({
        type: "PREFIX_REMOVE",
        connection_id: b.getAttribute("data-rm-conn"),
        workspace_id: b.getAttribute("data-rm-ws"),
        prefix: b.getAttribute("data-rm-prefix"),
      })
        .then(() => {
          showToast("已移除命令前缀");
          loadPrefixes();
        })
        .catch((e) => showToast(e.message));
    });
  });
}

async function loadTasks() {
  const box = document.getElementById("tasks-list");
  const wsId = document.getElementById("tasks-ws-select")?.value || "";
  if (!box) return;
  if (!wsId) {
    currentTasksList = [];
    box.innerHTML = `<div class="muted small">请先注册工作区。</div>`;
    return;
  }
  box.innerHTML = `<div class="muted small">加载中…</div>`;
  try {
    const data = await rpc({ type: "TASKS_GET", workspace_id: wsId });
    currentTasksList = Array.isArray(data?.tasks) ? data.tasks : [];
    if (!currentTasksList.length) {
      box.innerHTML = `<div class="muted small">暂无预注册任务。</div>`;
      return;
    }
    box.innerHTML = currentTasksList
      .map(
        (t, idx) => `
      <div class="task-row">
        <div class="task-meta">
          <div><strong class="mono">${esc(t.name)}</strong> ${t.description ? `<span class="muted small">· ${esc(t.description)}</span>` : ""}</div>
          <div class="mono small muted" style="word-break:break-all;">$ ${esc((t.argv || []).join(" "))}</div>
        </div>
        <button class="btn btn-danger btn-sm" type="button" data-del-task="${idx}">删除</button>
      </div>
    `
      )
      .join("");

    box.querySelectorAll("[data-del-task]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        const idx = Number(btn.getAttribute("data-del-task"));
        const next = currentTasksList.filter((_, i) => i !== idx);
        try {
          await rpc({ type: "TASKS_SET", workspace_id: wsId, tasks: next });
          showToast("已删除任务");
          loadTasks();
        } catch (err) {
          showToast(`删除失败：${err.message}`);
        }
      });
    });
  } catch (err) {
    box.innerHTML = `<div class="err-banner">加载失败：${esc(err.message)}</div>`;
  }
}

function bindCopyChips(container) {
  container.querySelectorAll("[data-copy]").forEach((chip) => {
    chip.addEventListener("click", () => {
      navigator.clipboard.writeText(chip.getAttribute("data-copy")).then(() => {
        showToast("已复制完整连接 ID");
      });
    });
  });
}

// ------------------------------------------------------------------ Event wiring

const tabBar = document.getElementById("tab-bar");
const tabLens = document.getElementById("tab-lens");
const tabBtns = Array.from(document.querySelectorAll(".tab"));
let activeTabIdx = 0;

function selectTab(idx, snapLens = true) {
  const clamped = Math.max(0, Math.min(tabBtns.length - 1, idx));
  const changed = clamped !== activeTabIdx;
  activeTabIdx = clamped;
  tabBtns.forEach((t, i) => t.classList.toggle("active", i === clamped));
  document.querySelectorAll(".tab-pane").forEach((p) => p.classList.remove("active"));
  const target = tabBtns[clamped].getAttribute("data-tab");
  document.getElementById(`tab-${target}`).classList.add("active");
  if (snapLens && tabLens) {
    tabLens.style.transform = `translate3d(${clamped * 100}%, 0, 0)`;
  }
  if (changed && target === "audit") loadAudit();
  if (changed && target === "jobs") {
    if (activeJobsSubTab === "jobs-prefixes") loadPrefixes();
    if (activeJobsSubTab === "jobs-tasks") loadTasks();
  }
}

(() => {
  if (!tabBar || !tabLens || !tabBtns.length) return;
  const PAD = 5;
  let pointerId = null;
  let startX = 0;
  let dragging = false;
  let barRect = null;
  let hoverIdx = 0;

  const idxFromClientX = (clientX) => {
    const innerW = Math.max(1, barRect.width - PAD * 2);
    const slotW = innerW / tabBtns.length;
    const rel = clientX - (barRect.left + PAD);
    return Math.max(0, Math.min(tabBtns.length - 1, Math.floor(rel / slotW)));
  };

  tabBar.addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    pointerId = e.pointerId;
    startX = e.clientX;
    dragging = false;
    barRect = tabBar.getBoundingClientRect();
    hoverIdx = activeTabIdx;
    tabBar.setPointerCapture(pointerId);
  });

  tabBar.addEventListener("pointermove", (e) => {
    if (pointerId === null || e.pointerId !== pointerId) return;
    const dx = e.clientX - startX;
    if (!dragging && Math.abs(dx) > 5) {
      dragging = true;
      tabBar.classList.add("dragging");
    }
    if (!dragging) return;
    const innerW = Math.max(1, barRect.width - PAD * 2);
    const slotW = innerW / tabBtns.length;
    const maxOffset = innerW - slotW;
    const relX = Math.max(0, Math.min(maxOffset, e.clientX - (barRect.left + PAD) - slotW / 2));
    tabLens.style.transform = `translate3d(${relX}px, 0, 0) scale(1.06, 1.09)`;
    hoverIdx = Math.max(0, Math.min(tabBtns.length - 1, Math.round(relX / slotW)));
    if (hoverIdx !== activeTabIdx) {
      selectTab(hoverIdx, false);
    }
  });

  const finishDrag = (e) => {
    if (pointerId === null || e.pointerId !== pointerId) return;
    const wasDragging = dragging;
    const prevIdx = activeTabIdx;
    const finalIdx = wasDragging ? hoverIdx : idxFromClientX(e.clientX);
    dragging = false;
    pointerId = null;
    tabBar.classList.remove("dragging");
    try {
      tabBar.releasePointerCapture(e.pointerId);
    } catch {}
    selectTab(finalIdx, true);
    if (!wasDragging && finalIdx === prevIdx && tabBtns[finalIdx].getAttribute("data-tab") === "audit") {
      loadAudit();
    }
  };

  tabBar.addEventListener("pointerup", finishDrag);
  tabBar.addEventListener("pointercancel", finishDrag);
})();

function setSettingsOpen(open) {
  const drawer = document.getElementById("settings-drawer");
  const btn = document.getElementById("btn-settings");
  drawer.classList.toggle("hidden", !open);
  btn.classList.toggle("active", !!open);
}

document.getElementById("btn-theme-cycle").addEventListener("click", () => {
  const next = (THEME_META[currentThemePref] || THEME_META.auto).next;
  applyTheme(next);
  const btn = document.getElementById("btn-theme-cycle");
  btn.classList.remove("pop");
  void btn.offsetWidth;
  btn.classList.add("pop");
  rpc({ type: "SET_SETTINGS", settings: { theme: next } })
    .then(() => showToast(`已切换为${THEME_META[next].label}主题`))
    .catch((e) => showToast(e.message));
});

document.getElementById("btn-toggle-island").addEventListener("click", () => {
  const next = !(appState?.settings?.islandEnabled !== false);
  syncQuickToggle("btn-toggle-island", next, "灵动岛");
  rpc({ type: "SET_SETTINGS", settings: { islandEnabled: next } })
    .then(() => showToast(next ? "灵动岛已开启" : "灵动岛已关闭"))
    .catch((e) => showToast(e.message));
});

document.getElementById("btn-toggle-pet").addEventListener("click", () => {
  const next = !(appState?.settings?.petEnabled !== false);
  syncQuickToggle("btn-toggle-pet", next, "Gemini-chan 桌宠");
  rpc({ type: "SET_SETTINGS", settings: { petEnabled: next } })
    .then(() => showToast(next ? "Gemini-chan 桌宠已开启" : "Gemini-chan 桌宠已关闭"))
    .catch((e) => showToast(e.message));
});

document.getElementById("btn-refresh").addEventListener("click", () => {
  const btn = document.getElementById("btn-refresh");
  btn.classList.add("spinning");
  rpc({ type: "REFRESH" })
    .then(() => showToast("已刷新"))
    .catch((e) => showToast(e.message))
    .finally(() => setTimeout(() => btn.classList.remove("spinning"), 420));
});

document.getElementById("btn-retry-connect").addEventListener("click", () => {
  rpc({ type: "REFRESH" }).catch(() => {});
});

document.getElementById("btn-settings").addEventListener("click", (e) => {
  e.stopPropagation();
  const drawer = document.getElementById("settings-drawer");
  setSettingsOpen(drawer.classList.contains("hidden"));
});

document.getElementById("btn-close-settings").addEventListener("click", () => {
  setSettingsOpen(false);
});

document.addEventListener("click", (e) => {
  const drawer = document.getElementById("settings-drawer");
  if (!drawer || drawer.classList.contains("hidden")) return;
  if (!drawer.contains(e.target) && !document.getElementById("btn-settings").contains(e.target)) {
    setSettingsOpen(false);
  }
});

document.addEventListener("keydown", (e) => {
  if (e.key === "Escape") setSettingsOpen(false);
});

document.getElementById("btn-logout").addEventListener("click", () => {
  rpc({ type: "LOGOUT" }).then(() => showToast("已退出登录"));
});

document.getElementById("btn-save-url").addEventListener("click", () => {
  const url = document.getElementById("input-bridge-url").value.trim();
  rpc({ type: "SET_BRIDGE_URL", bridgeUrl: url })
    .then(() => showToast("后端地址已保存"))
    .catch((e) => showToast(e.message));
});

["chk-thinking", "chk-metrics", "chk-notify"].forEach((id) => {
  document.getElementById(id).addEventListener("change", () => {
    rpc({
      type: "SET_SETTINGS",
      settings: {
        thinkingDetectEnabled: document.getElementById("chk-thinking").checked,
        metricsEnabled: document.getElementById("chk-metrics").checked,
        notificationsEnabled: document.getElementById("chk-notify").checked,
      },
    }).then(() => showToast("偏好设置已更新"));
  });
});

let selectedUnattendedTTL = 240;
let unattendedTimer = null;
let lastUnattendedExpireRefreshMs = 0;

function getExecutionMode(status) {
  if (status?.execution_mode) return status.execution_mode;
  return status?.sota_mode ? "sota" : "standard";
}

function formatRemaining(untilUnix) {
  const left = Math.max(0, Math.floor(Number(untilUnix || 0) - Date.now() / 1000));
  if (left <= 0) return "即将到期";
  const h = Math.floor(left / 3600);
  const m = Math.floor((left % 3600) / 60);
  const s = left % 60;
  if (h > 0) return `剩余 ${h}h ${String(m).padStart(2, "0")}m`;
  return `剩余 ${m}m ${String(s).padStart(2, "0")}s`;
}

function updateUnattendedCountdown() {
  const el = document.getElementById("unattended-countdown");
  if (!el) return;
  const mode = getExecutionMode(appState?.status);
  const until = Number(appState?.status?.unattended_until || 0);
  if (mode !== "unattended" || !until) {
    el.textContent = "";
    if (unattendedTimer) {
      clearInterval(unattendedTimer);
      unattendedTimer = null;
    }
    return;
  }
  el.textContent = formatRemaining(until);
  const nowMs = Date.now();
  if (until * 1000 <= nowMs && nowMs - lastUnattendedExpireRefreshMs >= 3000) {
    lastUnattendedExpireRefreshMs = nowMs;
    rpc({ type: "REFRESH" }).catch(() => {});
  }
}

function renderExecutionMode(status) {
  const mode = getExecutionMode(status);
  const card = document.getElementById("sota-card");
  const badge = document.getElementById("sota-badge");
  const ttlRow = document.getElementById("unattended-ttl-row");
  const telRow = document.getElementById("unattended-telemetry");
  const desc = document.getElementById("mode-desc");

  card.classList.toggle("active", mode === "sota");
  card.classList.toggle("unattended", mode === "unattended");

  document.querySelectorAll("#mode-segment .mode-btn").forEach((btn) => {
    btn.classList.toggle("active", btn.dataset.mode === mode);
  });
  document.querySelectorAll("#unattended-ttl-row .ttl-chip").forEach((btn) => {
    btn.classList.toggle("active", Number(btn.dataset.ttl) === selectedUnattendedTTL);
  });

  if (mode === "unattended") {
    badge.innerHTML = `${ICO.zap}<span>无人值守</span>`;
    badge.className = "pill-badge warn";
    ttlRow.classList.remove("hidden");
    const stats = status?.unattended_stats;
    if (telRow && stats) {
      telRow.classList.remove("hidden");
      telRow.classList.toggle("warn", stats.fail_streak >= 3 || stats.commands >= stats.max_commands - 10);
      telRow.innerHTML = `<span>命令 <strong class="mono">${stats.commands}/${stats.max_commands}</strong></span><span>连续失败 <strong class="mono">${stats.fail_streak}/${stats.max_failures}</strong></span>`;
    } else if (telRow) {
      telRow.classList.add("hidden");
    }
    desc.innerHTML =
      "自动放行本地操作及 <code>agent/*</code> 推送；主分支与强推仍需确认，到期或连续失败自动切回。";
    updateUnattendedCountdown();
    if (!unattendedTimer) {
      unattendedTimer = setInterval(updateUnattendedCountdown, 1000);
    }
  } else if (mode === "sota") {
    badge.innerHTML = `${ICO.zap}<span>自治中</span>`;
    badge.className = "pill-badge ok";
    ttlRow.classList.add("hidden");
    if (telRow) telRow.classList.add("hidden");
    desc.innerHTML =
      "自动放行写入与安全测试命令，删除、推送及高危命令仍需确认。";
    updateUnattendedCountdown();
  } else {
    badge.textContent = "标准";
    badge.className = "pill-badge hidden";
    ttlRow.classList.add("hidden");
    if (telRow) telRow.classList.add("hidden");
    desc.textContent = "写入、删除、推送与命令均需审批。";
    updateUnattendedCountdown();
  }
}

async function switchExecutionMode(mode, ttlMinutes) {
  try {
    await rpc({
      type: "SET_EXECUTION_MODE",
      mode,
      ttl_minutes: mode === "unattended" ? ttlMinutes || selectedUnattendedTTL : 0,
    });
    const label =
      mode === "unattended"
        ? `已开启无人值守（${Math.round((ttlMinutes || selectedUnattendedTTL) / 60)}h）`
        : mode === "sota"
        ? "已开启 SOTA 自治"
        : "已切回标准模式";
    showToast(label);
  } catch (err) {
    showToast(`切换失败：${err.message}`);
  }
}

document.querySelectorAll("#mode-segment .mode-btn").forEach((btn) => {
  btn.addEventListener("click", () => {
    const mode = btn.dataset.mode || "standard";
    switchExecutionMode(mode, selectedUnattendedTTL);
  });
});

document.querySelectorAll("#unattended-ttl-row .ttl-chip").forEach((btn) => {
  btn.addEventListener("click", () => {
    selectedUnattendedTTL = Number(btn.dataset.ttl) || 240;
    switchExecutionMode("unattended", selectedUnattendedTTL);
  });
});

document.getElementById("login-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const pw = document.getElementById("login-password").value;
  const errEl = document.getElementById("login-error");
  errEl.classList.add("hidden");
  try {
    await rpc({ type: "LOGIN", password: pw });
    document.getElementById("login-password").value = "";
  } catch (err) {
    errEl.textContent = err.message || "密码错误或连接失败";
    errEl.classList.remove("hidden");
  }
});

document.getElementById("btn-toggle-pairing").addEventListener("click", () => {
  const open = Boolean(appState?.status?.pairing?.open);
  rpc({ type: open ? "PAIRING_CLOSE" : "PAIRING_OPEN" })
    .then(() => showToast(open ? "配对窗口已关闭" : "配对窗口已开启"))
    .catch((e) => showToast(e.message));
});

document.getElementById("pairing-approve-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const input = document.getElementById("input-pairing-code");
  const code = input.value.trim();
  if (!code) return;
  try {
    await rpc({ type: "PAIRING_APPROVE", code });
    input.value = "";
    showToast("已批准配对，请前往「权限 & 工作区」授权");
  } catch (err) {
    showToast(`配对失败：${err.message}`);
  }
});

function inferWorkspaceParentDir() {
  const list = appState?.status?.workspaces || [];
  const ref = list.find((w) => w.is_default) || list[0];
  if (!ref?.path) return "";
  const m = String(ref.path).match(/^(.+[\\/])[^\\/]+[\\/]?$/);
  return m ? m[1] : "";
}

document.getElementById("btn-show-add-ws").addEventListener("click", () => {
  const form = document.getElementById("add-ws-form");
  const opening = form.classList.contains("hidden");
  form.classList.toggle("hidden");
  if (opening) {
    const pathInput = document.getElementById("ws-path");
    if (!pathInput.value.trim()) {
      const parentDir = inferWorkspaceParentDir();
      if (parentDir) pathInput.value = parentDir;
    }
    document.getElementById("ws-id").focus();
  }
});
document.getElementById("btn-cancel-ws").addEventListener("click", () => {
  document.getElementById("add-ws-form").classList.add("hidden");
});
document.getElementById("add-ws-form").addEventListener("submit", async (e) => {
  e.preventDefault();
  const id = document.getElementById("ws-id").value.trim();
  const path = document.getElementById("ws-path").value.trim();
  const is_default = document.getElementById("ws-default").checked;
  if (!/^([A-Za-z]:[\\/]|\/)/.test(path)) {
    showToast("请填写本地绝对路径");
    document.getElementById("ws-path").focus();
    return;
  }
  try {
    await rpc({ type: "ADD_WORKSPACE", id, path, is_default });
    document.getElementById("ws-id").value = "";
    document.getElementById("ws-path").value = "";
    document.getElementById("ws-default").checked = false;
    document.getElementById("add-ws-form").classList.add("hidden");
    showToast(`工作区 ${id} 已注册`);
  } catch (err) {
    showToast(`添加失败：${err.message}`);
  }
});

// Overview, Permissions, and Jobs sub-tabs
document.querySelectorAll("#overview-sub-seg .sub-seg-btn").forEach((btn) => {
  btn.addEventListener("click", () => {
    switchOverviewSubTab(btn.getAttribute("data-subtab"));
  });
});
document.querySelectorAll("#perm-sub-seg .sub-seg-btn").forEach((btn) => {
  btn.addEventListener("click", () => {
    switchPermSubTab(btn.getAttribute("data-subtab"));
  });
});
document.querySelectorAll("#jobs-sub-seg .sub-seg-btn").forEach((btn) => {
  btn.addEventListener("click", () => {
    switchJobsSubTab(btn.getAttribute("data-subtab"));
  });
});

document.getElementById("git-ws-select")?.addEventListener("change", (e) => {
  loadGitSummary(e.target.value);
});
document.getElementById("btn-git-refresh")?.addEventListener("click", () => {
  const sel = document.getElementById("git-ws-select");
  loadGitSummary(sel?.value || "");
});

document.querySelectorAll("[data-env-preset]").forEach((btn) => {
  btn.addEventListener("click", () => {
    const keyInput = document.getElementById("env-key");
    const valInput = document.getElementById("env-value");
    if (keyInput) keyInput.value = btn.getAttribute("data-env-preset") || "";
    valInput?.focus();
  });
});

document.getElementById("env-form")?.addEventListener("submit", async (e) => {
  e.preventDefault();
  const scope = document.getElementById("env-scope")?.value || "";
  const key = document.getElementById("env-key")?.value.trim() || "";
  const value = document.getElementById("env-value")?.value || "";
  if (!key || !value) return;
  try {
    await rpc({ type: "ENV_SET", scope, key, value });
    document.getElementById("env-key").value = "";
    document.getElementById("env-value").value = "";
    showToast(`已保存 ${key}（${scope || "全局"}）`);
    loadEnvVars();
  } catch (err) {
    showToast(`保存失败：${err.message}`);
  }
});
document.getElementById("btn-env-refresh")?.addEventListener("click", loadEnvVars);
document.getElementById("trash-ws-select")?.addEventListener("change", loadTrash);
document.getElementById("btn-trash-refresh")?.addEventListener("click", loadTrash);

document.querySelectorAll("[data-prefix-preset]").forEach((btn) => {
  btn.addEventListener("click", () => {
    const input = document.getElementById("prefix-input");
    if (input) {
      input.value = btn.getAttribute("data-prefix-preset") || "";
      input.focus();
    }
  });
});
document.getElementById("prefix-add-form")?.addEventListener("submit", async (e) => {
  e.preventDefault();
  const connection_id = document.getElementById("prefix-conn-select")?.value || "";
  const workspace_id = document.getElementById("prefix-ws-select")?.value || "";
  const prefixInput = document.getElementById("prefix-input");
  const prefix = prefixInput?.value.trim() || "";
  if (!connection_id || !workspace_id || !prefix) {
    showToast("请先选择连接、工作区并填写命令前缀");
    return;
  }
  try {
    await rpc({ type: "PREFIX_ADD", connection_id, workspace_id, prefix });
    prefixInput.value = "";
    showToast(`已添加允许前缀：${prefix}`);
    loadPrefixes();
  } catch (err) {
    showToast(`添加失败：${err.message}`);
  }
});

document.getElementById("tasks-ws-select")?.addEventListener("change", loadTasks);
document.getElementById("btn-tasks-refresh")?.addEventListener("click", loadTasks);
document.getElementById("task-add-form")?.addEventListener("submit", async (e) => {
  e.preventDefault();
  const wsId = document.getElementById("tasks-ws-select")?.value || "";
  const name = document.getElementById("task-name")?.value.trim() || "";
  const cmdLine = document.getElementById("task-cmd")?.value.trim() || "";
  const description = document.getElementById("task-desc")?.value.trim() || "";
  if (!wsId || !name || !cmdLine) return;
  const argv = cmdLine.split(/\s+/).filter(Boolean);
  const next = currentTasksList.filter((t) => t.name !== name).concat([{ name, argv, description }]);
  try {
    await rpc({ type: "TASKS_SET", workspace_id: wsId, tasks: next });
    document.getElementById("task-name").value = "";
    document.getElementById("task-cmd").value = "";
    document.getElementById("task-desc").value = "";
    showToast(`已保存任务：${name}`);
    loadTasks();
  } catch (err) {
    showToast(`保存失败：${err.message}`);
  }
});

document.getElementById("btn-load-prefixes").addEventListener("click", loadPrefixes);
document.getElementById("btn-audit-filter").addEventListener("click", loadAudit);
document.getElementById("btn-audit-export").addEventListener("click", async () => {
  try {
    const { csv } = await rpc({ type: "AUDIT_EXPORT" });
    const blob = new Blob([csv], { type: "text/csv;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `cyrene-bridge-audit-${Date.now()}.csv`;
    a.click();
    URL.revokeObjectURL(url);
  } catch (err) {
    showToast(`导出失败：${err.message}`);
  }
});

// Register side panel presence so Dynamic Island can toggle it open/closed.
try {
  const panelPort = chrome.runtime.connect({ name: "cyrene-sidepanel" });
  panelPort.onMessage.addListener((msg) => {
    if (msg?.type === "CLOSE_SIDEPANEL") {
      window.close();
    }
  });
  chrome.windows?.getCurrent?.().then((w) => {
    if (w?.id) panelPort.postMessage({ type: "SIDEPANEL_HELLO", windowId: w.id });
  }).catch(() => {});
} catch {}

chrome.runtime.onMessage.addListener((msg) => {
  if (msg?.type === "STATE_UPDATE" && msg.state) {
    appState = msg.state;
    renderState();
  }
});

rpc({ type: "REFRESH" })
  .then((st) => {
    appState = st;
    renderState();
  })
  .catch(() => {});
