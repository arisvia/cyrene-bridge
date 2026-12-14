// Cyrene Bridge MV3 Background Service Worker
// Maintains a single shared SSE stream + Bearer/CSRF auth to the local Go backend,
// syncs status/approvals/jobs/live tool activity to the Side Panel and Gemini Web Dynamic Island.

const DEFAULT_BRIDGE_URL = "http://127.0.0.1:20130";
const DEFAULT_SETTINGS = {
  islandEnabled: true,
  petEnabled: true,
  notificationsEnabled: true,
  thinkingDetectEnabled: true,
  metricsEnabled: true,
  theme: "auto",
};

const PAT_LINES = [
  "摸摸头~ 干活更有动力啦！",
  "嘿嘿，正在帮你盯紧工作区~",
  "能量 +100%，随时待命！",
  "有命令需要审批我会第一时间叫你！",
];

let patLineIndex = 0;

let auth = {
  bridgeUrl: DEFAULT_BRIDGE_URL,
  sessionToken: "",
  csrfToken: "",
};

let settings = { ...DEFAULT_SETTINGS };

let state = {
  connected: false,
  authenticated: false,
  error: "",
  bridgeUrl: DEFAULT_BRIDGE_URL,
  settings: { ...DEFAULT_SETTINGS },
  status: null,
  approvals: [],
  jobs: [],
  activity: null, // { tool, phase, project, target, label, mood, active, ts }
  petMood: "sleeping",
  petMessage: "等待连接本地后端…",
  petBubble: "",
  petPulseSeq: 0,
  lastUpdated: 0,
};

let sseAbort = null;
let sseReconnectTimer = null;
let sseBackoffMs = 1500;
let notifiedApprovalIds = new Set();
let moodOverride = null; // { mood, message, bubble, until, active }
let moodTimer = null;
let activitySettleTimer = null;
let lastActivityStartMs = 0;

// ------------------------------------------------------------------ storage

async function loadConfig() {
  const data = await chrome.storage.local.get([
    "bridgeUrl",
    "sessionToken",
    "csrfToken",
    "settings",
  ]);
  auth.bridgeUrl = normalizeUrl(data.bridgeUrl || DEFAULT_BRIDGE_URL);
  auth.sessionToken = data.sessionToken || "";
  auth.csrfToken = data.csrfToken || "";
  settings = { ...DEFAULT_SETTINGS, ...(data.settings || {}) };
  state.bridgeUrl = auth.bridgeUrl;
  state.settings = { ...settings };
}

async function saveAuth() {
  await chrome.storage.local.set({
    bridgeUrl: auth.bridgeUrl,
    sessionToken: auth.sessionToken,
    csrfToken: auth.csrfToken,
  });
}

function normalizeUrl(raw) {
  const s = String(raw || DEFAULT_BRIDGE_URL).trim().replace(/\/+$/, "");
  if (!/^https?:\/\/(127\.0\.0\.1|localhost)(:\d+)?$/i.test(s)) {
    return DEFAULT_BRIDGE_URL;
  }
  return s;
}

// ------------------------------------------------------------------ HTTP API

async function apiFetch(path, options = {}) {
  const method = (options.method || "GET").toUpperCase();
  const headers = { ...(options.headers || {}) };
  if (auth.sessionToken) {
    headers["Authorization"] = `Bearer ${auth.sessionToken}`;
  }
  if (method !== "GET" && method !== "HEAD") {
    headers["Content-Type"] = "application/json";
    if (auth.csrfToken) {
      headers["X-CSRF-Token"] = auth.csrfToken;
    }
  }
  const res = await fetch(`${auth.bridgeUrl}${path}`, {
    method,
    headers,
    body: options.body !== undefined ? JSON.stringify(options.body) : undefined,
    cache: "no-store",
  });
  const text = await res.text();
  let json = null;
  try {
    json = text ? JSON.parse(text) : null;
  } catch {
    json = { raw: text };
  }
  if (!res.ok) {
    const err = new Error(json?.message || json?.error || `HTTP ${res.status}`);
    err.status = res.status;
    err.code = json?.error || "http_error";
    err.payload = json;
    throw err;
  }
  return json;
}

// ------------------------------------------------------------------ tool activity mapping

function describeTool(toolName, target) {
  const t = String(toolName || "");
  const suffix = target ? ` ${target}` : "";
  if (
    t === "read_file" ||
    t === "read_project_files" ||
    t === "read_handoff" ||
    t === "read_image" ||
    t === "list_directory" ||
    t === "list_trash"
  ) {
    return {
      mood: "reading",
      label: "读取文件",
      bubble: `正在读取${suffix || "文件"}…`,
      mutating: false,
    };
  }
  if (
    t === "search_files" ||
    t === "workspace_status" ||
    t === "git_status" ||
    t === "git_log" ||
    t === "git_diff"
  ) {
    return {
      mood: "searching",
      label: "检索代码",
      bubble: `正在检索${suffix || "工作区"}…`,
      mutating: false,
    };
  }
  if (
    t === "write_file" ||
    t === "write_project_files" ||
    t === "apply_patch" ||
    t === "write_handoff" ||
    t === "restore_file" ||
    t === "delete_file"
  ) {
    return {
      mood: "writing",
      label: "修改文件",
      bubble: `正在修改${suffix || "代码"}…`,
      mutating: true,
    };
  }
  if (t === "run_command" || t === "run_task" || t === "git_exec" || t === "stop_command") {
    return {
      mood: "running",
      label: "调用命令",
      bubble: `正在调用${suffix || "命令"}…`,
      mutating: true,
    };
  }
  return {
    mood: "working",
    label: "执行工具",
    bubble: `正在执行 ${t || "工具"}…`,
    mutating: false,
  };
}

// ------------------------------------------------------------------ mood & badge

function setTemporaryMood(mood, message, durationMs = 3500, opts = {}) {
  if (moodTimer) {
    clearTimeout(moodTimer);
    moodTimer = null;
  }
  const bubble = opts.bubble !== undefined ? opts.bubble : message;
  moodOverride = {
    mood,
    message,
    bubble,
    active: Boolean(opts.active),
    until: Date.now() + durationMs,
  };
  if (opts.pulse !== false) {
    state.petPulseSeq += 1;
  }
  updatePetMood();
  broadcastState();
  moodTimer = setTimeout(() => {
    moodTimer = null;
    if (moodOverride && Date.now() >= moodOverride.until - 30) {
      moodOverride = null;
      if (state.activity && Date.now() - state.activity.ts > 2000) {
        state.activity = null;
      }
      updatePetMood();
      broadcastState();
    }
  }, durationMs + 60);
}

function updatePetMood() {
  const pending = state.approvals || [];
  // Pending approvals always take visual priority over casual temporary moods
  // unless the user just patted Gemini-chan.
  if (
    moodOverride &&
    Date.now() < moodOverride.until &&
    (pending.length === 0 || moodOverride.mood === "pat" || moodOverride.mood === "context_warn" || moodOverride.mood === "context_danger")
  ) {
    state.petMood = moodOverride.mood;
    state.petMessage = moodOverride.message;
    state.petBubble = moodOverride.bubble;
    return;
  }
  if (!state.connected) {
    state.petMood = "sleeping";
    state.petMessage = "本地后端未运行";
    state.petBubble = "呼呼… 本地后端还没启动呢";
    return;
  }
  if (!state.authenticated) {
    state.petMood = "idle";
    state.petMessage = "点击登录管理面板";
    state.petBubble = "输入密码登录后就能开始啦";
    return;
  }
  if (pending.length > 0) {
    const highRisk = pending.some(
      (a) => a.risk === "high" || a.risk === "destructive"
    );
    state.petMood = highRisk ? "context_danger" : "context_warn";
    state.petMessage = `${pending.length} 项操作等待确认`;
    state.petBubble = `有 ${pending.length} 项操作等你审批！`;
    return;
  }
  const running = (state.jobs || []).filter((j) => j.status === "running");
  if (running.length > 0) {
    state.petMood = "running";
    state.petMessage = `正在执行 ${running.length} 个命令`;
    state.petBubble = `命令执行中：${running[0].command || "后台任务"}`;
    return;
  }
  state.petMood = "idle";
  const wsCount = state.status?.workspaces?.length || 0;
  const connCount = state.status?.connections?.length || 0;
  state.petMessage = wsCount > 0
    ? `${wsCount} 个工作区 · ${connCount} 个客户端`
    : "尚未注册工作区";
  state.petBubble = "";
}

function updateBadge() {
  const pendingCount = (state.approvals || []).length;
  const runningCount = (state.jobs || []).filter((j) => j.status === "running").length;

  if (!state.connected) {
    chrome.action.setBadgeText({ text: "OFF" });
    chrome.action.setBadgeBackgroundColor({ color: "#64748b" });
    return;
  }
  if (!state.authenticated) {
    chrome.action.setBadgeText({ text: "!" });
    chrome.action.setBadgeBackgroundColor({ color: "#f59e0b" });
    return;
  }
  if (pendingCount > 0) {
    chrome.action.setBadgeText({ text: String(pendingCount) });
    chrome.action.setBadgeBackgroundColor({ color: "#ef4444" });
    return;
  }
  // In SOTA mode, autonomous commands run without user intervention; keep
  // numeric badges strictly for real pending approvals so they are never
  // confused with clickable approvals.
  if (runningCount > 0 && !state.status?.sota_mode) {
    chrome.action.setBadgeText({ text: String(runningCount) });
    chrome.action.setBadgeBackgroundColor({ color: "#3b82f6" });
    return;
  }
  chrome.action.setBadgeText({ text: "" });
}

// Returns true when the user is actively looking at the browser window where
// either the Side Panel is open or the active tab is showing the Dynamic Island.
// In that case OS toast notifications would be redundant noise.
async function isUserViewingBridgeUI() {
  try {
    const win = await chrome.windows.getLastFocused({ populate: true });
    if (!win || !win.focused) return false;
    for (const port of sidepanelPorts) {
      if (!port._windowId || port._windowId === win.id) {
        return true;
      }
    }
    if (settings.islandEnabled !== false) {
      const activeTab = (win.tabs || []).find((t) => t.active);
      if (activeTab?.id) {
        for (const port of islandPorts) {
          if (port.sender?.tab?.id === activeTab.id) {
            return true;
          }
        }
      }
    }
  } catch {
    // Fall through to allow notification if window query fails.
  }
  return false;
}

async function notifyNewApprovals(approvals) {
  const pending = (approvals || []).filter((a) => !a.status || a.status === "pending");
  const currentIds = new Set();
  const newlyArrived = [];
  for (const a of pending) {
    currentIds.add(a.id);
    if (!notifiedApprovalIds.has(a.id)) {
      notifiedApprovalIds.add(a.id);
      newlyArrived.push(a);
    }
  }
  // Clear notifications for any approval that has already been decided or expired
  // so OS notifications stay strictly 1-to-1 with clickable pending approvals.
  for (const id of [...notifiedApprovalIds]) {
    if (!currentIds.has(id)) {
      notifiedApprovalIds.delete(id);
      chrome.notifications.clear(`apr:${id}`).catch(() => {});
    }
  }
  if (currentIds.size === 0) {
    chrome.notifications.clear("apr:batch").catch(() => {});
  }
  if (!settings.notificationsEnabled || newlyArrived.length === 0) return;
  if (await isUserViewingBridgeUI()) return;

  if (newlyArrived.length >= 2) {
    const preview = newlyArrived
      .slice(0, 3)
      .map((a) => (a.command ? a.command : `${a.action} (${a.workspace_id || "workspace"})`))
      .join(" · ");
    chrome.notifications.create("apr:batch", {
      type: "basic",
      iconUrl: chrome.runtime.getURL("assets/icons/icon128.png"),
      title: `Cyrene Bridge · ${pending.length} 项待审批`,
      message: preview.slice(0, 140),
      priority: 2,
    });
    return;
  }

  const a = newlyArrived[0];
  const targetStr = (a.targets || []).join(", ") || a.workspace_id || "workspace";
  const detail = a.command ? a.command : `${a.action} (${targetStr})`;
  chrome.notifications.create(`apr:${a.id}`, {
    type: "basic",
    iconUrl: chrome.runtime.getURL("assets/icons/icon128.png"),
    title: `Cyrene Bridge 待审批 · ${a.action}`,
    message: detail.slice(0, 140),
    priority: 2,
  });
}

// ------------------------------------------------------------------ refresh & SSE

let refreshInFlight = null;

async function refreshAll() {
  if (refreshInFlight) return refreshInFlight;
  refreshInFlight = doRefreshAll().finally(() => {
    refreshInFlight = null;
  });
  return refreshInFlight;
}

async function doRefreshAll() {
  if (!auth.sessionToken) {
    try {
      const res = await fetch(`${auth.bridgeUrl}/`, { cache: "no-store" });
      state.connected = res.ok || res.status === 401;
    } catch {
      state.connected = false;
    }
    state.authenticated = false;
    state.status = null;
    state.approvals = [];
    state.jobs = [];
    state.activity = null;
    state.error = "";
    state.lastUpdated = Date.now();
    updatePetMood();
    updateBadge();
    broadcastState();
    return state;
  }

  try {
    const [statusData, approvalsData, jobsData] = await Promise.all([
      apiFetch("/api/status"),
      apiFetch("/api/approvals"),
      apiFetch("/api/jobs"),
    ]);
    state.connected = true;
    state.authenticated = true;
    state.error = "";
    state.status = statusData;
    state.approvals = approvalsData?.approvals || [];
    state.jobs = jobsData?.jobs || [];
    state.lastUpdated = Date.now();
    notifyNewApprovals(state.approvals);
  } catch (err) {
    if (err.status === 401) {
      state.connected = true;
      state.authenticated = false;
      state.status = null;
      state.approvals = [];
      state.jobs = [];
      state.activity = null;
      state.error = "登录会话已过期，请重新输入面板密码。";
      auth.sessionToken = "";
      auth.csrfToken = "";
      await saveAuth();
      stopSSE();
    } else {
      state.connected = false;
      state.error = `无法连接 ${auth.bridgeUrl}（请确认 cyrene-bridge.exe 已启动）`;
    }
    state.lastUpdated = Date.now();
  }
  updatePetMood();
  updateBadge();
  broadcastState();
  return state;
}

function stopSSE() {
  if (sseReconnectTimer) {
    clearTimeout(sseReconnectTimer);
    sseReconnectTimer = null;
  }
  if (sseAbort) {
    sseAbort.abort();
    sseAbort = null;
  }
}

function scheduleReconnect() {
  if (sseReconnectTimer || !auth.sessionToken) return;
  const delay = sseBackoffMs;
  sseBackoffMs = Math.min(sseBackoffMs * 1.6, 12000);
  sseReconnectTimer = setTimeout(() => {
    sseReconnectTimer = null;
    startSSE();
  }, delay);
}

async function startSSE() {
  stopSSE();
  if (!auth.sessionToken) return;

  const ctrl = new AbortController();
  sseAbort = ctrl;

  try {
    const res = await fetch(`${auth.bridgeUrl}/api/events`, {
      method: "GET",
      headers: {
        Authorization: `Bearer ${auth.sessionToken}`,
        Accept: "text/event-stream",
      },
      cache: "no-store",
      signal: ctrl.signal,
    });

    if (res.status === 401) {
      await refreshAll();
      return;
    }
    if (!res.ok || !res.body) {
      scheduleReconnect();
      return;
    }

    sseBackoffMs = 1500;
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buffer = "";

    while (true) {
      const { value, done } = await reader.read();
      if (done) break;
      buffer += decoder.decode(value, { stream: true });

      let sepIdx;
      while ((sepIdx = buffer.indexOf("\n\n")) !== -1) {
        const block = buffer.slice(0, sepIdx);
        buffer = buffer.slice(sepIdx + 2);
        let eventName = "message";
        const dataLines = [];
        for (const line of block.split(/\r?\n/)) {
          if (line.startsWith(":")) continue; // keepalive comment
          if (line.startsWith("event:")) {
            eventName = line.slice(6).trim();
          } else if (line.startsWith("data:")) {
            dataLines.push(line.slice(5).trim());
          }
        }
        if (dataLines.length > 0) {
          let payload = null;
          const raw = dataLines.join("\n");
          try {
            payload = JSON.parse(raw);
          } catch {
            payload = { raw };
          }
          handleSSEEvent(eventName, payload);
        }
      }
    }
    if (!ctrl.signal.aborted) {
      scheduleReconnect();
    }
  } catch {
    if (!ctrl.signal.aborted) {
      scheduleReconnect();
    }
  }
}

let refreshDebounce = null;
function scheduleRefresh(delayMs = 120) {
  if (refreshDebounce) clearTimeout(refreshDebounce);
  refreshDebounce = setTimeout(() => {
    refreshDebounce = null;
    refreshAll();
  }, delayMs);
}

function handleToolActivity(payload) {
  if (!payload || typeof payload !== "object") return;
  const tool = payload.tool || "";
  const phase = payload.phase || "start";
  const target = payload.target || "";
  const project = payload.project || "";
  const info = describeTool(tool, target);

  if (activitySettleTimer) {
    clearTimeout(activitySettleTimer);
    activitySettleTimer = null;
  }

  if (phase === "start") {
    lastActivityStartMs = Date.now();
    state.activity = {
      tool,
      phase: "start",
      project,
      target,
      label: info.label,
      mood: info.mood,
      active: true,
      ts: lastActivityStartMs,
    };
    const quietSota = Boolean(state.status?.sota_mode);
    setTemporaryMood(info.mood, info.bubble, 12000, { active: true, pulse: !quietSota });
    return;
  }

  if (phase === "error") {
    state.activity = {
      tool,
      phase: "error",
      project,
      target,
      label: `${info.label}失败`,
      mood: "error",
      active: false,
      ts: Date.now(),
    };
    setTemporaryMood("error", `${info.label}遇到了一点问题…`, 3600, { active: false });
    if (info.mutating) scheduleRefresh(180);
    return;
  }

  // phase === "done": let fast tool calls hold their active pose briefly (~900ms)
  // before transitioning to "thinking" so Gemini-chan feels lively rather than flickering.
  const elapsed = Date.now() - lastActivityStartMs;
  const minHold = Math.max(0, 900 - elapsed);

  const settleToThinking = () => {
    state.activity = {
      tool,
      phase: "done",
      project,
      target,
      label: "思考中",
      mood: "thinking",
      active: true,
      ts: Date.now(),
    };
    setTemporaryMood("thinking", "思考与整理结果中…", 2600, { active: true, pulse: false });
  };

  if (minHold > 50) {
    activitySettleTimer = setTimeout(() => {
      activitySettleTimer = null;
      settleToThinking();
    }, minHold);
  } else {
    settleToThinking();
  }

  if (info.mutating) {
    scheduleRefresh(180);
  }
}

function handleSSEEvent(eventName, payload) {
  if (eventName === "tool_activity") {
    handleToolActivity(payload);
    return;
  }

  if (eventName === "approval" || eventName === "approval_requested") {
    const action = payload?.action ? ` (${payload.action})` : "";
    setTemporaryMood("context_warn", `收到新的审批请求${action}！`, 3500, { active: true });
  } else if (eventName === "job_started") {
    const quietSota = Boolean(state.status?.sota_mode);
    setTemporaryMood("running", "正在执行本地命令…", 3500, { active: true, pulse: !quietSota });
  } else if (eventName === "job_finished") {
    const ok = payload?.exit_code === 0;
    const quietSota = Boolean(state.status?.sota_mode);
    setTemporaryMood(
      ok ? "cache_proud" : "error",
      ok ? "命令执行完成！" : `命令退出异常 (${payload?.exit_code ?? "?"})`,
      3200,
      { pulse: !ok || !quietSota }
    );
  } else if (eventName === "loop_detected") {
    setTemporaryMood("context_danger", "检测到重复工具调用，已拦截", 4000);
  } else if (eventName === "approval_decided") {
    const dec = payload?.decision || "";
    if (dec === "deny" || dec === "cancel") {
      setTemporaryMood("thinking", "已拒绝该操作", 2200);
    } else {
      setTemporaryMood("cache_happy", "已批准！交给我来执行~", 2400);
    }
  } else if (eventName === "sota_mode") {
    const on = Boolean(payload?.enabled);
    setTemporaryMood(
      on ? "cache_proud" : "thinking",
      on ? "SOTA 自治模式已开启" : "已切回标准审批模式",
      2800
    );
  } else if (eventName === "execution_mode") {
    const mode = payload?.mode || "standard";
    const reason = String(payload?.reason || "");
    if (reason === "expired") {
      setTemporaryMood("thinking", "无人值守已到期，自动切回标准模式", 3600);
    } else if (reason.startsWith("circuit_breaker")) {
      setTemporaryMood("context_warn", "无人值守触发熔断保护，已切回标准模式", 4200);
    } else if (mode === "unattended") {
      setTemporaryMood("cache_proud", "无人值守模式已开启", 3000);
    } else if (mode === "sota") {
      setTemporaryMood("cache_proud", "SOTA 自治模式已开启", 2800);
    } else {
      setTemporaryMood("thinking", "已切回标准审批模式", 2600);
    }
  }

  scheduleRefresh(120);
}

// ------------------------------------------------------------------ broadcast

const islandPorts = new Set();
const sidepanelPorts = new Set();

chrome.runtime.onConnect.addListener((port) => {
  if (port.name === "cyrene-sidepanel") {
    sidepanelPorts.add(port);
    port.onMessage.addListener((msg) => {
      if (msg?.type === "SIDEPANEL_HELLO" && msg.windowId) {
        port._windowId = msg.windowId;
      }
    });
    port.onDisconnect.addListener(() => {
      sidepanelPorts.delete(port);
    });
    return;
  }
  if (port.name !== "cyrene-island") return;
  islandPorts.add(port);
  port.onDisconnect.addListener(() => {
    islandPorts.delete(port);
  });
  try {
    port.postMessage({ type: "STATE_UPDATE", state });
  } catch {
    islandPorts.delete(port);
  }
  if (auth.sessionToken && !sseAbort) {
    startSSE();
  }
});

function broadcastState() {
  const payload = { type: "STATE_UPDATE", state };
  chrome.runtime.sendMessage(payload).catch(() => {});
  for (const port of islandPorts) {
    try {
      port.postMessage(payload);
    } catch {
      islandPorts.delete(port);
    }
  }
}

// ------------------------------------------------------------------ message RPC

chrome.runtime.onMessage.addListener((msg, sender, sendResponse) => {
  handleMessage(msg, sender)
    .then((data) => sendResponse({ ok: true, data }))
    .catch((err) =>
      sendResponse({
        ok: false,
        error: err.message || String(err),
        code: err.code || "error",
        status: err.status || 0,
      })
    );
  return true;
});

async function handleMessage(msg, sender) {
  switch (msg.type) {
    case "GET_STATE":
      if (Date.now() - state.lastUpdated > 4000) {
        await refreshAll();
      }
      return state;

    case "REFRESH":
      await refreshAll();
      if (state.authenticated && !sseAbort) startSSE();
      return state;

    case "LOGIN": {
      if (msg.bridgeUrl) {
        auth.bridgeUrl = normalizeUrl(msg.bridgeUrl);
        state.bridgeUrl = auth.bridgeUrl;
      }
      const data = await apiFetch("/api/login", {
        method: "POST",
        body: { password: msg.password || "" },
      });
      auth.sessionToken = data.session_token || "";
      auth.csrfToken = data.csrf_token || "";
      await saveAuth();
      setTemporaryMood("cache_proud", "登录成功，欢迎回来！", 2800);
      await refreshAll();
      startSSE();
      return state;
    }

    case "LOGOUT":
      try {
        await apiFetch("/api/logout", { method: "POST" });
      } catch {}
      auth.sessionToken = "";
      auth.csrfToken = "";
      await saveAuth();
      stopSSE();
      await refreshAll();
      return state;

    case "SET_BRIDGE_URL":
      auth.bridgeUrl = normalizeUrl(msg.bridgeUrl);
      state.bridgeUrl = auth.bridgeUrl;
      await saveAuth();
      await refreshAll();
      if (state.authenticated) startSSE();
      return state;

    case "SET_SETTINGS":
      settings = { ...settings, ...(msg.settings || {}) };
      state.settings = { ...settings };
      await chrome.storage.local.set({ settings });
      broadcastState();
      return settings;

    case "PAT_PET": {
      const line = PAT_LINES[patLineIndex % PAT_LINES.length];
      patLineIndex += 1;
      setTemporaryMood("pat", line, 2600);
      return { ok: true, line };
    }

    case "SET_SOTA_MODE": {
      const res = await apiFetch("/api/sota", {
        method: "POST",
        body: { enabled: Boolean(msg.enabled) },
      });
      const on = Boolean(res?.enabled);
      setTemporaryMood(
        on ? "cache_proud" : "thinking",
        on ? "SOTA 自治模式已开启" : "已切回标准审批模式",
        2800
      );
      await refreshAll();
      return res;
    }

    case "SET_EXECUTION_MODE": {
      const res = await apiFetch("/api/mode", {
        method: "POST",
        body: {
          mode: msg.mode || "standard",
          ttl_minutes: Number(msg.ttl_minutes) || 0,
        },
      });
      const mode = res?.mode || "standard";
      if (mode === "unattended") {
        setTemporaryMood("cache_proud", "无人值守模式已开启（临时分支方案 A）", 3200);
      } else if (mode === "sota") {
        setTemporaryMood("cache_proud", "SOTA 自治模式已开启", 2800);
      } else {
        setTemporaryMood("thinking", "已切回标准审批模式", 2400);
      }
      await refreshAll();
      return res;
    }

    case "OPEN_SIDEPANEL": {
      let winId = sender?.tab?.windowId;
      if (!winId) {
        const win = await chrome.windows.getLastFocused();
        winId = win?.id;
      }
      const matchingPanels = [...sidepanelPorts].filter(
        (p) => !winId || !p._windowId || p._windowId === winId
      );
      if (matchingPanels.length > 0) {
        for (const p of matchingPanels) {
          try {
            p.postMessage({ type: "CLOSE_SIDEPANEL" });
          } catch {
            sidepanelPorts.delete(p);
          }
        }
        return { opened: false, closed: true };
      }
      if (winId) {
        await chrome.sidePanel.open({ windowId: winId });
      }
      return { opened: true };
    }

    case "APPROVAL_DECIDE": {
      const res = await apiFetch("/api/approvals/decide", {
        method: "POST",
        body: { id: msg.id, decision: msg.decision },
      });
      if (msg.decision === "deny" || msg.decision === "cancel") {
        setTemporaryMood("thinking", "已拒绝该操作", 2400);
      } else {
        setTemporaryMood("cache_happy", "已批准！正在交给后端执行~", 2800);
      }
      await refreshAll();
      return res;
    }
    case "APPROVAL_DECIDE_BATCH": {
      const ids = Array.isArray(msg.ids) ? msg.ids.filter(Boolean) : [];
      const decision = msg.decision || "deny";
      if (!ids.length) return { ok: 0, failed: 0 };
      let ok = 0;
      let failed = 0;
      try {
        const res = await apiFetch("/api/approvals/decide-batch", {
          method: "POST",
          body: { ids, decision },
        });
        ok = Number(res?.ok ?? ids.length);
        failed = Number(res?.failed ?? 0);
      } catch (err) {
        if (!String(err?.message || "").includes("404")) throw err;
        for (const id of ids) {
          try {
            await apiFetch("/api/approvals/decide", {
              method: "POST",
              body: { id, decision },
            });
            ok++;
          } catch {
            failed++;
          }
        }
      }
      if (decision === "deny" || decision === "cancel") {
        setTemporaryMood("thinking", `已批量拒绝 ${ok} 项操作`, 2400);
      } else {
        setTemporaryMood("cache_happy", `已批量批准 ${ok} 项操作！`, 2800);
      }
      await refreshAll();
      return { ok, failed };
    }

    case "PAIRING_OPEN": {
      const res = await apiFetch("/api/pairing/open", { method: "POST" });
      await refreshAll();
      return res;
    }
    case "PAIRING_CLOSE": {
      const res = await apiFetch("/api/pairing/close", { method: "POST" });
      await refreshAll();
      return res;
    }
    case "PAIRING_APPROVE": {
      const res = await apiFetch("/api/pairing/approve", {
        method: "POST",
        body: { code: msg.code },
      });
      setTemporaryMood("cache_proud", "新连接配对成功！", 3000);
      await refreshAll();
      return res;
    }
    case "PAIRING_REJECT": {
      const res = await apiFetch("/api/pairing/reject", {
        method: "POST",
        body: { id: msg.id },
      });
      await refreshAll();
      return res;
    }

    case "POLICY_GRANT": {
      const res = await apiFetch("/api/policies/grant", {
        method: "POST",
        body: {
          connection_id: msg.connection_id,
          workspace_id: msg.workspace_id,
          permission: msg.permission,
          decision: msg.decision,
        },
      });
      await refreshAll();
      return res;
    }
    case "POLICY_REVOKE": {
      const res = await apiFetch("/api/policies/revoke", {
        method: "POST",
        body: {
          connection_id: msg.connection_id,
          workspace_id: msg.workspace_id,
        },
      });
      await refreshAll();
      return res;
    }

    case "ADD_WORKSPACE": {
      const res = await apiFetch("/api/workspaces", {
        method: "POST",
        body: {
          id: msg.id,
          path: msg.path,
          is_default: Boolean(msg.is_default),
        },
      });
      setTemporaryMood("cache_happy", `工作区 ${msg.id} 已添加！`, 2600);
      await refreshAll();
      return res;
    }
    case "SET_DEFAULT_WORKSPACE": {
      const ws = (state.status?.workspaces || []).find((w) => w.id === msg.id);
      const path = msg.path || ws?.path || "";
      if (!msg.id || !path) throw new Error("未找到目标工作区");
      const res = await apiFetch("/api/workspaces", {
        method: "POST",
        body: { id: msg.id, path, is_default: true },
      });
      setTemporaryMood("cache_happy", `已切换默认工作区：${msg.id}`, 2400);
      await refreshAll();
      return res;
    }
    case "REMOVE_WORKSPACE": {
      const res = await apiFetch("/api/workspaces/remove", {
        method: "POST",
        body: { id: msg.id },
      });
      setTemporaryMood("thinking", `已移除工作区 ${msg.id}`, 2400);
      await refreshAll();
      return res;
    }

    case "REVOKE_CONNECTION": {
      const res = await apiFetch("/api/connections/revoke", {
        method: "POST",
        body: { connection_id: msg.connection_id },
      });
      await refreshAll();
      return res;
    }

    case "JOB_STOP": {
      const res = await apiFetch("/api/jobs/stop", {
        method: "POST",
        body: { id: msg.id },
      });
      await refreshAll();
      return res;
    }
    case "JOB_LOG":
      return await apiFetch(`/api/jobs/log?id=${encodeURIComponent(msg.id)}`);

    case "AUDIT_LIST": {
      const params = new URLSearchParams();
      if (msg.workspace_id) params.set("workspace_id", msg.workspace_id);
      if (msg.outcome) params.set("outcome", msg.outcome);
      if (msg.tool) params.set("tool", msg.tool);
      const qs = params.toString();
      return await apiFetch(`/api/audit${qs ? "?" + qs : ""}`);
    }
    case "AUDIT_EXPORT": {
      const res = await fetch(`${auth.bridgeUrl}/api/audit/export`, {
        headers: auth.sessionToken
          ? { Authorization: `Bearer ${auth.sessionToken}` }
          : {},
        cache: "no-store",
      });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      return { csv: await res.text() };
    }

    case "TASKS_GET":
      return await apiFetch(
        `/api/tasks?workspace_id=${encodeURIComponent(msg.workspace_id)}`
      );
    case "TASKS_SET":
      return await apiFetch("/api/tasks", {
        method: "POST",
        body: { workspace_id: msg.workspace_id, tasks: msg.tasks || [] },
      });

    case "PREFIXES_GET":
      return await apiFetch(
        `/api/prefixes?connection_id=${encodeURIComponent(
          msg.connection_id
        )}&workspace_id=${encodeURIComponent(msg.workspace_id)}`
      );
    case "PREFIX_ADD":
      return await apiFetch("/api/prefixes/add", {
        method: "POST",
        body: {
          connection_id: msg.connection_id,
          workspace_id: msg.workspace_id,
          prefix: msg.prefix,
        },
      });
    case "PREFIX_REMOVE":
      return await apiFetch("/api/prefixes/remove", {
        method: "POST",
        body: {
          connection_id: msg.connection_id,
          workspace_id: msg.workspace_id,
          prefix: msg.prefix,
        },
      });

    case "TRASH_LIST": {
      const qs = msg.workspace_id
        ? `?workspace_id=${encodeURIComponent(msg.workspace_id)}`
        : "";
      return await apiFetch(`/api/trash${qs}`);
    }
    case "TRASH_RESTORE": {
      const res = await apiFetch("/api/trash/restore", {
        method: "POST",
        body: { id: msg.id },
      });
      setTemporaryMood("cache_happy", `已恢复文件：${res?.restored || ""}`, 2800);
      await refreshAll();
      return res;
    }

    case "GIT_SUMMARY": {
      const qs = msg.workspace_id
        ? `?workspace_id=${encodeURIComponent(msg.workspace_id)}`
        : "";
      return await apiFetch(`/api/git/summary${qs}`);
    }
    case "ENV_LIST":
      return await apiFetch("/api/env");
    case "ENV_SET":
      return await apiFetch("/api/env", {
        method: "POST",
        body: {
          scope: msg.scope || "",
          key: msg.key || "",
          value: msg.value || "",
        },
      });
    case "ENV_DELETE":
      return await apiFetch("/api/env/delete", {
        method: "POST",
        body: { scope: msg.scope || "", key: msg.key || "" },
      });

    default:
      throw new Error(`Unknown message type: ${msg.type}`);
  }
}

// ------------------------------------------------------------------ lifecycle

if (chrome.notifications?.onClicked) {
  chrome.notifications.onClicked.addListener(async (notifId) => {
    chrome.notifications.clear(notifId).catch(() => {});
    const win = await chrome.windows.getLastFocused().catch(() => null);
    if (win?.id) {
      chrome.windows.update(win.id, { focused: true }).catch(() => {});
      chrome.sidePanel.open({ windowId: win.id }).catch(() => {});
    }
  });
}

chrome.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === "cyrene-keepalive") {
    refreshAll().then(() => {
      if (state.authenticated && !sseAbort) startSSE();
    });
  }
});

let initPromise = null;

async function init() {
  if (initPromise) return initPromise;
  initPromise = (async () => {
    try {
      await chrome.sidePanel.setPanelBehavior({ openPanelOnActionClick: true });
    } catch {}
    await loadConfig();
    await chrome.alarms.create("cyrene-keepalive", { periodInMinutes: 0.5 });
    await refreshAll();
    if (state.authenticated && !sseAbort) {
      startSSE();
    }
  })().finally(() => {
    initPromise = null;
  });
  return initPromise;
}

chrome.runtime.onInstalled.addListener(init);
chrome.runtime.onStartup.addListener(init);
init();
