#!/usr/bin/env node
// Obtains an access token through the real pairing flow, for use with tools
// that accept a bearer header (the MCP Inspector CLI, curl).
//
//   node scripts/dev-token.mjs [baseURL] [localBaseURL]
//
// Prints {"access_token", "refresh_token", "connection_id"} on stdout. The
// pairing window is opened and closed through the local panel API, so this
// only works on the machine running the bridge. No workspace permission is
// granted: the token is a connection identity and nothing more.

import { createHash, randomBytes } from 'node:crypto';

const BASE = (process.argv[2] || 'http://127.0.0.1:20130').replace(/\/+$/, '');
const baseIsLoopback = /^(https?:\/\/)(127\.0\.0\.1|localhost|\[::1\])(:|$)/i.test(BASE);
const LOCAL = (process.argv[3] || (baseIsLoopback ? BASE : 'http://127.0.0.1:20130')).replace(/\/+$/, '');
const REDIRECT = 'https://oauth-redirect.googleusercontent.com/r/devtoken';

const PANEL_PASSWORD = process.env.SELFTEST_PANEL_PASSWORD || '';
const jar = new Map();
let csrfToken = '';

function absorbCookies(res) {
  for (const c of res.headers.getSetCookie?.() || []) {
    const [pair] = c.split(';');
    const i = pair.indexOf('=');
    if (i > 0) jar.set(pair.slice(0, i).trim(), pair.slice(i + 1).trim());
  }
}

async function call(base, path, init = {}) {
  const res = await fetch(base + path, { redirect: 'manual', ...init });
  absorbCookies(res);
  const text = await res.text();
  let json = null;
  try { json = JSON.parse(text); } catch { /* not JSON */ }
  return { status: res.status, headers: res.headers, text, json };
}

// panelCall signs in first, then attaches the session, CSRF token and an exact
// same-origin Origin header that the panel requires on writes.
async function panelCall(path, body) {
  const res = await fetch(LOCAL + path, {
    method: 'POST',
    redirect: 'manual',
    headers: {
      'Content-Type': 'application/json',
      Cookie: [...jar.entries()].map(([k, v]) => `${k}=${v}`).join('; '),
      'X-CSRF-Token': csrfToken,
      Origin: new URL(LOCAL).origin,
    },
    body: JSON.stringify(body),
  });
  absorbCookies(res);
  const text = await res.text();
  let json = null;
  try { json = JSON.parse(text); } catch { /* not JSON */ }
  return { status: res.status, text, json };
}

const jsonPost = (obj) => ({
  method: 'POST',
  headers: { 'Content-Type': 'application/json' },
  body: JSON.stringify(obj),
});

// Sign in to the panel: the pairing window and the approval both live behind
// the panel session.
const login = await call(LOCAL, '/api/login', jsonPost({ password: PANEL_PASSWORD }));
if (login.status !== 200) {
  throw new Error(`panel sign-in failed: ${login.status} ${login.text.slice(0, 120)}`);
}
csrfToken = login.json?.csrf_token || '';

const reg = await call(BASE, '/oauth/register', jsonPost({
  redirect_uris: [REDIRECT],
  client_name: 'dev-token helper',
  token_endpoint_auth_method: 'none',
}));
if (reg.status !== 201) throw new Error(`registration failed: ${reg.status} ${reg.text}`);

const verifier = randomBytes(32).toString('base64url');
const challenge = createHash('sha256').update(verifier).digest().toString('base64url');
const query = new URLSearchParams({
  client_id: reg.json.client_id,
  redirect_uri: REDIRECT,
  response_type: 'code',
  code_challenge: challenge,
  code_challenge_method: 'S256',
  scope: 'bridge',
}).toString();

await panelCall('/api/pairing/open', {});
const waiting = await call(BASE, '/oauth/authorize?' + query);
const pairingCode = (waiting.text.match(/<code>([0-9a-f]{48})<\/code>/) || [])[1];
if (!pairingCode) throw new Error('no pairing code; is the pairing window open?');

const approved = await panelCall('/api/pairing/approve', { code: pairingCode });
if (approved.status !== 200) throw new Error(`approval failed: ${approved.status} ${approved.text}`);
await panelCall('/api/pairing/close', {});

const redirected = await call(BASE, '/oauth/authorize?pair=' + pairingCode);
if (redirected.status !== 302) throw new Error(`expected a redirect, got ${redirected.status}`);
const code = new URL(redirected.headers.get('location')).searchParams.get('code');

const tok = await call(BASE, '/oauth/token', {
  method: 'POST',
  headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
  body: new URLSearchParams({
    grant_type: 'authorization_code',
    code,
    client_id: reg.json.client_id,
    redirect_uri: REDIRECT,
    code_verifier: verifier,
  }).toString(),
});
if (tok.status !== 200) throw new Error(`token exchange failed: ${tok.status} ${tok.text}`);

const status = await fetch(LOCAL + '/api/status', {
  headers: { Cookie: [...jar.entries()].map(([k, v]) => `${k}=${v}`).join('; ') },
}).then(async (r) => ({ status: r.status, json: await r.json().catch(() => null) }));
const connections = status.json?.connections || [];
const connectionId = connections.length ? connections[connections.length - 1].id : null;

console.log(JSON.stringify({
  access_token: tok.json.access_token,
  refresh_token: tok.json.refresh_token,
  connection_id: connectionId,
}, null, 2));
