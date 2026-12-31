'use strict';

const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const execFile = require('node:util').promisify(require('node:child_process').execFile);

const defaults = ['https://localhost:18456', 'http://127.0.0.1:18456'];

function local(url) {
  return ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname);
}

function serverURL(value) {
  const url = new URL(value);
  if (url.username || url.password || url.href !== url.origin + '/' ||
      !/^(?:[a-z0-9.-]+|\[[a-f0-9:]+\])$/.test(url.hostname) ||
      !(url.protocol === 'https:' || (local(url) && url.protocol === 'http:'))) {
    throw new Error('Invalid Loupe origin');
  }
  return url;
}

async function findBinary() {
  const dirs = (process.env.PATH || '').split(path.delimiter).filter(dir => path.isAbsolute(dir));
  const candidates = [
    process.env.LOUPE_BIN,
    '/Applications/Handset.app/Contents/Helpers/loupe',
    path.join(os.homedir(), 'Applications/Handset.app/Contents/Helpers/loupe'),
    ...dirs.map(dir => path.join(dir, 'loupe')),
    path.join(os.homedir(), '.local/bin/loupe'),
    '/opt/homebrew/bin/loupe', '/usr/local/bin/loupe',
  ];
  for (const file of candidates) {
    if (!file || !path.isAbsolute(file)) continue;
    try {
      await fs.access(file, fs.constants.X_OK);
      if ((await fs.stat(file)).isFile()) return file;
    } catch { /* Try the next install location. */ }
  }
}

async function start(binary, url) {
  if (!local(serverURL(url))) throw new Error('Remote server');
  await execFile(binary, ['start', '-url', url], { timeout: 60000 });
}

// A binary without the command exits 2, and the view then offers no search.
async function likelySupport(binary) {
  try {
    await execFile(binary, ['likely-source', '-h'], { cwd: os.tmpdir(), timeout: 5000 });
    return true;
  } catch {
    return false;
  }
}

// Search cwd for the lines that likely draw a node. The node goes in on stdin,
// so the screen's words are not in the process list.
async function likelySource(binary, cwd, { id, text, desc, parentId }) {
  const run = execFile(binary, ['likely-source'], { cwd, timeout: 5000 });
  run.child.stdin.on('error', () => {}); // The exit status reports a binary that never read.
  run.child.stdin.end(JSON.stringify({ id, text, desc, parentId }));
  const { hits, partial } = JSON.parse((await run).stdout);
  if (!Array.isArray(hits)) throw new Error('Invalid likely-source answer');
  return { hits, partial: partial === true };
}

async function tokenFrom(file) {
  if (process.env.LOUPE_TOKEN) return process.env.LOUPE_TOKEN.trim();
  if (file.startsWith('~/')) file = path.join(os.homedir(), file.slice(2));
  if (!path.isAbsolute(file)) throw new Error('Invalid token file');
  return (await fs.readFile(file, 'utf8')).trim();
}

// Probe without credentials. Never follow redirects, even on loopback.
async function probe(configured, signal) {
  const urls = configured ? [serverURL(configured).origin] : defaults;
  for (const origin of urls) {
    let response;
    try {
      response = await fetch(origin + '/healthz', {
        redirect: 'error', signal: AbortSignal.any([signal, AbortSignal.timeout(3000)]),
      });
    } catch (err) {
      const code = err.cause?.code;
      const plainHTTP = ['ERR_SSL_WRONG_VERSION_NUMBER', 'ERR_SSL_PACKET_LENGTH_TOO_LONG'].includes(code);
      if (code === 'ECONNREFUSED' || (!configured && origin === defaults[0] && plainHTTP)) continue;
      throw err;
    }
    if (!response.ok || (await response.json()).ok !== true) throw new Error('Not Loupe');
    return { origin, up: true };
  }
  if (!local(new URL(urls[0]))) throw new Error('Remote Loupe unavailable');
  return { origin: urls[0], up: false };
}

async function connect(origin, file, signal) {
  const token = await tokenFrom(file);
  if (!token) throw new Error('Missing token');

  async function request(route, options = {}, timeout = 5000) {
    const response = await fetch(origin + route, {
      redirect: 'error',
      signal: AbortSignal.any([signal, AbortSignal.timeout(timeout)]),
      headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' },
      ...options,
    });
    if (options.method === 'DELETE' && response.status === 404) return; // Already redeemed.
    if (!response.ok) throw new Error('Loupe request failed');
    return response.json();
  }

  const { capabilities } = await request('/api/version');
  if (!Array.isArray(capabilities) ||
      !['embed', 'embedOnlyCodes'].every(name => capabilities.includes(name))) return null;

  return {
    async pair(label) {
      // Finish the exchange even if the view closes mid-request. We need
      // the id to withdraw the otherwise unused code.
      const { code, id } = await request('/api/pairings', {
        signal: AbortSignal.timeout(5000),
        method: 'POST', body: JSON.stringify({ embedOnly: true, ttlSeconds: 120, label }),
      });
      if (typeof id !== 'string' || !/^[a-zA-Z0-9_-]+$/.test(id) ||
          typeof code !== 'string' || !/^[A-Z2-9]{4}(-[A-Z2-9]{4}){2}$/.test(code) || code === token) {
        throw new Error('Invalid pairing response');
      }
      return {
        code,
        withdraw: () => request('/api/pairings/' + id, { method: 'DELETE', signal: AbortSignal.timeout(5000) }),
      };
    },
    flags: after => after === undefined ? request('/api/flags')
      : request('/api/flags?after=' + after + '&waitMs=25000', {}, 30000),
  };
}

module.exports = { probe, findBinary, start, connect, likelySupport, likelySource };
