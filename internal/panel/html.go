package panel

// panelHTML is the M1 control panel: a single self-contained page with no
// external resources. It talks to /api/* on the same origin.
const panelHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Cyrene Bridge</title>
<style>
:root{color-scheme:light dark;--bg:#fafafa;--fg:#18181b;--muted:#71717a;--line:#e4e4e7;--card:#fff;--accent:#18181b;--ok:#15803d;--warn:#b45309;--bad:#b91c1c}
@media (prefers-color-scheme:dark){:root{--bg:#09090b;--fg:#fafafa;--muted:#a1a1aa;--line:#27272a;--card:#18181b;--accent:#fafafa;--ok:#4ade80;--warn:#fbbf24;--bad:#f87171}}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--fg);font:14px/1.6 system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:60rem;margin:0 auto;padding:2rem 1.25rem 4rem}
h1{font-size:1.3rem;margin:0}
h2{font-size:1rem;margin:0 0 .75rem}
header{display:flex;align-items:baseline;gap:.75rem;margin-bottom:1.5rem}
header .origin{color:var(--muted);font-size:.85rem}
section{background:var(--card);border:1px solid var(--line);border-radius:.6rem;padding:1rem 1.1rem;margin-bottom:1rem}
button{font:inherit;padding:.4rem .8rem;border:1px solid var(--line);border-radius:.4rem;background:var(--card);color:var(--fg);cursor:pointer}
button:hover{border-color:var(--muted)}
button.primary{background:var(--accent);color:var(--bg);border-color:var(--accent)}
button.danger{color:var(--bad)}
input,select{font:inherit;padding:.4rem .6rem;border:1px solid var(--line);border-radius:.4rem;background:var(--bg);color:var(--fg);min-width:0}
.row{display:flex;gap:.5rem;flex-wrap:wrap;align-items:center}
.muted{color:var(--muted)}
.pill{display:inline-block;padding:.1rem .5rem;border-radius:999px;border:1px solid var(--line);font-size:.8rem}
.pill.ok{color:var(--ok);border-color:currentColor}
.pill.bad{color:var(--bad);border-color:currentColor}
.pill.warn{color:var(--warn);border-color:currentColor}
table{width:100%;border-collapse:collapse;font-size:.9rem}
th,td{text-align:left;padding:.4rem .5rem;border-bottom:1px solid var(--line);vertical-align:top}
th{color:var(--muted);font-weight:500}
code{font-family:ui-monospace,Consolas,monospace;font-size:.85rem;word-break:break-all}
.empty{color:var(--muted);padding:.5rem 0}
#toast{position:fixed;right:1rem;bottom:1rem;background:var(--accent);color:var(--bg);padding:.5rem .9rem;border-radius:.4rem;opacity:0;transition:opacity .2s;pointer-events:none}
#toast.show{opacity:1}
.card{border:1px solid var(--line);border-radius:.5rem;padding:.8rem .9rem;margin-bottom:.7rem;background:var(--bg)}
.card p{margin:.35rem 0}
.card .row{gap:.4rem}
/* A diff is shown in a fixed-width block so added and removed lines line up. */
.diff{font-family:ui-monospace,Consolas,monospace;font-size:.8rem;line-height:1.45;max-height:24rem;overflow:auto;background:var(--card);border:1px solid var(--line);border-radius:.4rem;padding:.6rem;margin:.5rem 0 0;white-space:pre;word-break:normal}
details summary{cursor:pointer;color:var(--muted);font-size:.85rem;margin-top:.4rem}
</style>
</head>
<body>
<main>
<header><h1>Cyrene Bridge</h1><span class="origin" id="origin"></span>
<span style="flex:1"></span><button id="btnLogout" hidden>退出</button></header>

<section id="login" hidden>
<h2>登录</h2>
<p class="muted">面板需要密码。首次启动时密码写在状态目录的 <code>panel.password</code> 里，也可用 <code>-password</code> 指定。</p>
<div class="row">
<input id="password" type="password" placeholder="面板密码" size="34" autocomplete="current-password">
<button class="primary" id="btnLogin">登录</button>
</div>
</section>

<div id="app" hidden>
<section id="approvalSection" hidden>
<h2>待审批 <span class="pill warn" id="approvalCount">0</span></h2>
<div id="approvals"></div>
</section>

<section>
<h2>配对窗口</h2>
<div class="row">
<span id="pairingState" class="pill">…</span>
<button class="primary" id="btnOpen">允许新连接配对</button>
<button id="btnClose">立即关闭</button>
<span class="muted" id="pairingHint"></span>
</div>
<p class="muted">窗口默认关闭。关闭时 <code>/oauth/authorize</code> 不创建任何记录。批准配对只授予连接身份，不授予任何工作区权限。</p>
</section>

<section>
<h2>待配对</h2>
<div id="pairings"></div>
<div class="row" style="margin-top:.75rem">
<input id="approveCode" placeholder="输入等待页上的配对码" size="52" autocomplete="off" spellcheck="false">
<button class="primary" id="btnApprove">批准</button>
</div>
</section>

<section>
<h2>交接</h2>
<p class="muted">在 Antigravity 收尾后切到 Gemini 网页端时，复制这段提示词粘贴到新会话里。</p>
<div class="row" style="margin-bottom:.6rem">
<select id="handoffWs"></select>
<button id="btnPrompt">生成继续提示词</button>
<button id="btnRules" title="把交接约定追加到该工作区的 AGENTS.md（不会覆盖已有内容）">安装交接规则</button>
</div>
<textarea id="handoffPrompt" rows="7" readonly hidden style="width:100%"></textarea>
</section>

<section>
<h2>工作区</h2>
<div id="workspaces"></div>
<div class="row" style="margin-top:.75rem">
<input id="wsId" placeholder="短名，如 my-project" size="18" autocomplete="off">
<input id="wsPath" placeholder="绝对路径" size="40" autocomplete="off">
<label><input type="checkbox" id="wsDefault"> 默认</label>
<button id="btnAddWs">登记</button>
</div>
</section>

<section>
<h2>连接与授权</h2>
<div id="connections"></div>
</section>

<section>
<h2>活动日志</h2>
<div class="row" style="margin-bottom:.6rem">
<select id="filterTool"><option value="">全部工具</option></select>
<select id="filterPerm"><option value="">全部权限</option>
<option value="read">read</option><option value="write">write</option>
<option value="delete">delete</option><option value="push">push</option>
<option value="command">command</option></select>
<select id="filterOutcome"><option value="">全部结果</option>
<option value="executed">executed</option><option value="denied">denied</option>
<option value="pending">pending</option><option value="error">error</option>
<option value="rejected">rejected</option>
<option value="loop_detected">loop_detected</option></select>
<button id="btnFilter">筛选</button>
<button id="btnFilterClear">清除</button>
<span style="flex:1"></span>
<button id="btnExport" title="按当前筛选条件导出为 CSV">导出 CSV</button>
</div>
<div id="audit"></div>
</section>

<section>
<h2>运行中的命令 <span id="jobCount" class="pill">0</span></h2>
<div id="jobs"></div>
<pre id="jobLog" class="diff" hidden></pre>
</section>

<section>
<h2>已允许的命令前缀</h2>
<p class="muted">点过"允许同类"的命令会记在这里，之后这类命令不再弹审批卡。可随时撤销。</p>
<div id="prefixes"></div>
</section>

<section>
<h2>已登记任务</h2>
<p class="muted">任务让模型按名字运行你登记的命令，参数由你写死，不需要它拼命令行。</p>
<div id="tasks"></div>
<div class="row" style="margin-top:.6rem">
<select id="taskWs"></select>
<input id="taskName" placeholder="任务名，如 test" size="14" autocomplete="off">
<input id="taskArgv" placeholder="参数，用空格分隔，如 go test ./..." size="34" autocomplete="off">
<input id="taskDesc" placeholder="说明（可选）" size="20" autocomplete="off">
<button id="btnAddTask">添加</button>
</div>
</section>
</div>
</main>
<div id="toast"></div>

<script>
const $ = (id) => document.getElementById(id);
let status = null;

function toast(msg){ const t = $('toast'); t.textContent = msg; t.classList.add('show'); setTimeout(() => t.classList.remove('show'), 2200); }

function csrf(){ const m = document.cookie.match(/(?:^|;\s*)cyrene_bridge_csrf=([^;]+)/); return m ? decodeURIComponent(m[1]) : ''; }

async function api(path, body){
  const opts = body === undefined ? {} : {
    method: 'POST',
    headers: {'Content-Type': 'application/json', 'X-CSRF-Token': csrf()},
    body: JSON.stringify(body)
  };
  const res = await fetch(path, opts);
  const data = await res.json().catch(() => ({}));
  if (res.status === 401 && path !== '/api/login') { showLogin(); throw new Error('not_authenticated'); }
  if (!res.ok) { toast(data.message || data.error || ('HTTP ' + res.status)); throw new Error(data.error || res.status); }
  return data;
}

function showLogin(){ $('app').hidden = true; $('login').hidden = false; $('btnLogout').hidden = true; $('password').focus(); }
function showApp(){ $('login').hidden = true; $('app').hidden = false; $('btnLogout').hidden = false; }

function esc(s){ return String(s ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c])); }
function fmtTime(unix){ return unix ? new Date(unix * 1000).toLocaleString() : '—'; }

function render(){
  if (!status) return;
  $('origin').textContent = status.origin || '';
  const open = status.pairing.open;
  const st = $('pairingState');
  st.textContent = open ? '开启中' : '已关闭';
  st.className = 'pill ' + (open ? 'ok' : 'bad');
  $('pairingHint').textContent = open ? '到期：' + fmtTime(status.pairing.open_until) : '不接受新连接';
  $('btnOpen').disabled = open;
  $('btnClose').disabled = !open;

  const ps = status.pairings || [];
  $('pairings').innerHTML = ps.length ? '<table><tr><th>客户端</th><th>来源 IP</th><th>回调地址</th><th>发起时间</th><th></th></tr>' +
    ps.map(p => '<tr><td>' + esc(p.client_name || '（未提供名称）') + '</td><td><code>' + esc(p.client_ip || '—') +
      '</code></td><td><code>' + esc(p.redirect_uri) + '</code></td><td>' + fmtTime(p.created_at) +
      '</td><td><button class="danger" data-reject="' + esc(p.id) + '">拒绝</button></td></tr>').join('') +
    '</table>' : '<div class="empty">没有待配对的请求。</div>';

  const ws = status.workspaces || [];
  refreshHandoffWorkspaces();
  $('workspaces').innerHTML = ws.length ? '<table><tr><th>短名</th><th>路径</th><th>默认</th></tr>' +
    ws.map(w => '<tr><td><code>' + esc(w.id) + '</code></td><td><code>' + esc(w.path) + '</code></td><td>' +
      (w.is_default ? '是' : '') + '</td></tr>').join('') + '</table>'
    : '<div class="empty">还没有登记工作区。</div>';

  const cs = status.connections || [];
  if (!cs.length) { $('connections').innerHTML = '<div class="empty">还没有连接。</div>'; }
  else {
    // command is grantable but never becomes allow: a command can do anything
    // the bridge's own user can do, so every one is confirmed on its own card.
    // push is the same for a different reason: it cannot be undone from the
    // working tree. Both selects offer only deny and ask.
    const perms = [
      { key: 'read', label: 'read', opts: ['deny', 'ask', 'allow'] },
      { key: 'write', label: 'write', opts: ['deny', 'ask', 'allow'] },
      { key: 'delete', label: 'delete', opts: ['deny', 'ask', 'allow'] },
      { key: 'push', label: 'push', opts: ['deny', 'ask'] },
      { key: 'command', label: 'command', opts: ['deny', 'ask'] },
    ];
    $('connections').innerHTML = cs.map(c => {
      const pol = (status.policies && status.policies[c.id]) || [];
      const rows = ws.map(w => {
        const p = pol.find(x => x.workspace_id === w.id);
        const cells = perms.map(perm => {
          const val = p ? (p[perm.key] || 'deny') : 'deny';
          return '<td><select data-conn="' + esc(c.id) + '" data-ws="' + esc(w.id) + '" data-perm="' + perm.key + '">' +
            perm.opts.map(d => '<option value="' + d + '"' + (val === d ? ' selected' : '') + '>' + d + '</option>').join('') +
            '</select></td>';
        }).join('');
        return '<tr><td><code>' + esc(w.id) + '</code></td>' + cells +
          '<td>' + (p ? 'rev ' + p.revision + ' · ' + fmtTime(p.granted_at) : '<span class="muted">未授权</span>') + '</td></tr>';
      }).join('');
      return '<div style="margin-bottom:1rem"><div class="row" style="margin-bottom:.4rem"><code>' + esc(c.id) +
        '</code><button class="danger" data-revoke-conn="' + esc(c.id) + '">断开连接</button></div>' +
        '<table><tr><th>工作区</th>' + perms.map(p => '<th>' + p.label + '</th>').join('') +
        '<th>授权信息</th></tr>' + (rows || '<tr><td colspan="' + (perms.length + 2) + '" class="empty">先登记工作区</td></tr>') + '</table></div>';
    }).join('');
  }
}

// The approval card shows what is waiting, so the owner decides on the actual
// change rather than on a description of it.
function renderApproval(a) {
  const risk = a.risk === 'high' ? 'bad' : 'warn';
  const targets = (a.targets || []).map(t => '<code>' + esc(t) + '</code>').join(' ');
  const diff = a.diff ? '<details><summary>查看变更</summary><pre class="diff">' + esc(a.diff) + '</pre></details>' : '';
  const cmd = a.command ? '<p><span class="muted">命令：</span><code>' + esc(a.command) + '</code></p>' : '';
  const buttons = (a.allow_options || []).map(opt => {
    const label = { allow_once: '允许这一次', allow_similar: '允许同类', allow_all: '以后都允许', deny: '拒绝', cancel: '取消' }[opt] || opt;
    const cls = opt === 'deny' || opt === 'cancel' ? 'danger' : (opt === 'allow_all' ? 'primary' : '');
    return '<button class="' + cls + '" data-approve="' + esc(a.id) + '" data-decision="' + esc(opt) + '">' + label + '</button>';
  }).join(' ');
  return '<div class="card" data-approval="' + esc(a.id) + '">' +
    '<div class="row" style="margin-bottom:.4rem"><span class="pill ' + risk + '">' + esc(a.risk) + '</span>' +
    '<strong>' + esc(a.action) + '</strong><span class="muted">' + esc(a.permission_key) + ' · ' +
    esc((a.connection_id || '').slice(0, 12)) + ' · ' + esc(a.workspace_id) + '</span></div>' +
    '<p>' + esc(a.impact || '') + '</p><p>' + targets + '</p>' + cmd + diff +
    '<div class="row" style="margin-top:.6rem">' + buttons + '</div></div>';
}

async function refreshApprovals(){
  try {
    const d = await api('/api/approvals');
    const list = d.approvals || [];
    $('approvalSection').hidden = list.length === 0;
    $('approvalCount').textContent = String(list.length);
    $('approvals').innerHTML = list.map(renderApproval).join('');
  } catch (e) {}
}

async function refresh(){
  try { status = await api('/api/status'); render(); }
  catch (e) { /* the toast already reported it */ }
}

// The tool filter offers the tools that have actually been called, read from
// the unfiltered log rather than hard-coded, so a new tool appears without
// touching this page.
let auditTools = new Set();
async function refreshAudit(){
  try {
    const params = new URLSearchParams();
    for (const [id, key] of [['filterTool','tool'], ['filterPerm','permission'], ['filterOutcome','outcome']]) {
      const v = $(id).value;
      if (v) params.set(key, v);
    }
    const qs = params.toString();
    const d = await api('/api/audit' + (qs ? '?' + qs : ''));
    const es = d.entries || [];
    for (const e of es) if (e.tool) auditTools.add(e.tool);
    fillToolOptions();
    $('audit').innerHTML = es.length ? '<table><tr><th>时间</th><th>连接</th><th>工具</th><th>权限</th><th>结果</th><th>摘要</th></tr>' +
      es.map(e => '<tr><td>' + fmtTime(e.at) + '</td><td><code>' + esc((e.connection_id||'').slice(0,12)) + '</code></td><td>' +
        esc(e.tool) + '</td><td>' + esc(e.permission_key||'') + '</td><td>' + esc(e.outcome) + '</td><td><code>' +
        esc(e.args_summary) + '</code></td></tr>').join('') + '</table>'
      : '<div class="empty">没有匹配的记录。</div>';
  } catch (e) {}
}

// Options are added as tools are seen, and the current selection is kept, so
// a filter does not reset when the log refreshes.
function fillToolOptions(){
  const sel = $('filterTool');
  const have = new Set(Array.from(sel.options).map(o => o.value));
  for (const n of Array.from(auditTools).sort()) {
    if (have.has(n)) continue;
    const o = document.createElement('option');
    o.value = n; o.textContent = n;
    sel.appendChild(o);
  }
}

$('btnFilter').onclick = () => refreshAudit();
// The export carries the same filters as the view, so what is downloaded is
// what the owner was looking at.
$('btnExport').onclick = () => {
  const params = new URLSearchParams();
  for (const [id, key] of [['filterTool','tool'], ['filterPerm','permission'], ['filterOutcome','outcome']]) {
    const v = $(id).value;
    if (v) params.set(key, v);
  }
  const qs = params.toString();
  // A plain navigation rather than fetch: the browser handles the download,
  // and the session cookie travels with it the way it does for any page.
  window.location.href = '/api/audit/export' + (qs ? '?' + qs : '');
};
$('btnFilterClear').onclick = () => {
  for (const id of ['filterTool','filterPerm','filterOutcome']) $(id).value = '';
  refreshAudit();
};

// Running commands. A job that is still running can be stopped from here; the
// stop waits for the whole process tree to be gone before it answers.
async function refreshJobs(){
  try {
    const d = await api('/api/jobs');
    const list = d.jobs || [];
    const running = list.filter(j => j.status === 'running');
    $('jobCount').textContent = String(running.length);
    $('jobs').innerHTML = list.length ? '<table><tr><th>开始</th><th>连接</th><th>工作区</th><th>命令</th>' +
      '<th>状态</th><th>退出码</th><th></th></tr>' + list.slice(0, 30).map(j => {
        const live = j.status === 'running';
        const pill = live ? 'warn' : (j.status === 'exited' && j.exit_code === 0 ? 'ok' : 'bad');
        return '<tr><td>' + fmtTime(j.started_at) + '</td><td><code>' +
          esc((j.connection_id || '').slice(0, 12)) + '</code></td><td><code>' + esc(j.workspace_id) + '</code></td><td><code>' +
          esc(j.command) + '</code></td><td><span class="pill ' + pill + '">' + esc(j.status) + '</span></td><td>' +
          (j.exit_code === null || j.exit_code === undefined ? '' : esc(String(j.exit_code))) + '</td><td>' +
          '<button data-job-log="' + esc(j.id) + '">日志</button>' +
          (live ? ' <button class="danger" data-job-stop="' + esc(j.id) + '">停止</button>' : '') +
          '</td></tr>';
      }).join('') + '</table>'
      : '<div class="empty">还没有运行过命令。</div>';
  } catch (e) {}
}

// The log view shows the end of both streams, so a long build's output is
// readable without loading all of it.
async function showJobLog(id){
  try {
    const d = await api('/api/jobs/log?id=' + encodeURIComponent(id));
    const parts = [];
    if (d.stdout) parts.push('--- stdout ---\n' + d.stdout);
    if (d.stderr) parts.push('--- stderr ---\n' + d.stderr);
    if (d.truncated) parts.push('（输出已截断，只显示末尾）');
    const el = $('jobLog');
    el.textContent = parts.length ? parts.join('\n\n') : '（没有输出）';
    el.hidden = false;
  } catch (e) {}
}

// Registered tasks. The argv is the whole point: the model runs the command
// the owner wrote, not one it composed.
let taskCache = {};
async function refreshTasks(){
  try {
    const ws = (status && status.workspaces) || [];
    const sel = $('taskWs');
    if (sel.options.length !== ws.length) {
      sel.innerHTML = ws.map(w => '<option value="' + esc(w.id) + '">' + esc(w.id) + '</option>').join('');
    }
    const cur = sel.value || (ws[0] && ws[0].id);
    if (!cur) { $('tasks').innerHTML = '<div class="empty">先登记工作区。</div>'; return; }
    const d = await api('/api/tasks?workspace_id=' + encodeURIComponent(cur));
    const list = d.tasks || [];
    taskCache[cur] = list;
    $('tasks').innerHTML = list.length ? '<table><tr><th>名字</th><th>命令</th><th>说明</th><th></th></tr>' +
      list.map(t => '<tr><td><code>' + esc(t.name) + '</code></td><td><code>' + esc((t.argv || []).join(' ')) +
        '</code></td><td>' + esc(t.description || '') + '</td><td><button class="danger" data-task-del="' +
        esc(t.name) + '" data-task-ws="' + esc(cur) + '">删除</button></td></tr>').join('') + '</table>'
      : '<div class="empty">这个工作区还没有登记任务。</div>';
  } catch (e) {}
}

// An argv field is split on whitespace, with quotes keeping a group together,
// so an argument containing a space can be written without a real parser.
function splitArgv(text){
  const out = [];
  let cur = '', quote = null;
  for (const ch of text.trim()) {
    if (quote) {
      if (ch === quote) quote = null; else cur += ch;
    } else if (ch === '"' || ch === "'") {
      quote = ch;
    } else if (/\s/.test(ch)) {
      if (cur) { out.push(cur); cur = ''; }
    } else cur += ch;
  }
  if (cur) out.push(cur);
  return out;
}

// Allowed prefixes are a standing exemption from the card, so they are listed
// where the owner can see and remove them.
async function refreshPrefixes(){
  try {
    const cs = (status && status.connections) || [];
    const ws = (status && status.workspaces) || [];
    const rows = [];
    for (const c of cs) {
      for (const w of ws) {
        const d = await api('/api/prefixes?connection_id=' + encodeURIComponent(c.id) +
          '&workspace_id=' + encodeURIComponent(w.id));
        for (const p of (d.prefixes || [])) {
          rows.push('<tr><td><code>' + esc(c.id.slice(0, 12)) + '</code></td><td><code>' +
            esc(w.id) + '</code></td><td><code>' + esc(p) + '</code></td><td>' +
            '<button class="danger" data-prefix-del="' + esc(p) + '" data-prefix-conn="' +
            esc(c.id) + '" data-prefix-ws="' + esc(w.id) + '">撤销</button></td></tr>');
        }
      }
    }
    $('prefixes').innerHTML = rows.length
      ? '<table><tr><th>连接</th><th>工作区</th><th>前缀</th><th></th></tr>' + rows.join('') + '</table>'
      : '<div class="empty">还没有允许任何命令前缀。</div>';
  } catch (e) {}
}

$('btnAddTask').onclick = async () => {
  const ws = $('taskWs').value;
  const name = $('taskName').value.trim();
  const argv = splitArgv($('taskArgv').value);
  if (!ws) { toast('先登记工作区'); return; }
  if (!name) { toast('任务名不能为空'); return; }
  if (!argv.length) { toast('命令不能为空'); return; }
  const list = (taskCache[ws] || []).filter(t => t.name !== name);
  list.push({name, argv, description: $('taskDesc').value.trim()});
  try {
    await api('/api/tasks', {workspace_id: ws, tasks: list});
    $('taskName').value = ''; $('taskArgv').value = ''; $('taskDesc').value = '';
    toast('已保存');
    await refreshTasks();
  } catch (e) {}
};
$('taskWs').onchange = () => refreshTasks();

$('btnOpen').onclick = async () => { await api('/api/pairing/open', {}); await refresh(); };
$('btnClose').onclick = async () => { await api('/api/pairing/close', {}); await refresh(); };
$('btnApprove').onclick = async () => {
  const code = $('approveCode').value.trim();
  if (!code) { toast('请先输入配对码'); return; }
  await api('/api/pairing/approve', {code});
  $('approveCode').value = '';
  toast('已批准连接身份（未授予任何工作区权限）');
  await refresh();
};
// The handoff. The prompt is shown before it is copied, so the owner reads
// what they are about to paste rather than trusting a button.
async function refreshHandoffWorkspaces(){
  const ws = (status && status.workspaces) || [];
  const sel = $('handoffWs');
  if (sel.options.length !== ws.length) {
    sel.innerHTML = ws.map(w => '<option value="' + esc(w.id) + '">' + esc(w.id) + '</option>').join('');
  }
}

$('btnPrompt').onclick = async () => {
  const ws = $('handoffWs').value;
  if (!ws) { toast('先登记工作区'); return; }
  try {
    const d = await api('/api/handoff/prompt?workspace_id=' + encodeURIComponent(ws));
    const el = $('handoffPrompt');
    el.value = d.prompt || '';
    el.hidden = false;
    el.select();
    try { await navigator.clipboard.writeText(el.value); toast('已复制到剪贴板'); }
    catch (e) { toast('已生成，请手动复制'); }
  } catch (e) {}
};

$('btnRules').onclick = async () => {
  const ws = $('handoffWs').value;
  if (!ws) { toast('先登记工作区'); return; }
  try {
    const d = await api('/api/handoff/rules', {workspace_id: ws});
    toast(d.added ? '已追加到 AGENTS.md' : 'AGENTS.md 里已经有这段规则');
    await refresh();
  } catch (e) {}
};

$('btnAddWs').onclick = async () => {
  await api('/api/workspaces', {id: $('wsId').value, path: $('wsPath').value, is_default: $('wsDefault').checked});
  $('wsId').value = ''; $('wsPath').value = ''; $('wsDefault').checked = false;
  await refresh();
};
document.addEventListener('click', async (ev) => {
  const t = ev.target;
  if (t.dataset && t.dataset.reject) { await api('/api/pairing/reject', {id: t.dataset.reject}); await refresh(); }
  if (t.dataset && t.dataset.revokeConn) {
    await api('/api/connections/revoke', {connection_id: t.dataset.revokeConn});
    await refresh();
  }
  if (t.dataset && t.dataset.approve) {
    // A decision is taken once: the button goes away as soon as the request
    // leaves the pending list, so a double click cannot answer twice.
    const id = t.dataset.approve;
    t.disabled = true;
    try {
      await api('/api/approvals/decide', {id, decision: t.dataset.decision});
      toast(t.dataset.decision === 'deny' ? '已拒绝' : '已批准');
    } catch (e) {
      t.disabled = false;
    }
    await refreshApprovals();
    await refresh();
    await refreshAudit();
  }
  if (t.dataset && t.dataset.jobStop) {
    // Stopping ends a process tree; the endpoint returns once it is gone, so
    // the list is refreshed after rather than optimistically.
    t.disabled = true;
    try { await api('/api/jobs/stop', {id: t.dataset.jobStop}); toast('已停止'); }
    catch (e) { t.disabled = false; }
    await refreshJobs();
  }
  if (t.dataset && t.dataset.jobLog) { await showJobLog(t.dataset.jobLog); }
  if (t.dataset && t.dataset.prefixDel) {
    try {
      await api('/api/prefixes/remove', {
        connection_id: t.dataset.prefixConn, workspace_id: t.dataset.prefixWs,
        prefix: t.dataset.prefixDel,
      });
      toast('已撤销');
    } catch (e) {}
    await refreshPrefixes();
  }
  if (t.dataset && t.dataset.taskDel) {
    const ws = t.dataset.taskWs;
    const list = (taskCache[ws] || []).filter(x => x.name !== t.dataset.taskDel);
    try { await api('/api/tasks', {workspace_id: ws, tasks: list}); toast('已删除'); }
    catch (e) {}
    await refreshTasks();
  }
});
document.addEventListener('change', async (ev) => {
  const t = ev.target;
  if (t.dataset && t.dataset.conn) {
    // Setting a permission to deny writes the row rather than deleting it, so
    // the other keys keep whatever they were granted.
    await api('/api/policies/grant', {
      connection_id: t.dataset.conn, workspace_id: t.dataset.ws,
      permission: t.dataset.perm, decision: t.value,
    });
    await refresh();
  }
});

let es = null;
function connectEvents(){
  if (es) es.close();
  es = new EventSource('/api/events');
  for (const name of ['pairing','pairing_approved','pairing_rejected','policy','policy_revoked','workspace','connection_revoked']) {
    es.addEventListener(name, () => { refresh(); refreshAudit(); });
  }
  // An approval card appears as soon as the request is created, and leaves
  // as soon as it is decided.
  for (const name of ['approval','approval_decided']) {
    es.addEventListener(name, () => { refreshApprovals(); refreshAudit(); });
  }
  // A command that starts, ends or is stopped changes the job list.
  for (const name of ['job_finished','job_stopped','tasks']) {
    es.addEventListener(name, () => { refreshJobs(); refreshTasks(); refreshAudit(); });
  }
  // A prefix being recorded or removed changes what skips the card.
  for (const name of ['approval_decided','prefix_removed','policy','policy_revoked']) {
    es.addEventListener(name, () => { refreshPrefixes(); });
  }
  // A loop the guard refused is why the model stopped, and nothing else in
  // the panel would say so. Without this the owner sees a stall.
  es.addEventListener('loop_detected', () => { refreshAudit(); });
}

$('btnLogin').onclick = async () => {
  try {
    await api('/api/login', {password: $('password').value});
    $('password').value = '';
    showApp(); await refresh(); await refreshAudit(); await refreshApprovals(); await refreshJobs();
    await refreshTasks(); await refreshPrefixes(); connectEvents();
  } catch (e) { /* the toast already reported it */ }
};
$('password').addEventListener('keydown', (ev) => { if (ev.key === 'Enter') $('btnLogin').click(); });
$('btnLogout').onclick = async () => {
  try { await api('/api/logout', {}); } catch (e) {}
  if (es) { es.close(); es = null; }
  showLogin();
};

setInterval(() => { if (!$('app').hidden) refresh(); }, 5000);
(async () => {
  try { await refresh(); await refreshAudit(); await refreshJobs(); showApp(); connectEvents(); }
  catch (e) { showLogin(); }
})();
</script>
</body>
</html>
`
