#!/usr/bin/env node
// M1 self-test: drives the full OAuth + MCP handshake against a running
// bridge without Gemini. It is the regression baseline for later milestones.
//
//   node scripts/m1-selftest.mjs [baseURL] [localBaseURL]
//
// baseURL is where the protocol surface is exercised (discovery, OAuth, /mcp).
// It defaults to http://127.0.0.1:20130. Pass a public origin such as
// https://bridge.zzkaho.cloud to drive the real cloudflared path.
//
// localBaseURL is where the panel API is exercised. The panel is loopback-only
// by design, so when baseURL is public this must point at the local listener.
// When baseURL is itself a loopback address, localBaseURL defaults to the same
// address; the script then verifies that a request carrying a proxy header is
// still refused with 401. When baseURL is public, localBaseURL defaults to
// http://127.0.0.1:20130 and the script additionally verifies that the public
// origin refuses the panel entirely.

import { createHash, randomBytes } from 'node:crypto';
import { request as httpRequest } from 'node:http';

const BASE = (process.argv[2] || 'http://127.0.0.1:20130').replace(/\/+$/, '');
const baseIsLoopback = /^(https?:\/\/)(127\.0\.0\.1|localhost|\[::1\])(:|$)/i.test(BASE);
const LOCAL = (process.argv[3] || (baseIsLoopback ? BASE : 'http://127.0.0.1:20130')).replace(/\/+$/, '');
const SPLIT = BASE !== LOCAL;
const REDIRECT = 'https://oauth-redirect.googleusercontent.com/r/selftest';

let passed = 0;
let skipped = 0;
const failures = [];

function ok(name, cond, detail = '') {
  if (cond) {
    passed++;
    console.log(`  \x1b[32mPASS\x1b[0m ${name}`);
  } else {
    failures.push(name);
    console.log(`  \x1b[31mFAIL\x1b[0m ${name}${detail ? ' — ' + detail : ''}`);
  }
}

// skip records a case that was not run. It never counts as a pass, and the
// summary calls it out, so a green run with skips cannot be mistaken for full
// coverage.
function skip(name, why) {
  skipped++;
  console.log(`  \x1b[33mSKIP\x1b[0m ${name} — ${why}`);
}

function section(title) {
  console.log(`\n\x1b[1m${title}\x1b[0m`);
}

const b64url = (buf) => buf.toString('base64url');

async function req(path, init = {}) {
  const res = await fetch(BASE + path, { redirect: 'manual', ...init });
  const text = await res.text();
  let json = null;
  try {
    json = JSON.parse(text);
  } catch {
    /* not JSON */
  }
  return { status: res.status, headers: res.headers, text, json };
}

// The panel requires a password-backed session plus, on writes, a CSRF token
// and an exact same-origin Origin header. panelReq signs in once and replays
// the session cookies; it always dials the local listener because the panel
// is loopback-only by design and never reachable through the public origin.
const PANEL_PASSWORD = process.env.SELFTEST_PANEL_PASSWORD || '';
const ORIGIN = new URL(LOCAL).origin;
const jar = new Map();
let csrfToken = '';

function cookieHeader() {
  return [...jar.entries()].map(([k, v]) => `${k}=${v}`).join('; ');
}

function absorbCookies(res) {
  for (const c of res.headers.getSetCookie?.() || []) {
    const [pair] = c.split(';');
    const i = pair.indexOf('=');
    if (i > 0) jar.set(pair.slice(0, i).trim(), pair.slice(i + 1).trim());
  }
}

// panelRaw sends a request exactly as given, without session cookies or CSRF,
// for the negative cases.
async function panelRaw(path, init = {}) {
  const res = await fetch(LOCAL + path, { redirect: 'manual', ...init });
  const text = await res.text();
  let json = null;
  try { json = JSON.parse(text); } catch { /* not JSON */ }
  return { status: res.status, headers: res.headers, text, json };
}

async function panelReq(path, init = {}) {
  const headers = { ...(init.headers || {}) };
  if (jar.size) headers.Cookie = cookieHeader();
  if (init.method && init.method !== 'GET') {
    headers['X-CSRF-Token'] = csrfToken;
    headers.Origin = ORIGIN;
  }
  const res = await fetch(LOCAL + path, { redirect: 'manual', ...init, headers });
  absorbCookies(res);
  const text = await res.text();
  let json = null;
  try { json = JSON.parse(text); } catch { /* not JSON */ }
  return { status: res.status, headers: res.headers, text, json };
}

// panelPost is the usual write: JSON body with CSRF and Origin attached.
const panelPost = (obj) => ({
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(obj),
});

async function panelLogin() {
  const r = await panelRaw('/api/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ password: PANEL_PASSWORD }),
  });
  absorbCookies(r);
  if (r.status === 200) csrfToken = r.json?.csrf_token || '';
  return r;
}

// rawPost sends a POST with an arbitrary Host header, which fetch() forbids.
function rawPost(base, path, host, body) {
  const target = new URL(base);
  return new Promise((resolve, reject) => {
    const r = httpRequest({
      host: target.hostname,
      port: target.port || 80,
      path,
      method: 'POST',
      headers: {
        Host: host,
        'Content-Type': 'application/json',
        Accept: 'application/json, text/event-stream',
        'Content-Length': Buffer.byteLength(body),
      },
    }, (res) => {
      res.resume();
      res.on('end', () => resolve({ status: res.statusCode }));
    });
    r.on('error', reject);
    r.end(body);
  });
}

const form = (obj) => ({
  method: 'POST',
  headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
  body: new URLSearchParams(obj).toString(),
});

const jsonPost = (obj) => ({
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(obj),
});

async function mcp(token, method, params, id = 1) {
  return req('/mcp', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      Accept: 'application/json, text/event-stream',
      'MCP-Protocol-Version': '2025-11-25',
      ...(token ? { Authorization: `Bearer ${token}` } : {}),
    },
    body: JSON.stringify({ jsonrpc: '2.0', id, method, params }),
  });
}

// Extract the pairing code from the waiting page.
const pairingCodeFrom = (html) => (html.match(/<code>([0-9a-f]{48})<\/code>/) || [])[1] || null;

async function main() {
  console.log(`Cyrene Bridge M1 self-test → ${BASE}`);

  // ------------------------------------------------------- panel sign-in
  section('0. Panel authentication');
  if (!PANEL_PASSWORD) {
    // Without the password every later panel call fails, so stop now with a
    // clear message instead of a wall of 401s.
    console.error('\nSELFTEST_PANEL_PASSWORD is required: the panel needs a session.');
    process.exit(2);
  }
  // Loopback is a precondition, not an authorisation: without a session every
  // /api/* route must be refused, even from this machine.
  const noSession = await panelRaw('/api/status');
  ok('an unauthenticated request to /api/status is refused with 401',
    noSession.status === 401, `got ${noSession.status}`);
  const noSessionWrite = await panelRaw('/api/pairing/open', panelPost({}));
  ok('an unauthenticated request to /api/pairing/open is refused with 401',
    noSessionWrite.status === 401, `got ${noSessionWrite.status}`);
  const login = await panelLogin();
  ok('sign-in succeeds with the panel password', login.status === 200,
    `got ${login.status} ${login.text.slice(0, 80)}`);

  // A valid session without the CSRF header, or with a cross-site Origin, is
  // still refused on writes.
  const csrfMissing = await fetch(LOCAL + '/api/pairing/close', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', Cookie: cookieHeader(), Origin: ORIGIN },
    body: '{}',
  });
  ok('a session without the CSRF header is refused on writes with 403',
    csrfMissing.status === 403, `got ${csrfMissing.status}`);
  const crossOrigin = await fetch(LOCAL + '/api/pairing/close', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json', Cookie: cookieHeader(),
      'X-CSRF-Token': csrfToken, Origin: 'http://localhost:3000',
    },
    body: '{}',
  });
  ok('a cross-site Origin is refused on writes with 403', crossOrigin.status === 403,
    `got ${crossOrigin.status}`);
  const reboundHost = await rawPost(LOCAL, '/api/status', 'evil.example:' + new URL(LOCAL).port, '{}');
  ok('a rebound Host header is refused on /api/* with 421', reboundHost.status === 421,
    `got ${reboundHost.status}`);

  // ------------------------------------------------------------ discovery
  section('1. Discovery');
  const as = await req('/.well-known/oauth-authorization-server');
  ok('oauth-authorization-server returns 200', as.status === 200, `got ${as.status}`);
  ok('returns JSON, not the panel HTML', as.json !== null && !as.text.includes('<!doctype'), as.text.slice(0, 60));
  ok('issuer matches this origin', as.json?.issuer === BASE, as.json?.issuer);
  ok('response_types_supported contains "code"',
    Array.isArray(as.json?.response_types_supported) && as.json.response_types_supported.includes('code'));
  ok('registration_endpoint present', typeof as.json?.registration_endpoint === 'string' && as.json.registration_endpoint !== '');
  ok('code_challenge_methods_supported is S256',
    as.json?.code_challenge_methods_supported?.includes('S256'));
  ok('authorization_endpoint / token_endpoint present',
    !!as.json?.authorization_endpoint && !!as.json?.token_endpoint);

  const oidc = await req('/.well-known/openid-configuration');
  ok('openid-configuration returns 200 JSON', oidc.status === 200 && oidc.json !== null, `got ${oidc.status}`);
  ok('openid-configuration matches oauth-authorization-server',
    JSON.stringify(oidc.json) === JSON.stringify(as.json));

  const prm = await req('/.well-known/oauth-protected-resource');
  ok('protected-resource metadata returns 200', prm.status === 200);
  ok('resource points at /mcp', prm.json?.resource === BASE + '/mcp', prm.json?.resource);
  const prmMcp = await req('/.well-known/oauth-protected-resource/mcp');
  ok('protected-resource /mcp variant returns 200', prmMcp.status === 200);

  // ------------------------------------------------------ host allowlist
  section('2. Host allowlist');
  // fetch() refuses to set Host, so use the raw client for this one probe.
  // The raw probe dials the local listener directly; the Host header is what
  // the allowlist looks at, so this checks the same code path the tunnel uses.
  const badHost = await rawPost(LOCAL, '/mcp', 'evil.example.com', JSON.stringify({
    jsonrpc: '2.0', id: 1, method: 'initialize', params: {},
  }));
  ok('foreign Host header is refused (421/403)', badHost.status === 421 || badHost.status === 403,
    `got ${badHost.status}`);
  const goodHost = await rawPost(LOCAL, '/mcp', new URL(LOCAL).host, JSON.stringify({
    jsonrpc: '2.0', id: 1, method: 'initialize', params: {},
  }));
  ok("the listener's own Host reaches the bearer check (401, not 421)",
    goodHost.status === 401, `got ${goodHost.status}`);

  // ------------------------------------------------------------------ DCR
  section('3. Dynamic client registration');
  const reg = await req('/oauth/register', jsonPost({
    redirect_uris: [REDIRECT],
    client_name: 'M1 self-test',
    token_endpoint_auth_method: 'none',
    grant_types: ['authorization_code', 'refresh_token'],
    response_types: ['code'],
  }));
  ok('registration returns 201', reg.status === 201, `got ${reg.status} ${reg.text.slice(0, 120)}`);
  const clientId = reg.json?.client_id;
  ok('client_id returned', typeof clientId === 'string' && clientId.length >= 16);

  const badRedirect = await req('/oauth/register', jsonPost({ redirect_uris: ['https://attacker.example/cb'] }));
  ok('non-Google redirect_uri is rejected', badRedirect.status === 400 && badRedirect.json?.error === 'invalid_redirect_uri',
    `${badRedirect.status} ${badRedirect.json?.error}`);

  // --------------------------------------------- pairing window is closed
  section('4. Pairing window closed (default)');
  const verifier = b64url(randomBytes(32));
  const challenge = b64url(createHash('sha256').update(verifier).digest());
  const authorizeQuery = new URLSearchParams({
    client_id: clientId,
    redirect_uri: REDIRECT,
    response_type: 'code',
    code_challenge: challenge,
    code_challenge_method: 'S256',
    scope: 'bridge',
    state: 'selftest-state',
    resource: BASE + '/mcp',
  }).toString();

  const closed = await req('/oauth/authorize?' + authorizeQuery);
  ok('authorize answers 200 with an informational page', closed.status === 200, `got ${closed.status}`);
  ok('closed page shows no pairing code', pairingCodeFrom(closed.text) === null);
  // Assert the shape rather than a list of words: the page must carry no
  // pairing code, no <code> block, and nothing that looks like a path or a
  // version string.
  const pathRe = /[A-Za-z]:\\/;   // one literal backslash, as HTML shows it
  const versionRe = /\bv?\d+\.\d+\.\d+/;
  // Guard against writing a regex that can never match: these must fire on
  // known-bad strings, otherwise the assertion below would always pass.
  ok('the leak detectors actually fire on known-bad input',
    pathRe.test('C:\\Users\\me\\proj') && versionRe.test('0.1.0-m1'),
    'detector regex is broken');
  ok('closed page leaks no pairing code, path or version',
    !/<code>/i.test(closed.text) && !/[0-9a-f]{48}/.test(closed.text) &&
    !pathRe.test(closed.text) && !versionRe.test(closed.text),
    closed.text.slice(0, 200));

  const statusClosed = await panelReq('/api/status');
  ok('no pending pairing was created while closed',
    statusClosed.status === 200 && (statusClosed.json?.pairings || []).length === 0,
    JSON.stringify(statusClosed.json?.pairings));

  // ------------------------------------------------------------- pairing
  section('5. Pairing flow');
  const open = await panelReq('/api/pairing/open', panelPost({}));
  ok('pairing window opens from the panel', open.status === 200 && open.json?.open === true);

  const waiting = await req('/oauth/authorize?' + authorizeQuery);
  ok('authorize returns the waiting page', waiting.status === 200);
  const pairingCode = pairingCodeFrom(waiting.text);
  ok('waiting page shows a 48-hex pairing code', pairingCode !== null, waiting.text.slice(0, 200));
  ok('waiting page sends no-store', (waiting.headers.get('cache-control') || '').includes('no-store'));
  ok('waiting page sets X-Frame-Options: DENY', waiting.headers.get('x-frame-options') === 'DENY');
  ok('waiting page has a strict CSP', (waiting.headers.get('content-security-policy') || '').includes("default-src 'none'"));

  const pending = await panelReq('/api/status');
  ok('one pending pairing is listed', (pending.json?.pairings || []).length === 1);
  const pendingRow = pending.json?.pairings?.[0];
  ok('pending row exposes client_name / client_ip / redirect_uri for review',
    pendingRow?.redirect_uri === REDIRECT && pendingRow?.client_ip?.length > 0 &&
    pendingRow?.client_name === 'M1 self-test',
    JSON.stringify(pendingRow));

  const wrongCode = await panelReq('/api/pairing/approve', panelPost({ code: 'a'.repeat(48) }));
  ok('approving a wrong pairing code fails', wrongCode.status === 404, `got ${wrongCode.status}`);

  const approve = await panelReq('/api/pairing/approve', panelPost({ code: pairingCode }));
  ok('approving the pairing code succeeds', approve.status === 200 && approve.json?.approved === true);

  // The waiting page polls with ?pair=<code>; once approved it redirects.
  const polled = await req('/oauth/authorize?pair=' + pairingCode);
  ok('approved pairing redirects (302)', polled.status === 302, `got ${polled.status}`);
  const location = polled.headers.get('location') || '';
  const redirect = new URL(location);
  ok('redirect target is the registered Google callback', redirect.origin + redirect.pathname === REDIRECT,
    location.slice(0, 80));
  ok('redirect carries state', redirect.searchParams.get('state') === 'selftest-state');
  const code = redirect.searchParams.get('code');
  ok('redirect carries an authorization code', !!code);

  // A second poll must not mint a second code. Assert the exact shape: the
  // closed page, with no pairing code on it.
  const replayPage = await req('/oauth/authorize?pair=' + pairingCode);
  ok('a pairing code cannot be polled twice for a second code',
    replayPage.status === 200 && pairingCodeFrom(replayPage.text) === null,
    `status ${replayPage.status}`);

  // --------------------------------------------------------------- token
  section('6. Token endpoint');
  const tok = await req('/oauth/token', form({
    grant_type: 'authorization_code',
    code,
    client_id: clientId,
    redirect_uri: REDIRECT,
    code_verifier: verifier,
  }));
  ok('code exchange returns 200', tok.status === 200, `got ${tok.status} ${tok.text.slice(0, 140)}`);
  const access = tok.json?.access_token;
  const refresh = tok.json?.refresh_token;
  ok('access_token + refresh_token issued', !!access && !!refresh);
  ok('token_type is Bearer', tok.json?.token_type === 'Bearer');
  ok('scope is bridge', tok.json?.scope === 'bridge');

  const badVerifier = await req('/oauth/token', form({
    grant_type: 'authorization_code', code, client_id: clientId, redirect_uri: REDIRECT,
    code_verifier: b64url(randomBytes(32)),
  }));
  ok('a reused code is rejected (single use)', badVerifier.status === 400 && badVerifier.json?.error === 'invalid_grant',
    `${badVerifier.status} ${badVerifier.json?.error}`);

  // ----------------------------------------------------------------- MCP
  section('7. MCP without a token');
  const noToken = await mcp('', 'initialize', {
    protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'selftest', version: '1' },
  });
  ok('unauthenticated /mcp returns 401', noToken.status === 401, `got ${noToken.status}`);
  ok('401 carries WWW-Authenticate', (noToken.headers.get('www-authenticate') || '') !== '');

  const getMcp = await req('/mcp', { method: 'GET' });
  ok('GET /mcp returns 405', getMcp.status === 405, `got ${getMcp.status}`);

  section('8. MCP handshake');
  const init = await mcp(access, 'initialize', {
    protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'selftest', version: '1' },
  });
  ok('initialize returns 200', init.status === 200, `got ${init.status} ${init.text.slice(0, 160)}`);
  const result = init.json?.result;
  ok('negotiated protocol version is 2025-11-25', result?.protocolVersion === '2025-11-25', result?.protocolVersion);
  ok('server advertises the tools capability', !!result?.capabilities?.tools);
  ok('server instructions present', typeof result?.instructions === 'string' && result.instructions.length > 0);

  const list = await mcp(access, 'tools/list', {}, 2);
  ok('tools/list returns 200', list.status === 200, `got ${list.status}`);
  const tools = list.json?.result?.tools || [];
  const expectedTools = ['workspace_status', 'list_directory', 'search_files', 'read_file',
    'read_project_files', 'read_image', 'read_handoff',
    'write_file', 'write_project_files', 'apply_patch',
    'delete_file', 'list_trash', 'restore_file',
    'git_status', 'git_diff', 'git_log', 'git_exec', 'approval_status',
    'write_handoff'];
  const listed = tools.map((t) => t.name);
  for (const name of expectedTools) {
    ok(`${name} is listed`, listed.includes(name), listed.join(','));
  }
  // Every tool must carry the full annotation set: the platform treats a
  // missing annotation as most dangerous (docs/TOOLS.md §1).
  const mutating = new Set(['write_file', 'write_project_files', 'apply_patch',
    'delete_file', 'restore_file', 'git_exec', 'approval_status', 'write_handoff',
    'run_command', 'run_task', 'stop_command']);
  // A command can delete things and reach the network, so both command tools
  // are destructive and open-world; stop_command ends a process tree, which is
  // destructive but reaches nothing outside this machine.
  const destructive = new Set(['delete_file', 'git_exec',
    'run_command', 'run_task', 'stop_command']);
  const openWorld = new Set(['git_exec', 'run_command', 'run_task']);
  for (const t of tools) {
    ok(`${t.name} declares readOnlyHint=${!mutating.has(t.name)}`,
      t.annotations?.readOnlyHint === !mutating.has(t.name), JSON.stringify(t.annotations));
    ok(`${t.name} declares destructiveHint=${destructive.has(t.name)}`,
      t.annotations?.destructiveHint === destructive.has(t.name));
    ok(`${t.name} declares openWorldHint=${openWorld.has(t.name)}`,
      t.annotations?.openWorldHint === openWorld.has(t.name));
    ok(`${t.name} has no outputSchema`, t.outputSchema === undefined);
    ok(`${t.name} has a description`, typeof t.description === 'string' && t.description.length > 0);
  }
  // The model fills arguments from the schema alone, so each parameter needs
  // its own description.
  for (const t of tools) {
    const props = t.inputSchema?.properties || {};
    for (const [name, p] of Object.entries(props)) {
      ok(`${t.name}.${name} is described`, typeof p?.description === 'string' && p.description.length > 0);
    }
  }

  // -------------------------------------------------- zero permissions
  section('9. Zero-permission start');
  const denied = await mcp(access, 'tools/call', { name: 'workspace_status', arguments: {} }, 3);
  ok('tools/call on an ungranted connection is refused', denied.status === 200 && denied.json?.result?.isError === true,
    denied.text.slice(0, 160));
  const deniedText = denied.json?.result?.content?.[0]?.text || '';
  ok('refusal is a structured JSON error', deniedText.includes('"status"') && deniedText.includes('denied'),
    deniedText.slice(0, 120));
  ok('refusal explains how to get access', /grant/i.test(deniedText));

  // Every M2 read tool must be refused the same way. A tool that answered
  // before the grant would be a hole in the permission model.
  const ungranted = [
    ['list_directory', { project: 'selftest' }],
    ['read_file', { project: 'selftest', path: 'README.md' }],
    ['search_files', { project: 'selftest', pattern: 'x' }],
    ['read_project_files', { project: 'selftest', paths: ['README.md'] }],
    ['read_image', { project: 'selftest', path: 'x.png' }],
    ['read_handoff', { project: 'selftest' }],
    ['write_handoff', { project: 'selftest', content: '## Goal\nx\n' }],
  ];
  for (const [name, args] of ungranted) {
    const r = await mcp(access, 'tools/call', { name, arguments: args });
    const text = r.json?.result?.content?.[0]?.text || '';
    ok(`${name} is refused without a grant`, r.json?.result?.isError === true && text.includes('"denied"'),
      text.slice(0, 120));
  }

  const statusAfterPair = await panelReq('/api/status');
  const conns = statusAfterPair.json?.connections || [];
  ok('exactly one connection exists', conns.length === 1, JSON.stringify(conns));
  const connId = conns[0]?.id;
  ok('connection id is a 32-hex id', /^[0-9a-f]{32}$/.test(connId || ''), connId);
  const policyRows = Object.values(statusAfterPair.json?.policies || {}).flat();
  ok('approving a pairing wrote no policies rows', policyRows.length === 0,
    JSON.stringify(statusAfterPair.json?.policies));

  // ---------------------------------------------- explicit grant + call
  section('10. Explicit grant');
  const wsPath = process.env.SELFTEST_WORKSPACE;
  if (!wsPath) {
    // This section proves the core acceptance criterion: an explicitly granted
    // connection can call a tool. Skipping it silently would report a green
    // run with that unproven.
    skip('explicit grant + successful tools/call', 'set SELFTEST_WORKSPACE to a project directory');
  } else {
    // The read-tool cases below need a file that exists and a .git directory,
    // otherwise they would prove "not found" instead of the guard that is
    // meant to be under test. Make them true rather than assuming a caller
    // supplied a suitable directory.
    const { mkdirSync, writeFileSync, existsSync, statSync, readFileSync, rmSync } = await import('node:fs');
    const { join } = await import('node:path');
    mkdirSync(join(wsPath, '.git'), { recursive: true });
    if (!existsSync(join(wsPath, '.git', 'config'))) {
      writeFileSync(join(wsPath, '.git', 'config'), '[core]\n');
    }
    if (!existsSync(join(wsPath, 'README.md'))) {
      writeFileSync(join(wsPath, 'README.md'), '# selftest\n\npackage sample\n');
    }

    const addWs = await panelReq('/api/workspaces', panelPost({ id: 'selftest', path: wsPath, is_default: true }));
    ok('workspace registered', addWs.status === 200, `${addWs.status} ${addWs.text.slice(0, 120)}`);

    const grant = await panelReq('/api/policies/grant', panelPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'read', decision: 'allow',
    }));
    ok('read permission granted explicitly', grant.status === 200 && grant.json?.granted === true);

    // The panel reads /api/status to render the grant UI. A field-name
    // mismatch here once made every workspace show as "not granted" while the
    // database said otherwise, and nothing else caught it.
    const afterGrant = await panelReq('/api/status');
    const row = (afterGrant.json?.policies?.[connId] || [])[0];
    ok('the grant is visible to the panel as snake_case fields',
      row?.workspace_id === 'selftest' && row?.read === 'allow' && typeof row?.revision === 'number' &&
      typeof row?.granted_at === 'number',
      JSON.stringify(row));
    ok('the grant shows every other permission key as deny',
      row?.write === 'deny' && row?.delete === 'deny' && row?.push === 'deny' && row?.command === 'deny',
      JSON.stringify(row));

    const allowed = await mcp(access, 'tools/call', { name: 'workspace_status', arguments: {} }, 4);
    ok('granted tools/call succeeds', allowed.status === 200 && allowed.json?.result?.isError !== true,
      allowed.text.slice(0, 200));
    const body = allowed.json?.result?.content?.[0]?.text || '';
    let parsed = null;
    try { parsed = JSON.parse(body); } catch { /* checked below */ }
    ok('result is JSON inside TextContent', parsed !== null, body.slice(0, 120));
    ok('result lists the granted workspace', parsed?.workspaces?.some((w) => w.id === 'selftest'), body.slice(0, 200));
    ok('result carries no structuredContent', allowed.json?.result?.structuredContent === undefined);

    // ------------------------------------------- M2 read tools, granted
    section('10b. Read tools with a grant');
    const callTool = async (name, args) => {
      const r = await mcp(access, 'tools/call', { name, arguments: args });
      let p = null;
      try { p = JSON.parse(r.json?.result?.content?.[0]?.text || ''); } catch { /* checked by caller */ }
      return { r, p, text: r.json?.result?.content?.[0]?.text || '' };
    };

    const ls = await callTool('list_directory', { project: 'selftest' });
    ok('list_directory succeeds', ls.r.json?.result?.isError !== true, ls.text.slice(0, 160));
    ok('list_directory returns entries', Array.isArray(ls.p?.entries), ls.text.slice(0, 160));
    ok('list_directory reports its path', typeof ls.p?.path === 'string');

    const rf = await callTool('read_file', { project: 'selftest', path: 'README.md' });
    ok('read_file succeeds on a file that exists', rf.r.json?.result?.isError !== true, rf.text.slice(0, 160));
    ok('read_file numbers its lines', typeof rf.p?.content === 'string' && /^\s*1\t/.test(rf.p.content),
      String(rf.p?.content).slice(0, 80));
    ok('read_file reports the line count', typeof rf.p?.lines === 'number');

    // ------------------------------------- large files, read in pieces
    section('10a. Large files');
    const bigPath = join(wsPath, 'big.log');
    const bigLines = 40000;
    const bigBody = Array.from({ length: bigLines },
      (_, i) => `12-10 10:00:${String(i % 60).padStart(2, '0')}.000  I tag: log line ${i} ${'x'.repeat(40)}`).join('\n') + '\n';
    writeFileSync(bigPath, bigBody);
    const bigSize = statSync(bigPath).size;
    ok('the fixture is past the whole-file limit', bigSize > 256 * 1024, `${bigSize} bytes`);

    const whole = await callTool('read_file', { project: 'selftest', path: 'big.log' });
    ok('reading a large file whole is refused', whole.r.json?.result?.isError === true, whole.text.slice(0, 160));
    ok('the refusal says how to read it in pieces', /start_line/.test(whole.text), whole.text.slice(0, 200));

    const first = await callTool('read_file', { project: 'selftest', path: 'big.log', start_line: 1, end_line: 50 });
    ok('a line range of a large file succeeds', first.r.json?.result?.isError !== true, first.text.slice(0, 160));
    ok('the range returns the lines asked for', first.p?.start_line === 1 && first.p?.end_line === 50,
      `${first.p?.start_line}-${first.p?.end_line}`);
    ok('the range carries the right content', String(first.p?.content).includes('log line 0') &&
      !String(first.p?.content).includes('log line 50'), String(first.p?.content).slice(0, 120));
    ok('the range says more of the file follows', first.p?.has_more === true, first.text.slice(0, 160));

    const tail = await callTool('read_file', { project: 'selftest', path: 'big.log', start_line: bigLines - 5, end_line: bigLines });
    ok('the last page of a large file succeeds', tail.r.json?.result?.isError !== true, tail.text.slice(0, 160));
    ok('the last page does not claim more follows', tail.p?.has_more !== true, tail.text.slice(0, 160));

    // ------------------------------------- searching an ignored directory
    section('10a2. Searching ignored directories');
    // A marker unique to this run, so the assertions do not depend on what the
    // caller's workspace happens to contain: the documented command runs this
    // against C:/Code/cyrene-bridge, where the bare word "needle" already
    // appears in the test sources and in .cache/review.
    const marker = 'selftest-ignored-marker-' + randomBytes(6).toString('hex');
    mkdirSync(join(wsPath, '.cache', 'boot'), { recursive: true });
    writeFileSync(join(wsPath, '.cache', 'boot', 'logcat.txt'), `FATAL: ${marker} in the log\n`);

    const pruned = await callTool('search_files', { project: 'selftest', pattern: marker });
    ok('the default search skips .cache', (pruned.p?.hits || []).length === 0, pruned.text.slice(0, 160));
    const included = await callTool('search_files', { project: 'selftest', pattern: marker, include_ignored: true });
    ok('include_ignored finds a file under .cache', (included.p?.hits || []).length === 1, included.text.slice(0, 200));
    ok('the include_ignored hit is the file we wrote',
      String(included.p?.hits?.[0]?.path || '').endsWith('.cache/boot/logcat.txt'), included.text.slice(0, 200));
    const scoped = await callTool('search_files', { project: 'selftest', pattern: marker, path: '.cache' });
    ok('a search scoped to .cache finds it too', (scoped.p?.hits || []).length === 1, scoped.text.slice(0, 200));
    // A hit path has to be usable with read_file, which resolves against the
    // workspace: a path relative to the searched subtree would read a
    // different file when one of the same name exists at the root.
    ok('a scoped hit path is workspace-relative',
      String(scoped.p?.hits?.[0]?.path || '').includes('.cache'), scoped.text.slice(0, 200));
    ok('the search reports what it scanned', typeof included.p?.scanned === 'string', included.text.slice(0, 160));

    // The guard's refusals apply to the walk too: .git and the bridge state
    // directory must not be searchable even with include_ignored.
    section('10a3. The walk honours the guard');
    mkdirSync(join(wsPath, '.git'), { recursive: true });
    writeFileSync(join(wsPath, '.git', 'config'), `url = https://user:${marker}-TOKEN@github.com/me/r.git\n`);
    const gitHit = await callTool('search_files', { project: 'selftest', pattern: marker, include_ignored: true });
    const gitLeak = (gitHit.p?.hits || []).find((h) => String(h.path).includes('.git'));
    ok('search_files does not return .git credentials', gitLeak === undefined,
      JSON.stringify(gitLeak || null).slice(0, 200));
    const gitRead = await callTool('read_file', { project: 'selftest', path: '.git/config' });
    ok('read_file refuses .git too', /protected_path/.test(gitRead.text), gitRead.text.slice(0, 160));

    const sf = await callTool('search_files', { project: 'selftest', pattern: 'package' });
    ok('search_files succeeds', sf.r.json?.result?.isError !== true, sf.text.slice(0, 160));
    ok('search_files reports hits and a scan count', Array.isArray(sf.p?.hits) && typeof sf.p?.files_scanned === 'number',
      sf.text.slice(0, 160));

    const batch = await callTool('read_project_files', { project: 'selftest', paths: ['README.md'] });
    ok('read_project_files succeeds', batch.r.json?.result?.isError !== true, batch.text.slice(0, 160));
    ok('read_project_files counts what it read', batch.p?.read === 1, batch.text.slice(0, 160));

    const ho = await callTool('read_handoff', { project: 'selftest' });
    ok('read_handoff succeeds even when the note is absent', ho.r.json?.result?.isError !== true, ho.text.slice(0, 160));
    ok('read_handoff reports whether the note exists', typeof ho.p?.exists === 'boolean');

    // --------------------------------------------- path guard, negative
    section('10c. Path guard');
    for (const [label, path] of [
      ['parent reference', '../outside.txt'],
      ['deep parent reference', 'src/../../outside.txt'],
      ['absolute path elsewhere', process.platform === 'win32' ? 'C:/Windows/System32/drivers/etc/hosts' : '/etc/hosts'],
    ]) {
      const esc = await callTool('read_file', { project: 'selftest', path });
      ok(`read_file refuses ${label}`, esc.r.json?.result?.isError === true, esc.text.slice(0, 120));
      ok(`${label} is reported as outside the workspace`, /outside_workspace/.test(esc.text), esc.text.slice(0, 160));
    }
    const gitDir = await callTool('read_file', { project: 'selftest', path: '.git/config' });
    ok('read_file refuses the .git directory', /protected_path/.test(gitDir.text), gitDir.text.slice(0, 160));
    const badGlob = await callTool('search_files', { project: 'selftest', pattern: 'x', glob: '../*' });
    ok('search_files refuses a glob with a path separator', badGlob.r.json?.result?.isError === true,
      badGlob.text.slice(0, 120));
    const badRe = await callTool('search_files', { project: 'selftest', pattern: 'func(' });
    ok('an invalid regex is reported, not thrown', /invalid_pattern/.test(badRe.text), badRe.text.slice(0, 160));

    // M4 makes `command` grantable, but it never becomes allow: a command can
    // do anything the bridge's own user can do, so every one is confirmed on
    // its own card. Asking for allow is clamped to ask rather than refused.
    const cmdGrant = await panelReq('/api/policies/grant', panelPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'command', decision: 'allow',
    }));
    ok('command permission is granted but clamped to ask', cmdGrant.status === 200 &&
      cmdGrant.json?.decision === 'ask', `status ${cmdGrant.status} decision ${cmdGrant.json?.decision}`);
    const cmdDeny = await panelReq('/api/policies/grant', panelPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'command', decision: 'deny',
    }));
    ok('command permission can be set back to deny', cmdDeny.status === 200 &&
      cmdDeny.json?.decision === 'deny', `status ${cmdDeny.status} decision ${cmdDeny.json?.decision}`);

    // ------------------------------------------- M3: write and approval
    section('10d. Write tools and approval');
    const deniedWrite = await callTool('write_file', { project: 'selftest', path: 'x.txt', content: 'x\n' });
    ok('a write is refused while write is deny', deniedWrite.r.json?.result?.isError === true, deniedWrite.text.slice(0, 160));
    // The message is JSON, so the quotes around the permission are escaped.
    ok('the refusal names the permission', deniedWrite.text.includes('write') && /write/.test(String(deniedWrite.p?.message || '')),
      deniedWrite.text.slice(0, 200));
    ok('nothing was written', !existsSync(join(wsPath, 'x.txt')), 'x.txt exists');

    // Grant write as ask: the call now creates a request and writes nothing.
    const grantAsk = await panelReq('/api/policies/grant', panelPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'write', decision: 'ask',
    }));
    ok('write permission can be granted as ask', grantAsk.status === 200, grantAsk.text.slice(0, 120));

    const asked = await callTool('write_file', { project: 'selftest', path: 'asked.txt', content: 'pending\n' });
    ok('an ask decision returns a pending request, not an error', asked.r.json?.result?.isError !== true,
      asked.text.slice(0, 160));
    ok('the pending result carries a request id', /^apr_/.test(String(asked.p?.request_id || '')), asked.text.slice(0, 160));
    ok('the pending result says how to collect the answer', /approval_status/.test(String(asked.p?.next_step || '')),
      asked.text.slice(0, 200));
    ok('nothing was written before the decision', !existsSync(join(wsPath, 'asked.txt')), 'asked.txt exists');

    const pending = await panelReq('/api/approvals');
    const waiting = pending.json?.approvals || [];
    ok('the panel lists the pending request', waiting.length === 1, JSON.stringify(waiting).slice(0, 200));
    ok('the card shows the diff', typeof waiting[0]?.diff === 'string' && waiting[0].diff.length > 0,
      JSON.stringify(waiting[0]?.diff || '').slice(0, 120));
    ok('the card shows what would change', typeof waiting[0]?.impact === 'string' && waiting[0].impact.length > 0);

    // A decision the card did not offer must be refused.
    const notOffered = await panelReq('/api/approvals/decide', panelPost({
      id: waiting[0].id, decision: 'allow_similar',
    }));
    ok('a decision the card did not offer is refused', notOffered.status === 400, `got ${notOffered.status}`);

    const decided = await panelReq('/api/approvals/decide', panelPost({
      id: waiting[0].id, decision: 'allow_once',
    }));
    ok('the owner can approve the request', decided.status === 200 && decided.json?.decided === true,
      decided.text.slice(0, 160));

    // The model collects the result, which carries the change out.
    const collected = await callTool('approval_status', { request_id: String(asked.p?.request_id) });
    ok('approval_status reports the approval', collected.p?.status === 'approved', collected.text.slice(0, 200));
    ok('the approved write was carried out', existsSync(join(wsPath, 'asked.txt')), 'asked.txt missing');
    ok('the file has the content that was approved',
      readFileSync(join(wsPath, 'asked.txt'), 'utf8') === 'pending\n', 'content differs');

    // A refused request writes nothing.
    const refused = await callTool('write_file', { project: 'selftest', path: 'refused.txt', content: 'no\n' });
    const refusedId = String(refused.p?.request_id || '');
    const deny = await panelReq('/api/approvals/decide', panelPost({ id: refusedId, decision: 'deny' }));
    ok('the owner can refuse a request', deny.status === 200, deny.text.slice(0, 160));
    const afterDeny = await callTool('approval_status', { request_id: refusedId });
    ok('a refused request reports denied', afterDeny.p?.status === 'denied', afterDeny.text.slice(0, 200));
    ok('a refused request wrote nothing', !existsSync(join(wsPath, 'refused.txt')), 'refused.txt exists');

    // Grant write as allow: the change happens without a card.
    await panelReq('/api/policies/grant', panelPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'write', decision: 'allow',
    }));
    const direct = await callTool('write_file', { project: 'selftest', path: 'direct.txt', content: 'direct\n' });
    ok('an allow decision writes without a card', direct.r.json?.result?.isError !== true, direct.text.slice(0, 160));
    ok('the file was written', readFileSync(join(wsPath, 'direct.txt'), 'utf8') === 'direct\n');
    ok('the result carries a diff', typeof direct.p?.diff === 'string' && direct.p.diff.includes('+direct'),
      String(direct.p?.diff).slice(0, 120));

    // A conflict is refused rather than overwriting.
    const stale = { exists: true, size: 1, mtime_ns: 0, hash: 'deadbeef' };
    const conflict = await callTool('write_file', {
      project: 'selftest', path: 'direct.txt', content: 'mine\n', expected_state: stale, overwrite: true,
    });
    ok('a stale expected_state is refused', /save_conflict/.test(conflict.text), conflict.text.slice(0, 200));
    ok('the file was not overwritten', readFileSync(join(wsPath, 'direct.txt'), 'utf8') === 'direct\n');

    // push never becomes allow.
    const pushGrant = await panelReq('/api/policies/grant', panelPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'push', decision: 'allow',
    }));
    ok('push cannot be granted as allow', pushGrant.json?.decision === 'ask', pushGrant.text.slice(0, 160));

    // ------------------------------------------------ M5: handoff + guard
    section('10e. Handoff note');
    const handoffAbs = join(wsPath, '.agents', 'handoff.md');
    if (existsSync(handoffAbs)) rmSync(handoffAbs);

    const incomplete = await callTool('write_handoff', {
      project: 'selftest', content: '## Goal\nonly a goal\n',
    });
    ok('a note missing sections is refused', incomplete.r.json?.result?.isError === true, incomplete.text.slice(0, 160));
    ok('the refusal lists what is missing',
      Array.isArray(incomplete.p?.missing_sections) && incomplete.p.missing_sections.includes('Next'),
      incomplete.text.slice(0, 200));
    ok('the refusal carries a template', typeof incomplete.p?.template === 'string');
    ok('an incomplete note wrote nothing', !existsSync(handoffAbs));

    const fullNote = ['## Goal', 'ship M5', '', '## Done', '- the tools', '', '## Next', '- the review',
      '', '## Blockers', 'none', '', '## Verify', 'go test ./...', '', '## Files',
      '- internal/mcpserver/tools_handoff.go', ''].join('\n');
    const written = await callTool('write_handoff', {
      project: 'selftest', content: fullNote, source: 'selftest',
    });
    ok('a complete note is written', written.r.json?.result?.isError !== true, written.text.slice(0, 200));
    ok('the note is on disk', existsSync(handoffAbs));
    const noteBody = readFileSync(handoffAbs, 'utf8');
    ok('the tool wrote the Updated line itself',
      /^## Updated\n\d{4}-\d{2}-\d{2}T/m.test(noteBody), noteBody.slice(-160));
    ok('the Updated line names the source', noteBody.includes('by selftest'), noteBody.slice(-160));
    ok('every required heading is present',
      ['Goal', 'Done', 'Next', 'Blockers', 'Verify', 'Files'].every((h) => noteBody.includes('## ' + h)));

    const readBack = await callTool('read_handoff', { project: 'selftest' });
    ok('read_handoff returns the note', readBack.p?.exists === true, readBack.text.slice(0, 160));
    ok('read_handoff reports the state write_handoff needs',
      typeof readBack.p?.state === 'object' && readBack.p.state !== null && readBack.p.state.exists === true,
      readBack.text.slice(0, 200));

    // Replacing a note needs overwrite, so the previous session's note is not
    // lost by accident.
    const noOverwrite = await callTool('write_handoff', { project: 'selftest', content: fullNote });
    ok('replacing a note without overwrite is refused', noOverwrite.p?.status === 'exists',
      noOverwrite.text.slice(0, 160));

    // -------------------------------------------------- M5: the loop guard
    section('10f. Loop guard');
    const loopArgs = { project: 'selftest', path: 'README.md' };
    let loopRefused = null;
    for (let i = 0; i < 5; i++) {
      const r = await callTool('read_file', loopArgs);
      if (r.p?.status === 'loop_detected') { loopRefused = r; break; }
    }
    ok('a repeated identical call is refused', loopRefused !== null,
      'five identical reads were all carried out');
    if (loopRefused) {
      ok('the refusal says how many times', typeof loopRefused.p?.repeats === 'number',
        loopRefused.text.slice(0, 160));
      ok('the refusal is an error result', loopRefused.r.json?.result?.isError === true);
      ok('the refusal says how to collect a pending answer',
        /approval_status/.test(String(loopRefused.p?.next_step || '')), loopRefused.text.slice(0, 240));
    }
    // Polling is not a loop: approval_status is exempt by design.
    const polled = await callTool('approval_status', { request_id: 'apr_does_not_exist' });
    ok('approval_status polling is not treated as a loop', polled.p?.status !== 'loop_detected',
      polled.text.slice(0, 160));

    // ------------------------------------------------- M5: the audit export
    section('10g. Audit export');
    const exported = await panelReq('/api/audit/export');
    ok('the export returns CSV', exported.status === 200, `got ${exported.status}`);
    ok('the export declares its type', /^text\/csv/.test(exported.headers.get('content-type') || ''),
      exported.headers.get('content-type'));
    ok('the export is a download',
      (exported.headers.get('content-disposition') || '').includes('attachment'),
      exported.headers.get('content-disposition'));
    ok('the export is not cached', exported.headers.get('cache-control') === 'no-store',
      exported.headers.get('cache-control'));
    ok('the export starts with the header row', exported.text.startsWith('time,connection_id,workspace_id,tool'),
      exported.text.slice(0, 80));
    ok('the export carries the calls this run made', exported.text.includes('read_file'),
      exported.text.slice(0, 200));
    // No cell may start a formula: the log holds values the model chose.
    let formulaCells = 0;
    for (const line of exported.text.split('\n').slice(1)) {
      if (!line) continue;
      for (const cell of line.split(',')) {
        const bare = cell.replace(/^"/, '');
        if (/^[=+\-@]/.test(bare)) formulaCells++;
      }
    }
    ok('no exported cell starts a formula', formulaCells === 0, `${formulaCells} cells did`);
    const exportNoSession = await panelRaw('/api/audit/export');
    ok('the export needs a session', exportNoSession.status === 401, `got ${exportNoSession.status}`);

    // ------------------------------------------------ M5: the handoff panel
    section('10h. Handoff prompt and rules');
    const prompt = await panelReq('/api/handoff/prompt?workspace_id=selftest');
    ok('the panel returns a continuation prompt', prompt.status === 200, `got ${prompt.status}`);
    ok('the prompt tells the next session to read the handoff',
      /workspace_status/.test(prompt.json?.prompt || '') && /read_handoff/.test(prompt.json?.prompt || ''),
      String(prompt.json?.prompt || '').slice(0, 200));
    ok('the prompt names the workspace', String(prompt.json?.prompt || '').includes('selftest'));
    const promptUnknown = await panelReq('/api/handoff/prompt?workspace_id=nope');
    ok('an unknown workspace has no prompt', promptUnknown.status === 404, `got ${promptUnknown.status}`);

    const agentsAbs = join(wsPath, 'AGENTS.md');
    const before = existsSync(agentsAbs) ? readFileSync(agentsAbs, 'utf8') : null;
    const install = await panelReq('/api/handoff/rules', panelPost({ workspace_id: 'selftest' }));
    ok('the handoff rule is installed', install.status === 200 && install.json?.added === true,
      `${install.status} ${install.text.slice(0, 160)}`);
    const after = readFileSync(agentsAbs, 'utf8');
    ok('the rule mentions both handoff tools',
      after.includes('write_handoff') && after.includes('read_handoff'));
    if (before !== null) ok('an existing AGENTS.md was not replaced', after.startsWith(before),
      after.slice(0, 120));
    const installAgain = await panelReq('/api/handoff/rules', panelPost({ workspace_id: 'selftest' }));
    ok('installing twice adds one copy', installAgain.json?.added === false, installAgain.text.slice(0, 160));
    ok('the file has one copy of the rule',
      (readFileSync(agentsAbs, 'utf8').match(/cyrene-bridge:handoff-rules/g) || []).length === 1);
    const rulesNoSession = await panelRaw('/api/handoff/rules', panelPost({ workspace_id: 'selftest' }));
    ok('installing the rule needs a session', rulesNoSession.status === 401, `got ${rulesNoSession.status}`);

    const revoke = await panelReq('/api/policies/revoke', panelPost({ connection_id: connId, workspace_id: 'selftest' }));
    ok('grant can be revoked', revoke.status === 200);
    const afterRevoke = await mcp(access, 'tools/call', { name: 'workspace_status', arguments: {} }, 5);
    ok('after revocation the call is refused again', afterRevoke.json?.result?.isError === true,
      afterRevoke.text.slice(0, 120));
  }

  // -------------------------------------------------------------- refresh
  section('11. Refresh without rotation');
  const refreshed = await req('/oauth/token', form({
    grant_type: 'refresh_token', refresh_token: refresh, client_id: clientId,
  }));
  ok('refresh returns 200', refreshed.status === 200, `got ${refreshed.status} ${refreshed.text.slice(0, 120)}`);
  ok('a new access token is issued', !!refreshed.json?.access_token && refreshed.json.access_token !== access);
  ok('the refresh token is unchanged (no rotation)', refreshed.json?.refresh_token === refresh,
    'rotated refresh tokens make Google re-prompt for linking');

  const newAccess = refreshed.json?.access_token;
  const init2 = await mcp(newAccess, 'initialize', {
    protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'selftest', version: '1' },
  });
  ok('the refreshed access token works on /mcp', init2.status === 200, `got ${init2.status}`);

  // ------------------------------------------------- hashes only in the DB
  section('11b. Secrets are stored as hashes');
  const dbPath = process.env.SELFTEST_DB;
  if (!dbPath) {
    skip('secrets are stored as hashes', 'set SELFTEST_DB to the state directory data.sqlite');
  } else {
    const { DatabaseSync } = await import('node:sqlite');
    const db = new DatabaseSync(dbPath, { readOnly: true });
    const plaintexts = [access, refresh, newAccess, pairingCode, code];
    const columns = [
      ['oauth_tokens', 'key'],
      ['oauth_codes', 'key'],
      ['oauth_pending', 'key'],
      ['oauth_clients', 'client_secret_hash'],
    ];
    let leaked = [];
    let nonHash = [];
    for (const [table, col] of columns) {
      for (const row of db.prepare(`SELECT ${col} AS v FROM ${table} WHERE ${col} IS NOT NULL`).all()) {
        if (plaintexts.includes(row.v)) leaked.push(`${table}.${col}`);
        if (!/^[0-9a-f]{64}$/.test(row.v)) nonHash.push(`${table}.${col}=${row.v.slice(0, 12)}`);
      }
    }
    ok('no plaintext token, code or pairing code is in the database', leaked.length === 0, leaked.join(','));
    ok('every stored secret is a 64-hex SHA-256 digest', nonHash.length === 0, nonHash.join(','));
    const auditRows = db.prepare('SELECT args_summary FROM audit').all().map((r) => r.args_summary);
    // The summaries carry paths and counts so a call can be traced afterwards,
    // but never file content (docs/SECURITY.md §5.3).
    //
    // The check is against the content this script actually wrote, not against
    // hard-coded literals from some other fixture: an earlier version matched
    // /package main|^# /, neither of which appears in the files this run
    // creates, so a summary carrying a whole file passed it.
    const contentMarkers = ['package sample', 'log line ', 'needle in the log', 'FATAL:'];
    const leaksContent = (s) => contentMarkers.some((m) => s.includes(m));
    // The detector has to be able to fire, or the check above proves nothing.
    ok('the content-leak detector fires on a known leak',
      leaksContent('path=README.md content=package sample'), 'detector is inert');
    ok('every audit summary is a short shape, not file content',
      auditRows.length > 0 && auditRows.every((s) => typeof s === 'string' && s.length > 0 && s.length <= 200 &&
        !s.includes('\n') && !leaksContent(s)),
      JSON.stringify(auditRows.filter(leaksContent).slice(0, 5)));
    // The summaries do have to name what was touched, or the log is useless.
    ok('audit summaries name the path or the count',
      auditRows.some((s) => /^(path|pattern|files|workspaces|absent|mime)=|^pattern#/.test(s)),
      JSON.stringify(auditRows.slice(0, 5)));
    // A search pattern must not be stored verbatim: the model writes patterns
    // out of what it has read, so the text would land in the log and on the
    // panel. The two rejection markers are placeholders, not the pattern.
    const patternRows = auditRows.filter((s) => s.startsWith('pattern='));
    const verbatim = patternRows.filter((s) => !/^pattern=<(invalid|empty)>/.test(s));
    ok('no search pattern is stored verbatim', verbatim.length === 0,
      JSON.stringify(verbatim.slice(0, 3)));
    // And the digest form must actually be in use for a search that ran.
    ok('a completed search is audited by digest, not by text',
      auditRows.some((s) => /^pattern#[0-9a-f]+ len=\d+/.test(s)),
      JSON.stringify(auditRows.filter((s) => s.startsWith('pattern')).slice(0, 3)));
    db.close();
  }

  // ------------------------------------------------------- rate limiting
  section('12. Rate limiting');
  await panelReq('/api/pairing/open', panelPost({}));
  let got429 = false;
  let lastStatus = 0;
  let attempts = 0;
  // Well clear of the 5-per-10-minutes limit, so a looser limit is caught
  // rather than slipped past by a loop that happens to end at the boundary.
  for (let i = 0; i < 20; i++) {
    attempts++;
    const r = await req('/oauth/authorize?' + authorizeQuery);
    lastStatus = r.status;
    if (r.status === 429) { got429 = true; break; }
  }
  ok('hammering /oauth/authorize yields 429', got429, `last status ${lastStatus} after ${attempts} tries`);
  await panelReq('/api/pairing/close', panelPost({}));

  // ------------------------------------------------------------ panel ACL
  section('13. Panel is loopback-only');
  // A request that carries a proxy header came through the tunnel, so it is
  // treated as public even though the socket peer is 127.0.0.1.
  const proxied = await panelReq('/api/status', {
    headers: { 'CF-Connecting-IP': '203.0.113.7' },
  });
  ok('a request carrying CF-Connecting-IP to /api/* is rejected with 401',
    proxied.status === 401, `got ${proxied.status}`);
  const proxiedPanel = await panelReq('/', { headers: { 'X-Forwarded-For': '203.0.113.7' } });
  ok('a request carrying X-Forwarded-For to the panel HTML is rejected with 401',
    proxiedPanel.status === 401, `got ${proxiedPanel.status}`);
  // The DNS-rebinding attack: a page on evil.example resolves to 127.0.0.1, so
  // the socket peer is loopback and no proxy header is present. The Host
  // allowlist is what has to stop it, on every path.
  const port = new URL(LOCAL).port;
  const reboundStatus = await rawPost(LOCAL, '/api/status', `evil.example:${port}`, '{}');
  ok('DNS rebinding cannot read /api/status (421)', reboundStatus.status === 421,
    `got ${reboundStatus.status}`);
  const reboundWrite = await rawPost(LOCAL, '/api/pairing/open', `evil.example:${port}`, '{}');
  ok('DNS rebinding cannot open the pairing window (421)', reboundWrite.status === 421,
    `got ${reboundWrite.status}`);
  const reboundOauth = await rawPost(LOCAL, '/oauth/token', `evil.example:${port}`, '{}');
  ok('DNS rebinding cannot reach /oauth/token (421)', reboundOauth.status === 421,
    `got ${reboundOauth.status}`);
  if (SPLIT) {
    // The real thing: the public origin must refuse the panel entirely.
    const publicStatus = await req('/api/status');
    ok('the public origin refuses /api/status with 401', publicStatus.status === 401,
      `got ${publicStatus.status}`);
    const publicPanel = await req('/');
    ok('the public origin refuses the panel HTML with 401', publicPanel.status === 401,
      `got ${publicPanel.status}`);
    const publicPairing = await req('/api/pairing/open', jsonPost({}));
    ok('the public origin cannot open the pairing window', publicPairing.status === 401,
      `got ${publicPairing.status}`);
    const publicLogin = await req('/api/login', jsonPost({ password: PANEL_PASSWORD }));
    ok('the public origin cannot sign in to the panel', publicLogin.status === 401,
      `got ${publicLogin.status}`);
  }

  // ------------------------------------------------------------- cleanup
  section('14. Revocation');
  const revokeConn = await panelReq('/api/connections/revoke', panelPost({ connection_id: connId }));
  ok('connection revoked', revokeConn.status === 200 && revokeConn.json?.revoked === true);
  const afterRevoke = await mcp(access, 'tools/list', {}, 6);
  ok('revoked access token is rejected', afterRevoke.status === 401, `got ${afterRevoke.status}`);

  // ---------------------------------------------------------------- done
  console.log(`\n${passed} passed, ${failures.length} failed, ${skipped} skipped`);
  if (failures.length) {
    console.log('\x1b[31mFailures:\x1b[0m');
    for (const f of failures) console.log('  - ' + f);
    process.exit(1);
  }
  if (skipped > 0 && !process.env.SELFTEST_ALLOW_SKIPS) {
    console.log(`\x1b[33m${skipped} case(s) were skipped, so this run is not full coverage.\x1b[0m`);
    console.log('Set the variables named above, or SELFTEST_ALLOW_SKIPS=1 to accept a partial run.');
    process.exit(2);
  }
  console.log('\x1b[32mAll checks passed.\x1b[0m');
}

main().catch((err) => {
  console.error('\nself-test aborted:', err);
  process.exit(2);
});
