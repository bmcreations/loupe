// Tests for index.html's two classic scripts that decide what a page sends
// before app.js runs: the head script's /api/auth read and the boot probe.
// A share guest's page must send no /api/log at all, and a page whose auth
// answer never came must not count as the owner's.
// Run: node web/bootprobe.test.mjs
import assert from 'node:assert/strict';
import vm from 'node:vm';
import { readFileSync } from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

let failures = 0;
const pending = [];
function test(name, fn) {
  pending.push((async () => {
    try { await fn(); console.log(`  PASS ${name}`); }
    catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.message}`); }
  })());
}

const html = readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), 'index.html'), 'utf8');
const probeMatch = html.match(/<script>(\n\/\/ Boot probe\.[^]*?)<\/script>/);
const headMatch = html.match(/<script>([^]*?window\.__loupeAuth = attempt[^]*?)<\/script>/);
const probe = probeMatch ? probeMatch[1] : '';
const head = headMatch ? headMatch[1] : '';

const tick = (ms = 0) => new Promise((r) => setTimeout(r, ms));

// runProbe runs the probe with __loupeAuth already set, then fires the
// events a real page would, and returns what went to /api/log.
async function runProbe(auth) {
  const sent = [];
  const listeners = {};
  const win = {
    __loupeAuth: auth,
    addEventListener: (type, fn) => { listeners[type] = fn; },
    devicePixelRatio: 2, isSecureContext: true,
  };
  const ctx = {
    window: win,
    navigator: { sendBeacon: (url, blob) => { sent.push({ url, blob }); return true; } },
    Blob: class { constructor(parts) { this.text = parts.join(''); } },
    fetch: (url) => { sent.push({ url }); return Promise.resolve(); },
    location: { href: 'https://h.test/?target=emulator-5554' },
    screen: { width: 390, height: 844 },
    JSON, Date, Promise, String,
  };
  vm.runInNewContext(probe, ctx);
  win.__loupeLog({ event: 'module' });
  listeners.error({ message: 'boom', filename: 'app.js', lineno: 1, colno: 1 });
  listeners.load();
  await tick(5);
  win.__loupeLog({ event: 'late' });
  await tick(5);
  return sent.map((s) => ({ url: s.url, rec: s.blob ? JSON.parse(s.blob.text) : null }));
}

test('index.html still has both scripts', () => {
  assert.ok(probe, 'no boot probe in index.html');
  assert.ok(head, 'no head script setting __loupeAuth in index.html');
});

test('the owner and a paired phone still get every record, in order', async () => {
  for (const auth of [{ method: 'master' }, { method: 'session', session: {} }]) {
    const sent = await runProbe(Promise.resolve(auth));
    assert.deepEqual(sent.map((s) => s.url), Array(5).fill('/api/log'));
    assert.deepEqual(sent.map((s) => s.rec.event), ['boot', 'module', 'error', 'load', 'late']);
    assert.deepEqual(sent.map((s) => s.rec.seq), [0, 1, 2, 3, 4]);
  }
});

test('a share guest, a signed-out page and a page with no answer send nothing', async () => {
  const cases = {
    scope: () => Promise.resolve({ method: 'session', scope: { target: 'emulator-5554', perm: 'view', notAfter: '2026-12-12T15:00:00Z', share: 'shr_test' } }),
    partialScope: () => Promise.resolve({ method: 'session', scope: { target: 'emulator-5554', perm: 'view' } }),
    garbledScope: () => Promise.resolve({ method: 'session', scope: 'x' }),
    none: () => Promise.resolve({ method: 'none' }),
    nullAnswer: () => Promise.resolve(null),
    rejected: () => Promise.reject(new Error('offline')),
    neverSettles: () => new Promise(() => {}),
    unset: () => undefined,
  };
  for (const [name, auth] of Object.entries(cases)) {
    const sent = await runProbe(auth());
    assert.equal(sent.length, 0, `${name} sent ${JSON.stringify(sent.map((s) => s.rec && s.rec.event))}`);
  }
});

// runHead runs the head script against a scripted /api/auth and returns
// what __loupeAuth settled to and how many reads it took.
async function runHead(answers) {
  let calls = 0;
  const classes = new Set();
  const win = { localStorage: null, location: { search: '' } };
  const ctx = {
    window: win,
    document: { documentElement: { classList: { add: (c) => classes.add(c) }, dataset: {} } },
    AbortController,
    // Delays run at a hundredth of their length so three tries take ms.
    setTimeout: (fn, ms) => setTimeout(fn, ms / 100),
    clearTimeout,
    Promise, Error,
    fetch: (url, opts) => {
      assert.equal(url, '/api/auth');
      const a = answers[Math.min(calls++, answers.length - 1)];
      if (a === 'hang') {
        return new Promise((_, reject) => opts.signal.addEventListener('abort', () => reject(new Error('aborted'))));
      }
      if (a instanceof Error) return Promise.reject(a);
      return Promise.resolve({ ok: a.status === 200, status: a.status, json: () => Promise.resolve(a.body) });
    },
  };
  vm.runInNewContext(head, ctx);
  const auth = await win.__loupeAuth;
  return { auth, calls, classes };
}

test('the head script retries a failed read and settles on the answer', async () => {
  const r = await runHead([new Error('offline'), { status: 500 }, { status: 200, body: { method: 'master' } }]);
  assert.deepEqual(r.auth, { method: 'master' });
  assert.equal(r.calls, 3);
  assert.ok(r.classes.has('authWait'), 'the chrome stays hidden until app.js decides');
});

test('the head script settles on null, never hangs, when no answer comes', async () => {
  const hung = await runHead(['hang']);
  assert.equal(hung.auth, null);
  assert.equal(hung.calls, 3);
  const limited = await runHead([{ status: 429 }]);
  assert.equal(limited.auth, null, 'a rate-limited guest is not an owner');
  const odd = await runHead([{ status: 200, body: { ok: true } }]);
  assert.equal(odd.auth, null, 'an answer without a method is no answer');
});

// Answers that parse as JSON but are not whole: an owner page or telemetry
// must never come of one.
const SCOPE = { target: 'emulator-5554', perm: 'view', notAfter: '2026-12-12T15:00:00Z', share: 'shr_test' };
const MALFORMED = {
  unknownMethod: { method: 'admin' },
  scopeMissingShare: { method: 'session', scope: { target: 'emulator-5554', perm: 'view', notAfter: '2026-12-12T15:00:00Z' } },
  scopeBadPerm: { method: 'session', scope: { ...SCOPE, perm: 'owner' } },
  scopeBadDeadline: { method: 'session', scope: { ...SCOPE, notAfter: 'soon' } },
  masterWithScope: { method: 'master', scope: SCOPE },
};
const ok = (body) => ({ status: 200, body });

test('three malformed answers in a row settle on null, and the probe sends nothing', async () => {
  for (const [name, body] of Object.entries(MALFORMED)) {
    const r = await runHead([ok(body)]);
    assert.equal(r.auth, null, `${name} was taken`);
    assert.equal(r.calls, 3, `${name} was not retried`);
    const sent = await runProbe(Promise.resolve(r.auth));
    assert.equal(sent.length, 0, `${name} reached /api/log`);
  }
});

test('two malformed answers then a whole one on the third read: that one is taken', async () => {
  const owner = await runHead([ok(MALFORMED.unknownMethod), ok(MALFORMED.scopeMissingShare), ok({ method: 'master' })]);
  assert.deepEqual(owner.auth, { method: 'master' });
  assert.equal(owner.calls, 3);
  assert.equal((await runProbe(Promise.resolve(owner.auth))).length, 5, 'the owner gets every record');
  const guest = await runHead([ok(MALFORMED.scopeBadPerm), ok(MALFORMED.masterWithScope), ok({ method: 'session', scope: SCOPE })]);
  assert.deepEqual(guest.auth, { method: 'session', scope: SCOPE });
  assert.equal(guest.calls, 3);
  assert.equal((await runProbe(Promise.resolve(guest.auth))).length, 0, 'the guest sends nothing');
});

test('the probe sends nothing on an unknown method, even if one gets past the head script', async () => {
  for (const auth of [{ method: 'admin' }, { method: '' }, { method: 'Master' }]) {
    assert.equal((await runProbe(Promise.resolve(auth))).length, 0, JSON.stringify(auth));
  }
});

await Promise.all(pending);
console.log(failures ? `\n${failures} failing` : '\nall passing');
process.exit(failures ? 1 : 0);
