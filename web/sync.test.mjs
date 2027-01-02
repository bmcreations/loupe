// Tests for sync.js: synced input across panes (issue #218).
//
// Run: node web/sync.test.mjs
import assert from 'node:assert/strict';
import {
  DEFAULTS, ACTION_DOWN, ACTION_UP, ACTION_MOVE, ACTION_CANCEL,
  bareId, sourceKey, classify, treeValid, outcome, ladder, mapButton, gate, createQueue, mount,
} from './sync.js';
import { pickTarget, treeIsStale } from './inspect.js';

let failures = 0;
async function test(name, fn) {
  try { await fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.stack}`); }
}

const flush = async () => { for (let i = 0; i < 6; i++) await new Promise((r) => setImmediate(r)); };

// ---- fixtures ---------------------------------------------------------------

// A 1080x2400 screen: a clickable row with one label, an icon button with
// only a desc, a row with two labels, and a bare view.
function screen(target = 'emulator-5554') {
  return {
    target, width: 1080, height: 2400,
    nodes: [{
      bounds: [0, 0, 1080, 2400],
      children: [
        { id: 'com.a:id/row', clickable: true, bounds: [0, 100, 1080, 300],
          children: [{ text: 'Settings', bounds: [100, 150, 400, 250] }] },
        { id: 'com.a:id/fab', clickable: true, desc: 'Compose', bounds: [900, 2200, 1000, 2300] },
        { clickable: true, bounds: [0, 400, 1080, 600],
          children: [
            { text: 'Left', bounds: [0, 450, 300, 550] },
            { text: 'Right', bounds: [700, 450, 1080, 550] },
          ] },
        { bounds: [0, 1000, 1080, 1200] },
      ],
    }],
  };
}

function fakePane(id, targetId, extra = {}) {
  const p = {
    id, targetId,
    open: true,
    info: { control: true, codedWidth: 1080, codedHeight: 2400 },
    heldByOther: false,
    agent: null,
    touches: [], scrolls: [], sent: [],
    viewerHeaders: () => ({ 'X-Loupe-Viewer': `viewer-${id}` }),
    sendTouchNorm(a, nx, ny) { if (!p.info.control) return false; p.touches.push([a, nx, ny]); return true; },
    sendScrollNorm(nx, ny, h, v) { if (!p.info.control) return false; p.scrolls.push([nx, ny, h, v]); return true; },
    send(b) { if (!p.info.control) return false; p.sent.push(new Uint8Array(b)); return true; },
    ...extra,
  };
  return p;
}

function deferred() {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
}

const res = (status, body) => ({
  ok: status >= 200 && status < 300,
  status,
  json: async () => body,
});

// harness(n, opts): n panes, the first focused; a manual clock; fetch
// answers /api/ui with the focused target's screen and /api/input from
// `answers` (a function of (target, body) returning a response or a
// promise of one).
function harness(n = 2, o = {}) {
  let t = 1000;
  const timers = [];
  const ids = ['emulator-5554', 'emulator-5556', 'sim:AAA', 'emulator-5558'];
  const panes = [];
  for (let i = 0; i < n; i++) panes.push(fakePane(i + 1, (o.targets || ids)[i]));
  let focus = panes[0];
  const targets = o.targetMeta || {};
  const calls = [];
  const reports = [];
  const states = [];
  const h = {
    panes,
    calls,
    reports,
    states,
    uiFetches: 0,
    answers: o.answers || (() => res(200, { ok: true })),
    ui: o.ui || ((target) => res(200, screen(target))),
    get now() { return t; },
    focus(p) { focus = p; },
    remove(p) { panes.splice(panes.indexOf(p), 1); },
    async advance(ms) {
      const end = t + ms;
      for (;;) {
        timers.sort((a, b) => a.at - b.at);
        const next = timers[0];
        if (!next || next.at > end) break;
        timers.shift();
        t = next.at;
        next.fn();
        await flush();
      }
      t = end;
      await flush();
    },
    inputs: () => calls.filter((c) => c.url.startsWith('/api/input')),
    mirrors: () => reports.filter((r) => r.event === 'sync-mirror'),
  };
  h.sync = mount({
    panes: { list: () => panes.slice(), focused: () => focus },
    fetchImpl: (url, init) => {
      calls.push({ url, init, body: init && init.body ? JSON.parse(init.body) : null });
      if (url.startsWith('/api/ui')) {
        h.uiFetches++;
        return h.ui(decodeURIComponent(url.split('target=')[1]));
      }
      const target = decodeURIComponent(url.split('target=')[1]);
      return h.answers(target, JSON.parse(init.body));
    },
    pickTarget,
    treeIsStale,
    targetFor: (id) => targets[id] || { os: id.startsWith('sim:') ? 'ios' : 'android' },
    report: (r) => reports.push(r),
    now: () => t,
    setTimeout: (fn, ms) => { const tm = { at: t + ms, fn }; timers.push(tm); return tm; },
    clearTimeout: (tm) => { const i = timers.indexOf(tm); if (i >= 0) timers.splice(i, 1); },
    onState: (id) => states.push(id),
    opts: o.opts,
  });
  return h;
}

// On, with the source tree read.
async function ready(h) {
  h.sync.setOn(true);
  await flush();
  await h.advance(10);
}

// tap(h, src, x, y, ms): a press at device pixel x,y held ms.
function tap(h, src, x, y, ms = 50) {
  const nx = x / 1080;
  const ny = y / 2400;
  h.sync.pointer(src, ACTION_DOWN, nx, ny, h.now);
  return h.advance(ms).then(() => h.sync.pointer(src, ACTION_UP, nx, ny, h.now));
}

// ---- pure functions -----------------------------------------------------------

await test('bareId strips everything up to :id/', () => {
  assert.equal(bareId('com.a:id/send'), 'send');
  assert.equal(bareId('send'), 'send');
  assert.equal(bareId('android:id/button1'), 'button1');
  assert.equal(bareId(''), '');
  assert.equal(bareId(undefined), '');
});

await test('sourceKey: a row with a text child gives the row id and the text', () => {
  const s = screen();
  assert.deepEqual(sourceKey(s.nodes, 200, 200, pickTarget), { id: 'row', label: 'Settings' });
});

await test('sourceKey: a tap on the blank part of a row still names its one label', () => {
  const s = screen();
  assert.deepEqual(sourceKey(s.nodes, 900, 120, pickTarget), { id: 'row', label: 'Settings' });
});

await test('sourceKey: a row with two labels and a tap on neither gives no label', () => {
  const s = screen();
  assert.deepEqual(sourceKey(s.nodes, 500, 500, pickTarget), { id: '', label: '' });
});

await test('sourceKey: an icon with only a desc gives the desc', () => {
  const s = screen();
  assert.deepEqual(sourceKey(s.nodes, 950, 2250, pickTarget), { id: 'fab', label: 'Compose' });
});

await test('sourceKey: nothing identifiable gives an empty key', () => {
  const s = screen();
  assert.deepEqual(sourceKey(s.nodes, 500, 1100, pickTarget), { id: '', label: '' });
  assert.deepEqual(sourceKey([], 5, 5, pickTarget), { id: '', label: '' });
});

await test('classify: 2% of the short side and 500 ms are the boundaries', () => {
  const w = 1000;
  const h = 2000;
  // slop is 20 px on a 1000-wide stream.
  const at = (dx, ms) => [{ nx: 0.5, ny: 0.5, t: 0 }, { nx: 0.5 + dx / w, ny: 0.5, t: ms }];
  assert.equal(classify(at(19, 100), w, h), 'tap');
  assert.equal(classify(at(21, 100), w, h), 'swipe');
  assert.equal(classify(at(0, 499), w, h), 'tap');
  assert.equal(classify(at(0, 500), w, h), 'longPress');
  assert.equal(classify(at(21, 900), w, h), 'swipe');
  // A finger that wanders out and back is a swipe.
  assert.equal(classify([{ nx: 0.5, ny: 0.5, t: 0 }, { nx: 0.6, ny: 0.5, t: 50 }, { nx: 0.5, ny: 0.5, t: 100 }], w, h), 'swipe');
});

await test('treeValid: each condition alone invalidates the tree', () => {
  const tree = { target: 'a', width: 1080, height: 2400, nodes: [] };
  const entry = { tree, startedAt: 100, doneAt: 200 };
  const at = { downAt: 300, lastInputAt: null, target: 'a', codedW: 1080, codedH: 2400 };
  assert.equal(treeValid(entry, at, treeIsStale), '');
  assert.equal(treeValid(null, at, treeIsStale), 'noTree');
  assert.equal(treeValid({ ...entry, doneAt: null }, at, treeIsStale), 'noTree');
  // 1. finished after the pointerdown
  assert.equal(treeValid({ ...entry, doneAt: 301 }, at, treeIsStale), 'noTree');
  // 2. source input since the fetch started
  assert.equal(treeValid(entry, { ...at, lastInputAt: 100 }, treeIsStale), 'noTree');
  assert.equal(treeValid(entry, { ...at, lastInputAt: 99 }, treeIsStale), '');
  // 3. another target's tree
  assert.equal(treeValid(entry, { ...at, target: 'b' }, treeIsStale), 'noTree');
  // 4. rotated since
  assert.equal(treeValid(entry, { ...at, codedW: 2400, codedH: 1080 }, treeIsStale), 'noTree');
  // 5. too old
  assert.equal(treeValid(entry, { ...at, downAt: 200 + DEFAULTS.maxTreeAgeMs }, treeIsStale), '');
  assert.equal(treeValid(entry, { ...at, downAt: 201 + DEFAULTS.maxTreeAgeMs }, treeIsStale), 'noTree');
});

await test('outcome reads every row of the answers table', () => {
  assert.equal(outcome({ status: 200 }), 'ok');
  assert.equal(outcome({ status: 404, code: 'noMatch' }), 'noMatch');
  assert.equal(outcome({ status: 409, code: 'ambiguous' }), 'ambiguous');
  assert.equal(outcome({ status: 409, code: '' }), 'busy');
  assert.equal(outcome({ status: 501, code: '' }), 'noInspector');
  for (const a of [
    { status: 409, code: 'hubHeld' }, { status: 409, code: 'touchRejected' },
    { status: 503, code: 'runnerStarting' }, { status: 500, code: '' },
    { status: 0, code: 'timeout' }, { status: 0, code: 'network' }, { status: 404, code: '' },
  ]) assert.equal(outcome(a), 'stop', JSON.stringify(a));
});

// scripted(answers) -> a post that answers in order and records bodies.
function scripted(...answers) {
  const sent = [];
  const post = async (match) => { sent.push(match); return answers.shift(); };
  return { post, sent };
}

await test('ladder: id hits', async () => {
  const { post, sent } = scripted({ status: 200 });
  assert.deepEqual(await ladder({ id: 'row', label: 'Settings' }, post), { via: 'id', code: '', reason: '' });
  assert.deepEqual(sent, [{ id: 'row' }]);
});

await test('ladder: id ambiguous, then id+text', async () => {
  const { post, sent } = scripted({ status: 409, code: 'ambiguous' }, { status: 200 });
  assert.equal((await ladder({ id: 'row', label: 'Settings' }, post)).via, 'id+text');
  assert.deepEqual(sent, [{ id: 'row' }, { id: 'row', text: 'Settings' }]);
});

await test('ladder: id ambiguous and id+text ambiguous go by coords', async () => {
  const { post, sent } = scripted({ status: 409, code: 'ambiguous' }, { status: 409, code: 'ambiguous' });
  assert.deepEqual(await ladder({ id: 'row', label: 'Settings' }, post), { via: 'coords', code: '', reason: 'ambiguous' });
  assert.equal(sent.length, 2);
});

await test('ladder: id ambiguous, id+text no match, then text', async () => {
  const { post, sent } = scripted({ status: 409, code: 'ambiguous' }, { status: 404, code: 'noMatch' }, { status: 200 });
  assert.equal((await ladder({ id: 'row', label: 'Settings' }, post)).via, 'text');
  assert.deepEqual(sent, [{ id: 'row' }, { id: 'row', text: 'Settings' }, { text: 'Settings' }]);
});

await test('ladder: id ambiguous with no label goes by coords', async () => {
  const { post, sent } = scripted({ status: 409, code: 'ambiguous' });
  assert.deepEqual(await ladder({ id: 'row', label: '' }, post), { via: 'coords', code: '', reason: 'ambiguous' });
  assert.equal(sent.length, 1);
});

await test('ladder: id no match falls to text', async () => {
  const { post, sent } = scripted({ status: 404, code: 'noMatch' }, { status: 200 });
  assert.equal((await ladder({ id: 'row', label: 'Settings' }, post)).via, 'text');
  assert.deepEqual(sent, [{ id: 'row' }, { text: 'Settings' }]);
});

await test('ladder: text only, no match or ambiguous goes by coords', async () => {
  let s = scripted({ status: 404, code: 'noMatch' });
  assert.deepEqual(await ladder({ id: '', label: 'Settings' }, s.post), { via: 'coords', code: '', reason: 'noMatch' });
  assert.deepEqual(s.sent, [{ text: 'Settings' }]);
  s = scripted({ status: 409, code: 'ambiguous' });
  assert.equal((await ladder({ id: '', label: 'Settings' }, s.post)).reason, 'ambiguous');
});

await test('ladder: id no match and no label goes by coords', async () => {
  const { post, sent } = scripted({ status: 404, code: 'noMatch' });
  assert.deepEqual(await ladder({ id: 'row', label: '' }, post), { via: 'coords', code: '', reason: 'noMatch' });
  assert.equal(sent.length, 1);
});

await test('ladder: busy and no inspector go by coords at any rung', async () => {
  let s = scripted({ status: 409, code: '' });
  assert.deepEqual(await ladder({ id: 'row', label: 'x' }, s.post), { via: 'coords', code: '', reason: 'busy' });
  s = scripted({ status: 501, code: '' });
  assert.deepEqual(await ladder({ id: '', label: 'x' }, s.post), { via: 'coords', code: '', reason: 'noInspector' });
  s = scripted({ status: 409, code: 'ambiguous' }, { status: 501, code: '' });
  assert.equal((await ladder({ id: 'row', label: 'x' }, s.post)).reason, 'noInspector');
});

await test('ladder: refusals and unknown outcomes stop as failed', async () => {
  for (const [a, code] of [
    [{ status: 0, code: 'timeout' }, 'timeout'],
    [{ status: 0, code: 'network' }, 'network'],
    [{ status: 500, code: '' }, '500'],
    [{ status: 409, code: 'hubHeld' }, 'hubHeld'],
    [{ status: 409, code: 'touchRejected' }, 'touchRejected'],
    [{ status: 503, code: 'runnerStarting' }, 'runnerStarting'],
  ]) {
    const s = scripted(a);
    assert.deepEqual(await ladder({ id: 'row', label: 'x' }, s.post), { via: 'failed', code, reason: '' });
    assert.equal(s.sent.length, 1);
  }
  // At the text rung too.
  const s = scripted({ status: 404, code: 'noMatch' }, { status: 409, code: 'hubHeld' });
  assert.equal((await ladder({ id: 'row', label: 'x' }, s.post)).via, 'failed');
});

await test('mapButton keeps remote and Digital Crown input on matching devices', () => {
  assert.equal(mapButton('back', 'tvos'), 'menu');
  assert.equal(mapButton('playPause', 'tvos'), 'playPause');
  assert.equal(mapButton('recents', 'tvos'), '');
  assert.equal(mapButton('crownDown', 'watchos'), 'crownDown');
  assert.equal(mapButton('crownDown', 'ios'), '');
  assert.equal(mapButton('menu', 'watchos'), '');
});

await test('mapButton maps both ways and leaves Back off iOS', () => {
  assert.equal(mapButton('home', 'ios'), 'home');
  assert.equal(mapButton('lock', 'ios'), 'lock');
  assert.equal(mapButton('recents', 'ios'), 'appSwitcher');
  assert.equal(mapButton('back', 'ios'), '');
  assert.equal(mapButton('appSwitcher', 'android'), 'recents');
  assert.equal(mapButton('home', 'android'), 'home');
  assert.equal(mapButton('back', 'android'), 'back');
  assert.equal(mapButton('volumeUp', 'android'), '');
});

await test('gate: each row, in order', () => {
  const p = fakePane(2, 'b');
  assert.equal(gate(p, {}), '');
  assert.equal(gate({ ...p, open: false }, {}), 'no control');
  assert.equal(gate({ ...p, info: { control: false } }, {}), 'no control');
  assert.equal(gate({ ...p, heldByOther: true }, {}), 'held by another viewer');
  assert.equal(gate({ ...p, agent: { state: 'driving', name: 'codex' } }, {}), 'agent: codex');
  assert.equal(gate({ ...p, agent: { state: 'waiting', name: '' } }, {}), 'agent: agent');
  assert.equal(gate({ ...p, agent: { state: 'idle', name: 'codex' } }, {}), '');
  assert.equal(gate(p, { claim: { agent: 'claude', session: 's1' } }), 'claimed by claude');
  assert.equal(gate(p, { handsOff: true }), 'hands off');
  // Held beats claimed beats hands-off.
  assert.equal(gate({ ...p, heldByOther: true }, { claim: { agent: 'x' }, handsOff: true }), 'held by another viewer');
  assert.equal(gate(p, { claim: { agent: 'x' }, handsOff: true }), 'claimed by x');
});

await test('queue: wheel merges at the tail, overflow drops and counts', async () => {
  const ran = [];
  const hold = deferred();
  const drops = [];
  const q = createQueue(2, (a) => { ran.push(a); return a.kind === 'block' ? hold.promise : null; }, (n) => drops.push(n));
  q.push({ kind: 'block' });
  assert.equal(q.running, true);
  q.push({ kind: 'wheel', h: 0, v: 1, nx: 0.1, ny: 0.1 });
  q.push({ kind: 'wheel', h: 1, v: 2, nx: 0.2, ny: 0.3 });
  assert.equal(q.length, 1);
  q.push({ kind: 'key' });
  q.push({ kind: 'key' });
  assert.equal(q.length, 2);
  assert.deepEqual(drops, [1]);
  hold.resolve();
  await flush();
  assert.deepEqual(ran.map((a) => a.kind), ['block', 'wheel', 'key']);
  assert.deepEqual([ran[1].h, ran[1].v, ran[1].nx, ran[1].ny], [1, 3, 0.2, 0.3]);
  assert.equal(q.dropped, 0);
});

await test('queue: clear stops what is queued and tells the running action', async () => {
  const hold = deferred();
  let alive = null;
  const ran = [];
  const q = createQueue(8, (a, ok) => { ran.push(a.kind); if (a.kind === 'first') { alive = ok; return hold.promise; } return null; });
  q.push({ kind: 'first' });
  q.push({ kind: 'second' });
  q.clear();
  assert.equal(alive(), false);
  hold.resolve();
  await flush();
  assert.deepEqual(ran, ['first']);
});

await test('queue: an action cleared mid-run does not end the one that follows it', async () => {
  const first = deferred();
  const second = deferred();
  const ran = [];
  const q = createQueue(8, (a) => {
    ran.push(a.kind);
    return a.kind === 'first' ? first.promise : a.kind === 'second' ? second.promise : null;
  });
  q.push({ kind: 'first' });
  q.clear();
  q.push({ kind: 'second' });
  first.resolve();
  await flush();
  assert.equal(q.running, true, 'second still runs');
  q.push({ kind: 'third' });
  await flush();
  assert.deepEqual(ran, ['first', 'second'], 'third waits for second');
  second.resolve();
  await flush();
  assert.deepEqual(ran, ['first', 'second', 'third']);
});

// ---- mount ----------------------------------------------------------------------

await test('off by default; on needs two panes', async () => {
  const one = harness(1);
  assert.equal(one.sync.on(), false);
  assert.equal(one.sync.setOn(true), false);
  assert.equal(one.uiFetches, 0);
  const two = harness(2);
  assert.equal(two.sync.on(), false);
  assert.equal(two.sync.stateFor(1), null);
  assert.equal(two.sync.setOn(true), true);
  assert.deepEqual(two.reports, [{ event: 'sync-on', count: 2 }]);
});

await test('a tap on a row is mirrored by id, with the sibling\'s headers and target', async () => {
  const h = harness(3);
  await ready(h);
  assert.equal(h.uiFetches, 1);
  assert.equal(h.calls[0].url, '/api/ui?target=emulator-5554');
  await tap(h, h.panes[0], 200, 200);
  await flush();
  const inputs = h.inputs();
  assert.equal(inputs.length, 2);
  const byTarget = Object.fromEntries(inputs.map((c) => [c.url, c]));
  const b = byTarget['/api/input?target=emulator-5556'];
  const c = byTarget['/api/input?target=sim%3AAAA'];
  assert.deepEqual(b.body, { action: 'tap', match: { id: 'row' } });
  assert.equal(b.init.headers['X-Loupe-Viewer'], 'viewer-2');
  assert.equal(c.init.headers['X-Loupe-Viewer'], 'viewer-3');
  assert.equal(h.panes[1].touches.length, 0);
  const m = h.mirrors();
  assert.equal(m.length, 2);
  assert.deepEqual({ ...m[0], ms: 0 }, { event: 'sync-mirror', pane: 2, target: 'emulator-5556', input: 'tap', via: 'id', code: '', reason: '', ms: 0, treeAgeMs: 10 });
  assert.equal(h.sync.stateFor(2).text, 'synced');
  assert.equal(h.sync.stateFor(1).state, 'source');
});

await test('a long press goes by element with its hold', async () => {
  const h = harness(2);
  await ready(h);
  await tap(h, h.panes[0], 200, 200, 800);
  await flush();
  assert.deepEqual(h.inputs()[0].body, { action: 'longPress', match: { id: 'row' }, ms: 800 });
  assert.equal(h.mirrors()[0].input, 'longPress');
});

await test('a sibling without the id gets the label, and a miss of both goes by point', async () => {
  const h = harness(2, {
    answers: (t, body) => (body.match.id ? res(404, { code: 'noMatch' }) : body.match.text === 'Settings' ? res(200, {}) : res(404, { code: 'noMatch' })),
  });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  await flush();
  assert.equal(h.mirrors()[0].via, 'text');
  // The settle refetch, then a tap the sibling cannot match.
  await h.advance(DEFAULTS.settleRefetchMs + 10);
  h.answers = () => res(404, { code: 'noMatch' });
  await tap(h, h.panes[0], 950, 2250);
  await flush();
  const m = h.mirrors()[1];
  assert.equal(m.via, 'coords');
  assert.equal(m.reason, 'noMatch');
  assert.deepEqual(h.panes[1].touches.map((x) => x[0]), [ACTION_DOWN, ACTION_UP]);
  assert.ok(Math.abs(h.panes[1].touches[0][1] - 950 / 1080) < 1e-9);
  const st = h.sync.stateFor(2);
  assert.equal(st.state, 'coords');
  assert.equal(st.tone, 'warn');
  await h.advance(DEFAULTS.chipMs + 1);
  assert.equal(h.sync.stateFor(2).text, 'synced');
});

await test('an ambiguous label goes by point and the chip says so', async () => {
  const h = harness(2, { answers: () => res(409, { code: 'ambiguous' }) });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  await flush();
  const m = h.mirrors()[0];
  assert.equal(m.via, 'coords');
  assert.equal(m.reason, 'ambiguous');
  const st = h.sync.stateFor(2);
  assert.equal(st.state, 'coords');
  assert.equal(st.text, 'coords (ambiguous)');
  assert.equal(st.tone, 'warn');
});

await test('a tap on a spot with no id or label goes by point without a call', async () => {
  const h = harness(2);
  await ready(h);
  await tap(h, h.panes[0], 500, 1100);
  await flush();
  assert.equal(h.inputs().length, 0);
  assert.equal(h.mirrors()[0].via, 'coords');
  assert.equal(h.panes[1].touches.length, 2);
});

await test('no tree: a tap pressed before the tree is read goes by point', async () => {
  const pending = deferred();
  const h = harness(2, { ui: () => pending.promise });
  h.sync.setOn(true);
  await tap(h, h.panes[0], 200, 200);
  await flush();
  assert.equal(h.inputs().length, 0);
  assert.equal(h.mirrors()[0].reason, 'noTree');
  assert.equal(h.panes[1].touches.length, 2);
});

await test('a tree started before the last input does not aim the next tap', async () => {
  const h = harness(2);
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  await flush();
  // At once, before the settle refetch.
  await tap(h, h.panes[0], 200, 200);
  await flush();
  assert.equal(h.mirrors()[1].via, 'coords');
  assert.equal(h.mirrors()[1].reason, 'noTree');
  // After the settle refetch it is good again.
  await h.advance(DEFAULTS.settleRefetchMs + 10);
  await tap(h, h.panes[0], 200, 200);
  await flush();
  assert.equal(h.mirrors()[2].via, 'id');
});

await test('pointer moves with no button down do not invalidate the tree', async () => {
  const h = harness(2);
  await ready(h);
  h.sync.hover(h.panes[0], false); // fetched 10 ms ago: no refetch
  assert.equal(h.uiFetches, 1);
  await tap(h, h.panes[0], 200, 200);
  await flush();
  assert.equal(h.mirrors()[0].via, 'id');
});

await test('hover refetches on enter and after hoverRefetchMs', async () => {
  const h = harness(2);
  await ready(h);
  h.sync.hover(h.panes[0], true);
  await flush();
  assert.equal(h.uiFetches, 2);
  h.sync.hover(h.panes[1], true); // not the focused pane
  await flush();
  assert.equal(h.uiFetches, 2);
  await h.advance(DEFAULTS.hoverRefetchMs + 1);
  h.sync.hover(h.panes[0], false);
  await flush();
  assert.equal(h.uiFetches, 3);
});

await test('a swipe is replayed over the sibling\'s socket from the same relative point', async () => {
  const h = harness(2);
  await ready(h);
  const src = h.panes[0];
  h.sync.pointer(src, ACTION_DOWN, 0.5, 0.8, h.now);
  await h.advance(16);
  h.sync.pointer(src, ACTION_MOVE, 0.5, 0.6, h.now);
  await h.advance(16);
  h.sync.pointer(src, ACTION_MOVE, 0.5, 0.4, h.now);
  await h.advance(16);
  h.sync.pointer(src, ACTION_UP, 0.5, 0.3, h.now);
  await h.advance(100);
  assert.deepEqual(h.panes[1].touches, [
    [ACTION_DOWN, 0.5, 0.8], [ACTION_MOVE, 0.5, 0.6], [ACTION_MOVE, 0.5, 0.4], [ACTION_UP, 0.5, 0.3],
  ]);
  assert.equal(h.inputs().length, 0);
  assert.equal(h.mirrors()[0].input, 'swipe');
  assert.equal(h.mirrors()[0].via, 'coords');
});

await test('a second finger or a cancel is not mirrored', async () => {
  const h = harness(2);
  await ready(h);
  const src = h.panes[0];
  h.sync.pointer(src, ACTION_DOWN, 0.2, 0.2, h.now);
  h.sync.pointer(src, ACTION_DOWN, 0.6, 0.6, h.now);
  h.sync.pointer(src, ACTION_UP, 0.6, 0.6, h.now);
  h.sync.pointer(src, ACTION_UP, 0.2, 0.2, h.now);
  h.sync.pointer(src, ACTION_DOWN, 0.2, 0.2, h.now);
  h.sync.pointer(src, ACTION_CANCEL, 0.2, 0.2, h.now);
  await h.advance(100);
  assert.equal(h.mirrors().length, 0);
  assert.equal(h.panes[1].touches.length, 0);
});

await test('wheel, key and text go over the sibling\'s socket', async () => {
  const h = harness(2);
  await ready(h);
  const src = h.panes[0];
  h.sync.wheel(src, 0.5, 0.5, 0, -1);
  const key = new Uint8Array([0x11, 0, 0, 0, 0, 66]);
  h.sync.key(src, 0, 66, key);
  const text = new Uint8Array([0x16, 0, 0, 0, 3, 97, 98, 99]);
  h.sync.text(src, text);
  await flush();
  assert.deepEqual(h.panes[1].scrolls, [[0.5, 0.5, 0, -1]]);
  assert.deepEqual(h.panes[1].sent.map((b) => Array.from(b)), [Array.from(key), Array.from(text)]);
  assert.deepEqual(h.mirrors().map((m) => [m.input, m.via]), [['wheel', 'coords'], ['key', 'socket'], ['text', 'socket']]);
  // The bytes were copied: changing the source buffer later changes nothing.
  key[5] = 0;
  assert.equal(h.panes[1].sent[0][5], 66);
});

await test('a tap whose call is pending holds back the text that follows', async () => {
  const pending = deferred();
  const h = harness(2, { answers: () => pending.promise });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  await flush();
  assert.equal(h.panes[1].sent.length, 0);
  pending.resolve(res(200, {}));
  await flush();
  assert.equal(h.panes[1].sent.length, 1);
  assert.deepEqual(h.mirrors().map((m) => m.input), ['tap', 'text']);
});

await test('a timed-out call fails and sends no touch', async () => {
  const h = harness(2, { answers: () => new Promise(() => {}) });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  await h.advance(DEFAULTS.callTimeoutMs + 1);
  const m = h.mirrors()[0];
  assert.equal(m.via, 'failed');
  assert.equal(m.code, 'timeout');
  assert.equal(h.panes[1].touches.length, 0);
  const st = h.sync.stateFor(2);
  assert.equal(st.state, 'failed');
  assert.equal(st.text, 'timed out');
  // Sticky.
  await h.advance(DEFAULTS.chipMs + 1);
  assert.equal(h.sync.stateFor(2).state, 'failed');
});

await test('a network error, a 500, hubHeld and touchRejected fail with no touch', async () => {
  for (const [answer, code] of [
    [() => Promise.reject(new Error('down')), 'network'],
    [() => res(500, {}), '500'],
    [() => res(409, { code: 'hubHeld' }), 'hubHeld'],
    [() => res(409, { code: 'touchRejected' }), 'touchRejected'],
  ]) {
    const h = harness(2, { answers: answer });
    await ready(h);
    await tap(h, h.panes[0], 200, 200);
    await flush();
    assert.equal(h.mirrors()[0].via, 'failed', code);
    assert.equal(h.mirrors()[0].code, code);
    assert.equal(h.panes[1].touches.length, 0);
  }
});

await test('gate: each skip reason, at the head of the queue, sends nothing', async () => {
  const cases = [
    [(p) => { p.heldByOther = true; }, {}, 'held by another viewer'],
    [(p) => { p.agent = { state: 'driving', name: 'codex' }; }, {}, 'agent: codex'],
    [() => {}, { claim: { agent: 'claude', session: 's' } }, 'claimed by claude'],
    [() => {}, { handsOff: true }, 'hands off'],
    [(p) => { p.info.control = false; }, {}, 'no control'],
  ];
  for (const [setup, meta, why] of cases) {
    const h = harness(2, { targetMeta: { 'emulator-5556': { os: 'android', ...meta } } });
    await ready(h);
    setup(h.panes[1]);
    await tap(h, h.panes[0], 200, 200);
    h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
    h.sync.wheel(h.panes[0], 0.5, 0.5, 0, 1);
    h.sync.button(h.panes[0], 'home');
    await flush();
    assert.equal(h.inputs().length, 0, why);
    assert.equal(h.panes[1].touches.length + h.panes[1].sent.length + h.panes[1].scrolls.length, 0, why);
    assert.ok(h.mirrors().every((m) => m.via === 'skipped' && m.reason === why), why);
    const st = h.sync.stateFor(2);
    assert.equal(st.state, 'skipped');
    assert.equal(st.text, why);
  }
});

await test('the skip chip lasts as long as the reason does', async () => {
  const h = harness(2);
  await ready(h);
  h.panes[1].heldByOther = true;
  h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  await flush();
  await h.advance(DEFAULTS.chipMs * 3);
  assert.equal(h.sync.stateFor(2).text, 'held by another viewer');
  h.panes[1].heldByOther = false;
  assert.equal(h.sync.stateFor(2).text, 'synced');
});

await test('a sibling that becomes held while an action waits is skipped', async () => {
  const pending = deferred();
  const h = harness(2, { answers: () => pending.promise });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  await flush();
  h.panes[1].heldByOther = true;
  pending.resolve(res(200, {}));
  await flush();
  assert.equal(h.panes[1].sent.length, 0);
  assert.deepEqual(h.mirrors().map((m) => [m.input, m.via]), [['tap', 'id'], ['text', 'skipped']]);
});

await test('a ladder stopped mid-way sends no further rung', async () => {
  // Each case: the first rung (by id) is pending, something changes, and
  // the answer is noMatch, which would otherwise send the label next.
  for (const change of ['off', 'replace', 'retarget', 'held', 'focus']) {
    const pending = deferred();
    const h = harness(3, { answers: () => pending.promise });
    await ready(h);
    await tap(h, h.panes[0], 200, 200);
    // Queued behind the tap: it must not reach a retargeted pane either.
    h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
    await flush();
    const b = h.panes[1];
    assert.equal(h.inputs().filter((c) => c.init.headers['X-Loupe-Viewer'] === 'viewer-2').length, 1, change);
    if (change === 'off') h.sync.setOn(false);
    if (change === 'replace') { b.targetId = 'emulator-9999'; b.viewerHeaders = () => ({ 'X-Loupe-Viewer': 'viewer-new' }); h.sync.panesChanged(); }
    // The pane changed target and panesChanged has not run yet.
    if (change === 'retarget') { b.targetId = 'emulator-9999'; b.viewerHeaders = () => ({ 'X-Loupe-Viewer': 'viewer-new' }); }
    if (change === 'held') b.heldByOther = true;
    if (change === 'focus') { h.focus(b); h.sync.panesChanged(); }
    const before = h.inputs().length;
    pending.resolve(res(404, { code: 'noMatch' }));
    await flush();
    const after = h.inputs().slice(before);
    assert.equal(after.filter((c) => c.url.includes('emulator-9999') || c.init.headers['X-Loupe-Viewer'] !== 'viewer-3').length, 0, `${change}: ${JSON.stringify(after.map((c) => [c.url, c.body]))}`);
    assert.equal(b.touches.length, 0, change);
    if (change !== 'held') assert.equal(b.sent.length, 0, `${change}: queued text`);
    if (change === 'held') {
      const m = h.mirrors().find((x) => x.pane === 2);
      assert.deepEqual([m.via, m.reason], ['skipped', 'held by another viewer']);
    }
  }
});

await test('the gate is read again before a fallback touch', async () => {
  const pending = deferred();
  const h = harness(2, { answers: () => pending.promise });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  await flush();
  h.panes[1].heldByOther = true;
  pending.resolve(res(409, { code: '' })); // busy: would go by point
  await flush();
  assert.equal(h.panes[1].touches.length, 0);
  assert.equal(h.mirrors()[0].via, 'skipped');
});

await test('one sibling skipped does not stop the others', async () => {
  const h = harness(3, { targetMeta: { 'emulator-5556': { os: 'android', handsOff: true } } });
  await ready(h);
  h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  await flush();
  assert.equal(h.panes[1].sent.length, 0);
  assert.equal(h.panes[2].sent.length, 1);
});

await test('nav keys go once, by name, on key-up; Back skips an iOS sibling', async () => {
  const h = harness(3);
  await ready(h);
  const src = h.panes[0];
  h.sync.key(src, 0, 4, new Uint8Array(6));
  await flush();
  assert.equal(h.inputs().length, 0);
  h.sync.key(src, 1, 4, new Uint8Array(6));
  await flush();
  const inputs = h.inputs();
  assert.equal(inputs.length, 1);
  assert.equal(inputs[0].url, '/api/input?target=emulator-5556');
  assert.deepEqual(inputs[0].body, { action: 'button', button: 'back' });
  assert.equal(h.panes[1].sent.length + h.panes[2].sent.length, 0);
  const st = h.sync.stateFor(3);
  assert.equal(st.text, 'no Back on iOS');
  assert.equal(st.tone, 'warn');
  const ios = h.mirrors().find((m) => m.target === 'sim:AAA');
  assert.deepEqual([ios.input, ios.via, ios.reason], ['button', 'skipped', 'noButton']);
  // Recents from the nav row reaches iOS as appSwitcher.
  h.sync.key(src, 1, 187, new Uint8Array(6));
  await flush();
  const sw = h.inputs().filter((c) => c.url === '/api/input?target=sim%3AAAA');
  assert.deepEqual(sw[0].body, { action: 'button', button: 'appSwitcher' });
});

await test('an iOS source\'s appSwitcher reaches Android as recents', async () => {
  const h = harness(2, { targets: ['sim:AAA', 'emulator-5554'] });
  await ready(h);
  h.sync.button(h.panes[0], 'appSwitcher');
  await flush();
  assert.deepEqual(h.inputs()[0].body, { action: 'button', button: 'recents' });
});

await test('a failed button call shows a sticky chip', async () => {
  const h = harness(2, { answers: () => res(409, { code: 'hubHeld' }) });
  await ready(h);
  h.sync.button(h.panes[0], 'home');
  await flush();
  assert.equal(h.sync.stateFor(2).text, 'Xcode holds buttons');
});

await test('overflow drops and shows behind until the queue drains', async () => {
  const pending = deferred();
  const h = harness(2, { answers: () => pending.promise, opts: { queueDepth: 2 } });
  await ready(h);
  await tap(h, h.panes[0], 200, 200); // running
  for (let i = 0; i < 4; i++) h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  await flush();
  const st = h.sync.stateFor(2);
  assert.equal(st.state, 'behind');
  assert.equal(st.text, 'behind, dropped 2');
  pending.resolve(res(200, {}));
  await flush();
  assert.equal(h.panes[1].sent.length, 2);
  assert.notEqual(h.sync.stateFor(2).state, 'behind');
});

await test('a long press cleared mid-hold still lifts the finger', async () => {
  const h = harness(2, { answers: () => res(501, {}) });
  await ready(h);
  await tap(h, h.panes[0], 200, 200, 900);
  await flush();
  assert.deepEqual(h.panes[1].touches.map((x) => x[0]), [ACTION_DOWN]);
  h.sync.setOn(false);
  await h.advance(1000);
  assert.deepEqual(h.panes[1].touches.map((x) => x[0]), [ACTION_DOWN, ACTION_UP]);
});

await test('a swipe cleared mid-replay lifts at the last point sent', async () => {
  const h = harness(2);
  await ready(h);
  const src = h.panes[0];
  h.sync.pointer(src, ACTION_DOWN, 0.5, 0.8, h.now);
  await h.advance(100);
  h.sync.pointer(src, ACTION_MOVE, 0.5, 0.6, h.now);
  await h.advance(100);
  h.sync.pointer(src, ACTION_MOVE, 0.5, 0.4, h.now);
  await h.advance(100);
  h.sync.pointer(src, ACTION_UP, 0.5, 0.3, h.now);
  await flush();
  await h.advance(150); // DOWN, then the first MOVE after 100 ms
  h.sync.setOn(false);
  await h.advance(1000);
  const t = h.panes[1].touches;
  assert.deepEqual(t.map((x) => x[0]), [ACTION_DOWN, ACTION_MOVE, ACTION_UP]);
  assert.deepEqual(t[2], [ACTION_UP, 0.5, 0.6]);
});

await test('closing a sibling, replacing it, or focusing it clears its queue', async () => {
  for (const change of ['close', 'replace', 'focus']) {
    const pending = deferred();
    const h = harness(3, { answers: () => pending.promise });
    await ready(h);
    await tap(h, h.panes[0], 200, 200);
    h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
    await flush();
    const b = h.panes[1];
    if (change === 'close') h.remove(b);
    if (change === 'replace') b.targetId = 'emulator-9999';
    if (change === 'focus') h.focus(b);
    h.sync.panesChanged();
    pending.resolve(res(200, {}));
    await flush();
    assert.equal(b.sent.length, 0, change);
    // The other sibling is untouched unless focus moved (which clears the old source's state only).
    if (change !== 'focus') assert.equal(h.panes[h.panes.length - 1].sent.length, 1, change);
  }
});

await test('focus moving refetches the new source\'s tree', async () => {
  const h = harness(2);
  await ready(h);
  h.focus(h.panes[1]);
  h.sync.panesChanged();
  await flush();
  assert.equal(h.uiFetches, 2);
  assert.equal(h.calls[h.calls.length - 1].url, '/api/ui?target=emulator-5556');
  assert.equal(h.sync.stateFor(2).state, 'source');
  assert.equal(h.sync.stateFor(1).state, 'synced');
});

await test('sync off clears queues and reports the count', async () => {
  const pending = deferred();
  const h = harness(2, { answers: () => pending.promise });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  await flush();
  h.sync.setOn(false);
  pending.resolve(res(200, {}));
  await flush();
  assert.equal(h.panes[1].sent.length, 0);
  assert.deepEqual(h.reports.filter((r) => r.event !== 'sync-mirror').map((r) => r.event), ['sync-on', 'sync-off']);
  assert.equal(h.sync.stateFor(1), null);
  assert.equal(h.sync.stateFor(2), null);
});

await test('auto-off below two panes, and no auto-on after', async () => {
  const h = harness(2);
  await ready(h);
  const b = h.panes[1];
  h.remove(b);
  h.sync.panesChanged();
  assert.equal(h.sync.on(), false);
  assert.deepEqual(h.reports.at(-1), { event: 'sync-off', count: 1 });
  h.panes.push(b);
  h.sync.panesChanged();
  assert.equal(h.sync.on(), false);
  assert.equal(h.sync.stateFor(1), null);
});

await test('input while off does nothing', async () => {
  const h = harness(2);
  await tap(h, h.panes[0], 200, 200);
  h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  h.sync.wheel(h.panes[0], 0.5, 0.5, 0, 1);
  h.sync.button(h.panes[0], 'home');
  await flush();
  assert.equal(h.calls.length, 0);
  assert.equal(h.panes[1].sent.length + h.panes[1].touches.length + h.panes[1].scrolls.length, 0);
});

await test('a hung source tree read does not block the next source, and times out', async () => {
  // The first /api/ui never answers; every later one does.
  let n = 0;
  const ui = (target) => (n++ === 0 ? new Promise(() => {}) : res(200, screen(target)));
  const h = harness(2, { ui, opts: { treeTimeoutMs: 3000 } });
  await ready(h);
  h.focus(h.panes[1]);
  h.sync.panesChanged();
  await flush();
  assert.equal(h.uiFetches, 2, 'the new source reads its own tree at once');
  assert.equal(h.sync._tree().target, 'emulator-5556');

  // Same source: the hung read ends at the timeout, and the hover that came
  // in meanwhile reads again.
  n = 0;
  const g = harness(2, { ui, opts: { treeTimeoutMs: 3000 } });
  await ready(g);
  g.sync.hover(g.panes[0], true);
  assert.equal(g.uiFetches, 1, 'one read at a time');
  await g.advance(3001);
  assert.equal(g.uiFetches, 2);
  await tap(g, g.panes[0], 200, 200);
  await flush();
  assert.equal(g.mirrors()[0].via, 'id');
});

await test('a button is queued at the press and waits for the source\'s own press', async () => {
  const TEXT = new Uint8Array([0x16, 0, 0, 0, 1, 97]);
  const h = harness(3);
  await ready(h);
  const pressed = deferred();
  h.sync.button(h.panes[0], 'home', pressed.promise);
  h.sync.text(h.panes[0], TEXT);
  await flush();
  assert.equal(h.inputs().length, 0, 'no button before the source pressed');
  assert.equal(h.panes[1].sent.length, 0, 'text waits behind the button');
  pressed.resolve(true);
  await flush();
  assert.deepEqual(h.mirrors().filter((m) => m.pane === 2).map((m) => m.input), ['button', 'text']);
  assert.equal(h.inputs().length, 2);

  // The source's press failed or was declined: siblings get no button.
  const d = harness(2);
  await ready(d);
  const declined = deferred();
  d.sync.button(d.panes[0], 'home', declined.promise);
  d.sync.text(d.panes[0], TEXT);
  declined.resolve(false);
  await flush();
  assert.equal(d.inputs().length, 0);
  assert.equal(d.panes[1].sent.length, 1);

  // Focus moves to a sibling while the source's call is out: the new
  // source never gets the old button.
  const f = harness(3);
  await ready(f);
  const slow = deferred();
  f.sync.button(f.panes[0], 'home', slow.promise);
  f.focus(f.panes[1]);
  f.sync.panesChanged();
  slow.resolve(true);
  await flush();
  assert.deepEqual(f.inputs().map((c) => c.init.headers['X-Loupe-Viewer']), ['viewer-3']);

  // A source press that never answers holds the siblings for one call
  // timeout at most, then the button is dropped and later input goes on.
  const g = harness(2);
  await ready(g);
  g.sync.button(g.panes[0], 'home', new Promise(() => {}));
  g.sync.text(g.panes[0], TEXT);
  await g.advance(DEFAULTS.callTimeoutMs - 1);
  assert.equal(g.panes[1].sent.length, 0);
  await g.advance(2);
  assert.equal(g.inputs().length, 0);
  assert.equal(g.panes[1].sent.length, 1);
});

await test('source independence: hooks return at once with every fetch hanging, and never throw', async () => {
  const h = harness(2, { ui: () => new Promise(() => {}), answers: () => new Promise(() => {}) });
  h.sync.setOn(true);
  const src = h.panes[0];
  assert.equal(h.sync.pointer(src, ACTION_DOWN, 0.2, 0.2, h.now), undefined);
  assert.equal(h.sync.pointer(src, ACTION_MOVE, 0.2, 0.2, h.now), undefined);
  assert.equal(h.sync.pointer(src, ACTION_UP, 0.2, 0.2, h.now), undefined);
  // A broken pane list or a throwing fetch stays inside the module.
  const broken = mount({
    panes: { list: () => { throw new Error('boom'); }, focused: () => { throw new Error('boom'); } },
    fetchImpl: () => { throw new Error('boom'); },
    pickTarget, treeIsStale,
  });
  assert.doesNotThrow(() => {
    broken.pointer(src, ACTION_DOWN, 0.1, 0.1, 0);
    broken.pointer(src, ACTION_UP, 0.1, 0.1, 10);
    broken.wheel(src, 0.1, 0.1, 0, 1);
    broken.key(src, 0, 66, new Uint8Array(6));
    broken.text(src, new Uint8Array(6));
    broken.button(src, 'home');
    broken.hover(src, true);
    broken.shape(src);
  });
});

await test('no echo: a sibling acting on mirrored input asks sync for nothing', async () => {
  // A sibling's sendTouchNorm / sendScrollNorm / send never call back into
  // sync (pane.test.mjs pins that on the real pane); here a sibling that
  // did would show as a second mirror.
  const h = harness(2);
  await ready(h);
  await tap(h, h.panes[0], 500, 1100);
  h.sync.wheel(h.panes[0], 0.5, 0.5, 0, 1);
  h.sync.text(h.panes[0], new Uint8Array([0x16, 0, 0, 0, 1, 97]));
  h.sync.button(h.panes[0], 'home');
  await flush();
  assert.equal(h.mirrors().length, 4);
  assert.ok(h.mirrors().every((m) => m.pane === 2));
});

await test('retargeting the source pane starts a fresh tree read, and the old read is dropped', async () => {
  const hung = deferred();
  let n = 0;
  const ui = (target) => (n++ === 0 ? hung.promise : res(200, screen(target)));
  const h = harness(2, { ui });
  await ready(h);
  assert.equal(h.uiFetches, 1);
  // A pane retargeted without a panes change event (the target list's
  // fallback): the pointer coming over the canvas is what sync sees next.
  h.panes[0].targetId = 'emulator-9999';
  h.sync.hover(h.panes[0], true);
  await flush();
  assert.equal(h.uiFetches, 2, 'the new target reads its tree without waiting for the hung one');
  assert.equal(h.sync._tree().target, 'emulator-9999');
  hung.resolve(res(200, screen('emulator-5554')));
  await flush();
  assert.equal(h.sync._tree().target, 'emulator-9999', 'the old target\'s late answer does not fill the cache');
});

await test('a button\'s wait for the source press does not count a prompt the person is answering', async () => {
  // iOS answers hubHeld; the page asks before reclaiming. The person takes
  // 20 s to agree, the reclaim restarts SpringBoard for 12 s, and then the
  // press goes through: siblings still get the button.
  const TEXT = new Uint8Array([0x16, 0, 0, 0, 1, 97]);
  const h = harness(2);
  await ready(h);
  const pressed = deferred();
  const press = h.sync.button(h.panes[0], 'home', pressed.promise);
  h.sync.text(h.panes[0], TEXT);
  await h.advance(1000);
  press.asking();
  await h.advance(20000);
  press.answered();
  await h.advance(12000);
  assert.equal(h.inputs().length, 0, 'nothing before the source pressed');
  pressed.resolve(true);
  await flush();
  assert.deepEqual(h.mirrors().map((m) => m.input), ['button', 'text']);

  // Declined at the prompt: the source resolves false, siblings get nothing
  // and later input goes on.
  const d = harness(2);
  await ready(d);
  const declined = deferred();
  const dp = d.sync.button(d.panes[0], 'home', declined.promise);
  d.sync.text(d.panes[0], TEXT);
  dp.asking();
  await d.advance(30000);
  declined.resolve(false);
  await flush();
  assert.equal(d.inputs().length, 0);
  assert.equal(d.panes[1].sent.length, 1);

  // After the answer the wait is bounded again: a reclaim and press that
  // never answer release the queue once the server's reclaim budget and one
  // call have passed, and the button is dropped.
  const g = harness(2);
  await ready(g);
  const gp = g.sync.button(g.panes[0], 'home', new Promise(() => {}));
  g.sync.text(g.panes[0], TEXT);
  gp.asking();
  await g.advance(60000);
  gp.answered();
  await g.advance(DEFAULTS.reclaimMs + DEFAULTS.callTimeoutMs - 1);
  assert.equal(g.panes[1].sent.length, 0);
  await g.advance(2);
  assert.equal(g.inputs().length, 0);
  assert.equal(g.panes[1].sent.length, 1);

  // With sync off there is nothing to hold, and the handle still answers.
  const off = harness(2);
  const op = off.sync.button(off.panes[0], 'home', Promise.resolve(true));
  assert.doesNotThrow(() => { op.asking(); op.answered(); });
});

await test('focus moving while a button\'s prompt is open drops that button for every sibling', async () => {
  // Three panes. A's press meets the hubHeld prompt; the person moves focus
  // to B and types there before answering. C must get B's text without
  // waiting on the prompt, and agreeing afterwards sends C no button.
  const TEXT = new Uint8Array([0x16, 0, 0, 0, 1, 97]);
  const h = harness(3);
  await ready(h);
  const [a, b, c] = h.panes;
  const pressed = deferred();
  const press = h.sync.button(a, 'home', pressed.promise);
  await h.advance(500);
  press.asking();
  h.focus(b);
  h.sync.panesChanged();
  h.sync.text(b, TEXT);
  await flush();
  assert.equal(c.sent.length, 1, 'C got B\'s text while the prompt was open');
  assert.equal(a.sent.length, 1, 'A, now a sibling, got B\'s text');
  await h.advance(60000);
  press.answered();
  pressed.resolve(true);
  await h.advance(DEFAULTS.reclaimMs + DEFAULTS.callTimeoutMs);
  assert.deepEqual(h.inputs().filter((x) => x.body.action === 'button'), [], 'no sibling got the old source\'s button');

  // Focus moved while the source's call was out, and the prompt opened
  // after: the button is dropped as the prompt opens.
  const g = harness(3);
  await ready(g);
  const gPressed = deferred();
  const gp = g.sync.button(g.panes[0], 'home', gPressed.promise);
  g.focus(g.panes[1]);
  g.sync.panesChanged();
  g.sync.text(g.panes[1], TEXT);
  await flush();
  assert.equal(g.panes[2].sent.length, 0, 'held for at most one call while the press is out');
  gp.asking();
  await flush();
  assert.equal(g.panes[2].sent.length, 1, 'released once the prompt opens');
  gp.answered();
  gPressed.resolve(true);
  await g.advance(DEFAULTS.reclaimMs + DEFAULTS.callTimeoutMs);
  assert.deepEqual(g.inputs().filter((x) => x.body.action === 'button'), []);
});

await test('a button\'s wait for the source press runs from the press, not from the queue head', async () => {
  // A tap whose call hangs holds the sibling's queue for one call timeout;
  // the source's press goes through just after the deadline counted from
  // the press, so the sibling gets no button.
  const answers = (target, body) => (body.action === 'tap' ? new Promise(() => {}) : res(200, { ok: true }));
  const h = harness(2, { answers });
  await ready(h);
  await tap(h, h.panes[0], 200, 200);
  const pressed = deferred();
  h.sync.button(h.panes[0], 'home', pressed.promise);
  await h.advance(DEFAULTS.callTimeoutMs + 500);
  pressed.resolve(true);
  await flush();
  await h.advance(DEFAULTS.callTimeoutMs * 2);
  assert.deepEqual(h.inputs().filter((c) => c.body.action === 'button'), []);
});

await test('a sibling retargeted mid-gesture gets no touch-up on its new target', async () => {
  const h = harness(2, { answers: () => res(501, {}) });
  await ready(h);
  await tap(h, h.panes[0], 200, 200, 900);
  await flush();
  assert.deepEqual(h.panes[1].touches.map((x) => x[0]), [ACTION_DOWN]);
  h.panes[1].targetId = 'emulator-9999';
  h.sync.panesChanged();
  await h.advance(1000);
  assert.deepEqual(h.panes[1].touches.map((x) => x[0]), [ACTION_DOWN], 'long press');

  const g = harness(2);
  await ready(g);
  const src = g.panes[0];
  g.sync.pointer(src, ACTION_DOWN, 0.5, 0.8, g.now);
  await g.advance(100);
  g.sync.pointer(src, ACTION_MOVE, 0.5, 0.6, g.now);
  await g.advance(100);
  g.sync.pointer(src, ACTION_UP, 0.5, 0.3, g.now);
  await flush();
  await g.advance(50);
  g.panes[1].targetId = 'emulator-9999';
  g.sync.panesChanged();
  await g.advance(1000);
  assert.ok(!g.panes[1].touches.some((x) => x[0] === ACTION_UP), 'swipe');
});

console.log(failures ? `\n${failures} failing` : '\nall passing');
process.exit(failures ? 1 : 0);
