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
// by design, so when baseURL is public this must point at the local listener
// (default http://127.0.0.1:20130) and the script verifies that the public
// origin refuses the same calls with 401.

import { createHash, randomBytes } from 'node:crypto';
import { request as httpRequest } from 'node:http';

const BASE = (process.argv[2] || 'http://127.0.0.1:20130').replace(/\/+$/, '');
const LOCAL = (process.argv[3] || 'http://127.0.0.1:20130').replace(/\/+$/, '');
const SPLIT = BASE !== LOCAL;
const REDIRECT = 'https://oauth-redirect.googleusercontent.com/r/selftest';

let passed = 0;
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

// panelReq always dials the local listener: the panel API is loopback-only by
// design, so it is never reachable through the public origin.
async function panelReq(path, init = {}) {
  const res = await fetch(LOCAL + path, { redirect: 'manual', ...init });
  const text = await res.text();
  let json = null;
  try {
    json = JSON.parse(text);
  } catch {
    /* not JSON */
  }
  return { status: res.status, headers: res.headers, text, json };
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
  ok('closed page leaks no version or workspace data',
    !/cyrene-bridge v|version|workspace_count|\.sqlite/i.test(closed.text));

  const statusClosed = await panelReq('/api/status');
  ok('no pending pairing was created while closed',
    statusClosed.status === 200 && (statusClosed.json?.pairings || []).length === 0,
    JSON.stringify(statusClosed.json?.pairings));

  // ------------------------------------------------------------- pairing
  section('5. Pairing flow');
  const open = await panelReq('/api/pairing/open', jsonPost({}));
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
    pendingRow?.redirect_uri === REDIRECT && typeof pendingRow?.client_ip === 'string' && pendingRow?.client_name === 'M1 self-test',
    JSON.stringify(pendingRow));

  const wrongCode = await panelReq('/api/pairing/approve', jsonPost({ code: 'a'.repeat(48) }));
  ok('approving a wrong pairing code fails', wrongCode.status === 404, `got ${wrongCode.status}`);

  const approve = await panelReq('/api/pairing/approve', jsonPost({ code: pairingCode }));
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

  const replayPage = await req('/oauth/authorize?pair=' + pairingCode);
  ok('a pairing code cannot be polled twice for a second code', replayPage.status !== 302, `got ${replayPage.status}`);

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
  ok('workspace_status is listed', tools.some((t) => t.name === 'workspace_status'),
    tools.map((t) => t.name).join(','));
  const tool = tools.find((t) => t.name === 'workspace_status');
  ok('tool declares readOnlyHint=true', tool?.annotations?.readOnlyHint === true, JSON.stringify(tool?.annotations));
  ok('tool declares destructiveHint=false', tool?.annotations?.destructiveHint === false);
  ok('tool declares openWorldHint=false', tool?.annotations?.openWorldHint === false);
  ok('tool has no outputSchema (platform ignores structuredContent)', tool?.outputSchema === undefined);

  // -------------------------------------------------- zero permissions
  section('9. Zero-permission start');
  const denied = await mcp(access, 'tools/call', { name: 'workspace_status', arguments: {} }, 3);
  ok('tools/call on an ungranted connection is refused', denied.status === 200 && denied.json?.result?.isError === true,
    denied.text.slice(0, 160));
  const deniedText = denied.json?.result?.content?.[0]?.text || '';
  ok('refusal is a structured JSON error', deniedText.includes('"status"') && deniedText.includes('denied'),
    deniedText.slice(0, 120));
  ok('refusal explains how to get access', /grant/i.test(deniedText));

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
    console.log('  \x1b[33mSKIP\x1b[0m no SELFTEST_WORKSPACE set; skipping the granted-call case');
  } else {
    const addWs = await panelReq('/api/workspaces', jsonPost({ id: 'selftest', path: wsPath, is_default: true }));
    ok('workspace registered', addWs.status === 200, `${addWs.status} ${addWs.text.slice(0, 120)}`);

    const grant = await panelReq('/api/policies/grant', jsonPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'read', decision: 'allow',
    }));
    ok('read permission granted explicitly', grant.status === 200 && grant.json?.granted === true);

    const allowed = await mcp(access, 'tools/call', { name: 'workspace_status', arguments: {} }, 4);
    ok('granted tools/call succeeds', allowed.status === 200 && allowed.json?.result?.isError !== true,
      allowed.text.slice(0, 200));
    const body = allowed.json?.result?.content?.[0]?.text || '';
    let parsed = null;
    try { parsed = JSON.parse(body); } catch { /* checked below */ }
    ok('result is JSON inside TextContent', parsed !== null, body.slice(0, 120));
    ok('result lists the granted workspace', parsed?.workspaces?.some((w) => w.id === 'selftest'), body.slice(0, 200));
    ok('result carries no structuredContent', allowed.json?.result?.structuredContent === undefined);

    const other = await panelReq('/api/policies/grant', jsonPost({
      connection_id: connId, workspace_id: 'selftest', permission: 'command', decision: 'allow',
    }));
    ok('command permission cannot be granted in M1', other.status === 400, `got ${other.status}`);

    const revoke = await panelReq('/api/policies/revoke', jsonPost({ connection_id: connId, workspace_id: 'selftest' }));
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
    console.log('  \x1b[33mSKIP\x1b[0m no SELFTEST_DB set; skipping the at-rest hash check');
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
    const auditRows = db.prepare('SELECT args_summary FROM audit').all().map((r) => r.args_summary).join(' ');
    ok('the audit log holds summaries only, no file contents or prompts',
      !auditRows.includes('\n') && auditRows.length < 400, auditRows.slice(0, 120));
    db.close();
  }

  // ------------------------------------------------------- rate limiting
  section('12. Rate limiting');
  await panelReq('/api/pairing/open', jsonPost({}));
  let got429 = false;
  let lastStatus = 0;
  for (let i = 0; i < 8; i++) {
    const r = await req('/oauth/authorize?' + authorizeQuery);
    lastStatus = r.status;
    if (r.status === 429) { got429 = true; break; }
  }
  ok('hammering /oauth/authorize yields 429', got429, `last status ${lastStatus}`);
  await panelReq('/api/pairing/close', jsonPost({}));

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
  }

  // ------------------------------------------------------------- cleanup
  section('14. Revocation');
  const revokeConn = await panelReq('/api/connections/revoke', jsonPost({ connection_id: connId }));
  ok('connection revoked', revokeConn.status === 200 && revokeConn.json?.revoked === true);
  const afterRevoke = await mcp(access, 'tools/list', {}, 6);
  ok('revoked access token is rejected', afterRevoke.status === 401, `got ${afterRevoke.status}`);

  // ---------------------------------------------------------------- done
  console.log(`\n${passed} passed, ${failures.length} failed`);
  if (failures.length) {
    console.log('\x1b[31mFailures:\x1b[0m');
    for (const f of failures) console.log('  - ' + f);
    process.exit(1);
  }
  console.log('\x1b[32mAll M1 checks passed.\x1b[0m');
}

main().catch((err) => {
  console.error('\nself-test aborted:', err);
  process.exit(2);
});
