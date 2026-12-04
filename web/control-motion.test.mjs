// control.js's motion, its transactions reader and its haptics. The pill's
// first tests (control.test.mjs) run it with none of these on; here the
// timers, fetch, animate and vibrate are all fakes the test drives.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { TOKENS, viewFor, txTracker, routeMissing, mount, pillTop, pillBelow, PILL_FRAMELESS_TOP, PILL_GAP } from './control.js';
import { fakeDocument, FakeElement } from './fakedom.js';

const enc = (o) => new TextEncoder().encode(JSON.stringify(o));
const driving = { held: false, holder: 0, agent: 'driving', agentName: 'claude' };
const waiting = { held: true, holder: 3, agent: 'waiting', agentName: 'claude' };
const idle = { held: false, holder: 0, agent: 'idle', agentName: '' };

const flush = async (n = 12) => { for (let i = 0; i < n; i++) await Promise.resolve(); };

// A clock whose timers run only when the test moves it.
function clock() {
  let t = 1000;
  let next = 1;
  const timers = new Map();
  return {
    now: () => t,
    setTimeout(fn, ms) {
      const id = next++;
      timers.set(id, { at: t + ms, fn });
      return id;
    },
    clearTimeout(id) { timers.delete(id); },
    pending: () => timers.size,
    async advance(ms) {
      const end = t + ms;
      for (;;) {
        let due = null;
        for (const [id, x] of timers) if (x.at <= end && (!due || x.at < due.x.at)) due = { id, x };
        if (!due) break;
        timers.delete(due.id);
        t = Math.max(t, due.x.at);
        due.x.fn();
        await flush();
      }
      t = end;
      await flush();
    },
  };
}

const ok = (body) => ({ status: 200, ok: true, json: async () => body, text: async () => JSON.stringify(body) });
const plain404 = () => ({ status: 404, ok: false, json: async () => { throw new Error('not json'); }, text: async () => '404 page not found\n' });
const json404 = () => ({ status: 404, ok: false, json: async () => ({ error: 'no such target' }), text: async () => '{"error":"no such target"}' });
const tx = (id, state, extra = {}) => ({ id, state, agent: 'claude', detail: '', ...extra });

// rig mounts a pill with every optional dep faked. responses is the script
// fetch answers from, in order; once it runs out a request hangs, like a
// long-poll with nothing to say.
function rig({ responses = [], reduce = false, animate = true, timed = true, hidden = false } = {}) {
  const ck = clock();
  const calls = [];
  const buzzes = [];
  const anims = [];
  const script = responses.slice();
  const hung = [];
  const doc = Object.create(fakeDocument);
  doc.hidden = hidden;
  doc.createElement = (tag) => {
    const el = new FakeElement(tag);
    if (animate) {
      el.animate = (frames, opts) => {
        const a = { el, frames, opts, cancelled: false, cancel() { this.cancelled = true; }, onfinish: null };
        anims.push(a);
        return a;
      };
    }
    return el;
  };
  doc.createElementNS = doc.createElement;
  const host = new FakeElement('div');
  const reports = [];
  let taps = 0;
  const deps = {
    doc, host, report: (r) => reports.push(r), takeOver: () => { taps++; },
    matchMedia: () => ({ matches: reduce }),
    vibrate: (p) => { buzzes.push(p); return true; },
    fetch: (url, init) => {
      calls.push({ url, init });
      if (!script.length) return new Promise((resolve) => hung.push(resolve));
      const r = script.shift();
      return Promise.resolve(typeof r === 'function' ? r() : ok(r));
    },
    targetId: () => 'avd:Pixel',
  };
  if (timed) Object.assign(deps, { setTimeout: ck.setTimeout, clearTimeout: ck.clearTimeout, now: ck.now });
  const c = mount(deps);
  const pill = host.querySelector('.agentPill');
  const [mark, label, button] = pill.children;
  return {
    // Answer the oldest request still waiting, as the server does when
    // something happens.
    answer: async (body) => { hung.shift()(ok(body)); await flush(); },
    c, ck, calls, buzzes, anims, reports, host, pill, mark, label, button, taps: () => taps,
    // Let a change through its coalescing window and its text swap.
    settle: async () => { await flush(); await ck.advance(300); },
  };
}

// finishEdit takes a rig that is driving through an edit's start and end.
async function edit(r, end, detail) {
  await r.answer({ transaction: tx('a', 'open'), seq: 1 });
  await r.settle();
  await r.answer({ transaction: tx('a', end, detail ? { detail } : {}), seq: 2 });
  await r.settle();
}

// --- pure ------------------------------------------------------------------

test('viewFor: waiting outranks an open transaction, which outranks driving', () => {
  const none = { open: null, dwell: null };
  const open = { open: tx('a', 'open'), dwell: null };
  assert.equal(viewFor(idle, none, 1), null);
  assert.equal(viewFor(driving, none, 1).kind, 'driving');
  assert.equal(viewFor(driving, open, 1).kind, 'editing');
  assert.equal(viewFor(driving, open, 1).text, 'claude is editing');
  assert.equal(viewFor(waiting, open, 1).kind, 'waiting');
});

test('viewFor: a closed transaction holds the pill, and the agent can be gone', () => {
  const dwell = { open: null, dwell: { kind: 'updated', text: 'Updated' } };
  assert.equal(viewFor(driving, dwell, 1).kind, 'updated');
  assert.equal(viewFor(idle, dwell, 1).kind, 'updated');
  assert.equal(viewFor(idle, dwell, 1).takeOver, false);
  assert.equal(viewFor(driving, dwell, 1).takeOver, true);
  assert.equal(viewFor(waiting, dwell, 1).kind, 'waiting');
});

test('viewFor: Take over follows the agent driving, not the transaction', () => {
  assert.equal(viewFor(driving, { open: tx('a', 'open'), dwell: null }, 1).takeOver, true);
  assert.equal(viewFor(waiting, { open: null, dwell: null }, 1).takeOver, false);
});

test('txTracker: a transaction already closed on the first poll is not news', () => {
  const t = txTracker();
  assert.deepEqual(t.feed(tx('a', 'done')), { open: null, closed: null });
  assert.deepEqual(t.feed(tx('a', 'done')), { open: null, closed: null });
});

test('txTracker: one that ends while watched is reported once, by id', () => {
  const t = txTracker();
  t.feed(null);
  assert.equal(t.feed(tx('a', 'open')).open.id, 'a');
  assert.deepEqual(t.feed(tx('a', 'done', { detail: 'Saved 3 files' })).closed, { kind: 'updated', text: 'Saved 3 files', id: 'a' });
  assert.equal(t.feed(tx('a', 'done')).closed, null);
  assert.equal(t.feed(tx('b', 'error')).closed.kind, 'failed');
  assert.equal(t.feed(tx('c', 'expired')).closed.kind, 'failed');
});

test('txTracker: cancelled shows nothing', () => {
  const t = txTracker();
  t.feed(null);
  t.feed(tx('a', 'open'));
  assert.deepEqual(t.feed(tx('a', 'cancelled')), { open: null, closed: null });
});

test('routeMissing tells the mux 404 from loupe\'s own', () => {
  assert.equal(routeMissing('404 page not found\n'), true);
  assert.equal(routeMissing('{"error":"no such target"}'), false);
});

// --- the reader ------------------------------------------------------------

test('a server without the route leaves the pill on driving, and asks once', async () => {
  const r = rig({ responses: [plain404] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  await r.ck.advance(60000);
  assert.equal(r.calls.length, 1);
  assert.equal(r.pill.dataset.agent, 'driving');
  assert.equal(r.label.textContent, 'claude is driving');
  // A reconnect does not ask again.
  r.c.clear();
  r.c.onInit({ viewer: 3, control: true });
  await r.ck.advance(60000);
  assert.equal(r.calls.length, 1);
  assert.ok(r.reports.some((x) => x.event === 'control-transactions' && x.state === 'unsupported'));
});

test('a JSON 404 is a target that is gone, not a missing route: it retries with backoff', async () => {
  const r = rig({ responses: [json404, json404, { transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  await flush();
  assert.equal(r.calls.length, 1);
  await r.ck.advance(999);
  assert.equal(r.calls.length, 1);
  await r.ck.advance(1);
  assert.equal(r.calls.length, 2);
  await r.ck.advance(1999);
  assert.equal(r.calls.length, 2);
  await r.ck.advance(1);
  // The third succeeds, and the next is already waiting.
  assert.equal(r.calls.length, 4);
  r.c.clear();
});

test('the first request is a snapshot; later ones long-poll after the last seq', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 4 }, { transaction: null, seq: 9 }] });
  r.c.onInit({ viewer: 3, control: true });
  await flush();
  assert.equal(r.calls[0].url, '/api/transactions?target=avd%3APixel');
  assert.equal(r.calls[1].url, '/api/transactions?target=avd%3APixel&after=4&wait=25s');
  assert.equal(r.calls[2].url, '/api/transactions?target=avd%3APixel&after=9&wait=25s');
  r.c.clear();
});

test('an edit goes driving -> editing -> updated, then back after the dwell', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'driving');
  await r.answer({ transaction: tx('a', 'open'), seq: 1 });
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'editing');
  assert.equal(r.label.textContent, 'claude is editing');
  await r.answer({ transaction: tx('a', 'done', { detail: 'Updated' }), seq: 2 });
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'updated');
  assert.equal(r.label.textContent, 'Updated');
  assert.equal(r.host.dataset.agent, 'driving');
  await r.ck.advance(TOKENS.dwellUpdated - 300 - 1);
  assert.equal(r.pill.dataset.agent, 'updated');
  await r.ck.advance(1);
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'driving');
  assert.equal(r.label.textContent, 'claude is driving');
  assert.deepEqual(r.reports.filter((x) => x.event === 'control-banner').map((x) => x.state),
    ['driving', 'editing', 'updated', 'driving']);
});

test('a failed edit holds for its own, longer dwell', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  await r.answer({ transaction: tx('a', 'open'), seq: 1 });
  await r.settle();
  await r.answer({ transaction: tx('a', 'error'), seq: 2 });
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'failed');
  assert.equal(r.label.textContent, 'Edit failed');
  await r.ck.advance(TOKENS.dwellFailed - 300 - 1);
  assert.equal(r.pill.dataset.agent, 'failed');
  await r.ck.advance(1);
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'driving');
});

test('an edit that ends inside the window of its start is held until the window closes', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  await r.answer({ transaction: tx('a', 'open'), seq: 1 });
  await r.answer({ transaction: tx('a', 'done'), seq: 2 });
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'updated');
  assert.deepEqual(r.reports.filter((x) => x.event === 'control-banner').map((x) => x.state), ['driving', 'editing', 'updated']);
});

test('a transaction already closed when the page opens does not flash', async () => {
  const r = rig({ responses: [{ transaction: tx('a', 'done'), seq: 7 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'driving');
  assert.equal(r.reports.filter((x) => x.event === 'control-banner').length, 1);
});

test('waiting takes the pill from an open edit, and the edit comes back after', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }, { transaction: tx('a', 'open'), seq: 1 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'editing');
  r.c.handleMessage(enc(waiting));
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'waiting');
  assert.equal(r.button.hidden, true);
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'editing');
});

test('clear stops the reader, its timers and the dwell', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  await r.answer({ transaction: tx('a', 'open'), seq: 1 });
  await r.settle();
  await r.answer({ transaction: tx('a', 'done'), seq: 2 });
  await r.settle();
  assert.ok(r.ck.pending() > 0, 'a dwell is running');
  r.c.clear();
  assert.equal(r.ck.pending(), 0);
  assert.equal(r.pill.hidden, true);
  assert.equal(r.host.dataset.agent, undefined);
  const n = r.calls.length;
  await r.ck.advance(60000);
  assert.equal(r.calls.length, n);
});

test('a request that comes back after clear is ignored', async () => {
  let release;
  const r = rig({ responses: [() => new Promise((res) => { release = () => res(ok({ transaction: tx('a', 'open'), seq: 1 })); })] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.c.clear();
  release();
  await r.settle();
  assert.equal(r.pill.hidden, true);
});

// --- changes landing together ----------------------------------------------

test('changes inside the window collapse into the last', async () => {
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  const before = r.reports.length;
  r.c.handleMessage(enc(waiting));
  r.c.handleMessage(enc(driving));
  r.c.handleMessage(enc(waiting));
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'driving');
  // The first of the burst is shown at once, the rest collapse into the last.
  assert.equal(r.reports.length, before + 2);
});

test('a burst ends on its last state', async () => {
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.c.handleMessage(enc(driving));
  r.c.handleMessage(enc(waiting));
  r.c.handleMessage(enc(idle));
  r.c.handleMessage(enc(waiting));
  await r.settle();
  assert.equal(r.pill.dataset.agent, 'waiting');
  assert.equal(r.label.textContent, 'claude is waiting for you');
});

test('the first change after a quiet spell is applied at once', async () => {
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  assert.equal(r.pill.hidden, false);
  assert.equal(r.label.textContent, 'claude is driving');
});

// --- motion ----------------------------------------------------------------

test('appear springs the capsule in, and disappear takes it out before hiding it', async () => {
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  const a = r.anims.find((x) => x.el === r.pill);
  assert.equal(a.opts.duration, TOKENS.appear.ms);
  assert.equal(a.opts.easing, TOKENS.appear.easing);
  await r.settle();
  r.c.handleMessage(enc(idle));
  const out = r.anims.at(-1);
  assert.equal(out.opts.duration, TOKENS.disappear.ms);
  assert.equal(r.pill.hidden, false, 'still on screen while it leaves');
  out.onfinish();
  assert.equal(r.pill.hidden, true);
});

// The pill is at the top of the device: it comes down into place and leaves
// upward, the mirror of the bottom version's +8 and +4.
test('appear starts above its place and disappear leaves upward', async () => {
  assert.equal(TOKENS.appear.y, -8);
  assert.equal(TOKENS.disappear.y, -4);
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  const a = r.anims.find((x) => x.el === r.pill);
  assert.match(a.frames[0].transform, /^translateY\(-8px\)/);
  assert.equal(a.frames[1].transform, 'none');
  await r.settle();
  r.c.handleMessage(enc(idle));
  const out = r.anims.at(-1);
  assert.match(out.frames[1].transform, /^translateY\(-4px\)/);
});

test('a morph animates the width between the two contents and swaps the text between', async () => {
  const r = rig();
  r.pill.getBoundingClientRect = () => ({ width: 40 + r.label.textContent.length * 8 });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.anims.length = 0;
  r.c.handleMessage(enc(waiting));
  await r.ck.advance(0);
  const w = r.anims.find((x) => x.el === r.pill && x.frames[0].width);
  assert.ok(w, 'a width animation');
  const from = 40 + 'claude is driving'.length * 8;
  const to = 40 + 'claude is waiting for you'.length * 8;
  assert.deepEqual(w.frames, [{ width: `${from}px` }, { width: `${to}px` }]);
  assert.equal(w.opts.duration, TOKENS.morph.ms);
  // Old text is still there while it fades out.
  assert.equal(r.label.textContent, 'claude is driving');
  await r.ck.advance(TOKENS.textOut.ms);
  assert.equal(r.label.textContent, 'claude is waiting for you');
  const into = r.anims.at(-1);
  assert.ok(into.opts.delay === TOKENS.textIn.delay || r.anims.some((x) => x.el === r.label && x.opts.delay === TOKENS.textIn.delay));
  w.onfinish();
  assert.equal(r.pill.style.width, '');
});

test('the morph counts the 28px Take over circle: driving to waiting drops it from the width', async () => {
  const r = rig();
  // The circle, its 8px gap and the 10px the padding gives back are 26px.
  const CIRCLE = 26;
  r.pill.getBoundingClientRect = () => ({ width: 40 + r.label.textContent.length * 8 + (r.button.hidden ? 0 : CIRCLE) });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.anims.length = 0;
  r.c.handleMessage(enc(waiting));
  await r.ck.advance(0);
  const w = r.anims.find((x) => x.el === r.pill && x.frames[0].width);
  assert.ok(w, 'a width animation');
  assert.deepEqual(w.frames, [
    { width: `${40 + 'claude is driving'.length * 8 + CIRCLE}px` },
    { width: `${40 + 'claude is waiting for you'.length * 8}px` },
  ]);
  // The button fades out on its own while the width moves.
  assert.ok(r.anims.some((x) => x.el === r.button && x.frames[1].opacity === 0), 'the circle fades');
});

test('the text that left holds nothing once the new text is in', async () => {
  // A fill:forwards out-animation that outlived the swap left the label at
  // opacity 0 for good.
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.anims.length = 0;
  r.c.handleMessage(enc(waiting));
  await r.ck.advance(0);
  const out = r.anims.find((x) => x.el === r.label && x.opts.fill === 'forwards');
  assert.ok(out, 'the text goes out holding its end frame');
  assert.equal(out.cancelled, false);
  await r.ck.advance(TOKENS.textOut.ms);
  assert.equal(out.cancelled, true, 'released at the swap');
});

test('the mark swaps with a pop only when its kind of mark changes', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }, { transaction: tx('a', 'open'), seq: 1 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  // driving -> editing is a ring to a ring.
  assert.equal(r.anims.filter((x) => x.el === r.mark).length, 0);
  r.c.handleMessage(enc(waiting));
  await r.settle();
  assert.equal(r.anims.filter((x) => x.el === r.mark).length, 1);
});

test('a check is an svg path that draws on', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  await edit(r, 'done');
  const svg = r.mark.children[0];
  assert.ok(svg, 'an svg in the mark');
  const path = svg.children[0];
  assert.equal(path.getAttribute('pathLength'), '1');
  const draw = r.anims.find((x) => x.el === path);
  assert.deepEqual(draw.frames, [{ strokeDashoffset: 1 }, { strokeDashoffset: 0 }]);
  assert.equal(draw.opts.duration, TOKENS.check.ms);
});

test('updated pops; failed nudges', async () => {
  const done = rig({ responses: [{ transaction: null, seq: 0 }] });
  done.c.onInit({ viewer: 3, control: true });
  done.c.handleMessage(enc(driving));
  await done.settle();
  await edit(done, 'done');
  assert.ok(done.anims.some((x) => x.el === done.pill && x.frames.some((f) => f.transform === `scale(${TOKENS.pop.peak})`)));
  const bad = rig({ responses: [{ transaction: null, seq: 0 }] });
  bad.c.onInit({ viewer: 3, control: true });
  bad.c.handleMessage(enc(driving));
  await bad.settle();
  await edit(bad, 'error');
  assert.ok(bad.anims.some((x) => x.el === bad.pill && x.frames.some((f) => f.transform === `translateY(${TOKENS.nudge.up}px)`)));
});

test('reduced motion: contents cross-fade over 120ms, the width snaps and nothing pops', async () => {
  const r = rig({ reduce: true });
  r.pill.getBoundingClientRect = () => ({ width: 40 + r.label.textContent.length * 8 });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.equal(r.pill.style['--agent-pill-morph'], `${TOKENS.reduced.ms}ms`);
  r.anims.length = 0;
  r.c.handleMessage(enc(waiting));
  await r.ck.advance(0);
  // The text is already the new one: there is no leaving and re-entering.
  assert.equal(r.label.textContent, 'claude is waiting for you');
  assert.equal(r.anims.some((x) => x.frames.some((f) => f.width || f.transform)), false);
  assert.ok(r.anims.length > 0);
  for (const a of r.anims) assert.equal(a.opts.duration, TOKENS.reduced.ms);
});

test('with no animate (an old browser) every change is a plain swap', async () => {
  const r = rig({ animate: false });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.c.handleMessage(enc(waiting));
  await r.settle();
  assert.equal(r.label.textContent, 'claude is waiting for you');
  r.c.handleMessage(enc(idle));
  await r.settle();
  assert.equal(r.pill.hidden, true);
});

// --- haptics ---------------------------------------------------------------

test('haptics: updated, failed and a new waiting buzz; an appear does not', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.deepEqual(r.buzzes, []);
  await r.answer({ transaction: tx('a', 'open'), seq: 1 });
  await r.settle();
  assert.deepEqual(r.buzzes, [], 'editing is not buzzed');
  await r.answer({ transaction: tx('a', 'done'), seq: 2 });
  await r.settle();
  assert.deepEqual(r.buzzes, [TOKENS.haptics.success]);

  const f = rig({ responses: [{ transaction: null, seq: 0 }] });
  f.c.onInit({ viewer: 3, control: true });
  f.c.handleMessage(enc(driving));
  await f.settle();
  await edit(f, 'error');
  assert.deepEqual(f.buzzes, [TOKENS.haptics.failure]);

  const w = rig();
  w.c.onInit({ viewer: 3, control: true });
  w.c.handleMessage(enc(driving));
  await w.settle();
  w.c.handleMessage(enc(waiting));
  await w.settle();
  assert.deepEqual(w.buzzes, [TOKENS.haptics.waiting]);
});

test('haptics: waiting that cuts into a dwell does not cheer the same transaction twice', async () => {
  const r = rig({ responses: [{ transaction: null, seq: 0 }] });
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  await edit(r, 'error');
  assert.deepEqual(r.buzzes, [TOKENS.haptics.failure]);
  // waiting takes the pill inside the dwell, then ends: back to "Edit failed"
  await r.ck.advance(TOKENS.haptics.gap + 100);
  r.c.handleMessage(enc(waiting));
  await r.settle();
  r.c.handleMessage(enc(driving));
  await r.settle();
  assert.equal(r.label.textContent, 'Edit failed', 'the dwell resumes');
  assert.equal(r.buzzes.filter((b) => b === TOKENS.haptics.failure).length, 1, 'failure buzzed once');
});

test('haptics: waiting that appears on its own is silent, and so is a dwell ending', async () => {
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(waiting));
  await r.settle();
  r.c.handleMessage(enc(idle));
  await r.settle();
  assert.deepEqual(r.buzzes, []);
});

test('haptics: not twice inside a second, and not while the page is hidden', async () => {
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.c.handleMessage(enc(waiting));
  await r.settle();
  assert.equal(r.buzzes.length, 1);
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.c.handleMessage(enc(waiting));
  await r.settle();
  assert.equal(r.buzzes.length, 1, 'inside the gap');
  await r.ck.advance(TOKENS.haptics.gap);
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.c.handleMessage(enc(waiting));
  await r.settle();
  assert.equal(r.buzzes.length, 2);

  const h = rig({ hidden: true });
  h.c.onInit({ viewer: 3, control: true });
  h.c.handleMessage(enc(driving));
  await h.settle();
  h.c.handleMessage(enc(waiting));
  await h.settle();
  assert.deepEqual(h.buzzes, []);
});

test('haptics: the Take over tap vibrates 10ms, even right after another buzz', async () => {
  const r = rig();
  r.c.onInit({ viewer: 3, control: true });
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.c.handleMessage(enc(waiting));
  await r.settle();
  r.c.handleMessage(enc(driving));
  await r.settle();
  r.button.dispatch('click');
  assert.equal(r.taps(), 1);
  assert.equal(r.buzzes.at(-1), TOKENS.haptics.takeOver);
});

test('without vibrate, nothing throws', async () => {
  const doc = fakeDocument;
  const ck = clock();
  const host = new FakeElement('div');
  const c = mount({ doc, host, report() {}, takeOver() {}, setTimeout: ck.setTimeout, clearTimeout: ck.clearTimeout, now: ck.now });
  c.onInit({ viewer: 3, control: true });
  c.handleMessage(enc(driving));
  c.handleMessage(enc(waiting));
  await ck.advance(500);
  host.querySelector('.agentPillTakeOver').dispatch('click');
  c.clear();
});

// --- placement -------------------------------------------------------------

const upright = { display: { x: 30, y: 40, width: 1080, height: 2400 } };

test('pillTop: no frame, a zoomed or a turned view sits 12px in', () => {
  assert.equal(pillTop({ frame: null, scale: 0.3, kind: 'android' }), PILL_FRAMELESS_TOP);
  assert.equal(PILL_FRAMELESS_TOP, 12);
  assert.equal(pillTop({ frame: { ...upright, rotation: 1 }, scale: 0.3, kind: 'android' }), 12);
  assert.equal(pillTop({ frame: { ...upright, displayRotation: 1 }, scale: 0.3, kind: 'android' }), 12);
  assert.equal(pillTop({ frame: { ...upright, contentRotation: 1 }, scale: 0.3, kind: 'ios' }), 12);
  assert.equal(pillTop({ frame: { display: { x: 30, y: 40, width: 2400, height: 1080 } }, scale: 0.3, kind: 'android' }), 12);
});

test('pillTop: a cutout puts the pill under its bottom edge plus the gap', () => {
  // The bezel (40) and the cutout's bottom (120) in display px, at 0.25.
  assert.equal(pillTop({ frame: upright, scale: 0.25, kind: 'android', cutoutBottom: 120 }), Math.round(160 * 0.25 + PILL_GAP));
});

test('pillTop: with no cutout the clearance is a share of the display width, deeper on an iPhone', () => {
  const android = pillTop({ frame: upright, scale: 0.25, kind: 'android' });
  const ios = pillTop({ frame: upright, scale: 0.25, kind: 'ios' });
  assert.equal(android, Math.round((40 + 1080 * 36 / 411) * 0.25 + PILL_GAP));
  assert.equal(ios, Math.round((40 + 1080 * 59 / 393) * 0.25 + PILL_GAP));
  assert.ok(ios > android);
});

test('pillBelow keeps the pill under a banner and a gap, and leaves it when none is in the way', () => {
  assert.equal(pillBelow(30, 100, []), 30);
  // A banner ending 20px into the slot, so the pill goes to 28.
  assert.equal(pillBelow(10, 100, [120]), 20 + PILL_GAP);
  // A banner already above the pill's row.
  assert.equal(pillBelow(60, 100, [120]), 60);
  // Two banners: under the lower.
  assert.equal(pillBelow(10, 100, [120, 150]), 50 + PILL_GAP);
});
