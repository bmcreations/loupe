// Tests for the embedded view. Run: node web/embed.test.mjs
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const {
  isEmbed, parseFollowMode, parseHostMessage, acceptsHostEvent, viewMessage, parseSource,
  mount: mountBridge,
} = await import('./embed.js');
const { followStart, followStep, mount: mountFollow, viewState, tooNarrow, createSwitcher } = await import('./embed-follow.js');
const mount = (win, deps) => mountBridge(win, { ...deps, mountFollow });
const { createPane } = await import('./pane.js');
const { createPanes } = await import('./panes.js');
const { JitterBuffer, ArrivalJitter } = await import('./jitter.js');
const { createRotator, closedExhausted, MSG_ROTATE } = await import('./rotate.js');
const { secondRtt } = await import('./health.js');
const states = await import('./states.js');
const { turnPoint, unturnPoint, unturnVector } = await import('./orientation.js');
const { installFakeDom, fakeDocument, FakeElement, tick } = await import('./fakedom.js');

installFakeDom();
const { mount: mountInspect, likelyQuery, iosTree } = await import('./inspect.js');

const vectors = (name) => JSON.parse(readFileSync(new URL(`../testdata/embed/${name}`, import.meta.url), 'utf8'));
const messages = vectors('messages.json');
const follow = vectors('follow-cases.json');

let failures = 0;
async function test(name, fn) {
  try { await fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.message}`); }
}

const QUERIES = ['?embed=1', '?embed=1&follow=active', '?target=avd:x&embed', '?embedded=1', '?follow=embed', '?peek=1', ''];

await test('isEmbed reads the query parameter alone', () => {
  assert.deepEqual(QUERIES.map(isEmbed), [true, true, true, false, false, false, false]);
});

// Runs the prepaint block that names ?embed, out of the page itself.
const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
const prepaint = page.match(/\(function \(\) \{(?:(?!\}\)\(\);)[\s\S])*\[\?&\]embed[\s\S]*?\}\)\(\);/);

function classesFor(search) {
  const classes = new Set();
  const refuse = () => { throw new Error('the prepaint sized the window'); };
  vm.runInNewContext(prepaint[0], {
    window: { location: { search }, resizeTo: refuse },
    document: { documentElement: { classList: { add: (...c) => c.forEach((x) => classes.add(x)) } } },
  });
  return [...classes].sort();
}

await test('the prepaint agrees with isEmbed, and adds the peek class too', () => {
  assert.ok(prepaint, 'no prepaint block names ?embed');
  for (const q of QUERIES) {
    const want = isEmbed(q) ? ['embed', 'peek'] : q === '?peek=1' ? ['peek'] : [];
    assert.deepEqual(classesFor(q), want, q);
  }
});

// ---------------------------------------------------------------------------
// Shared vectors
// ---------------------------------------------------------------------------
for (const c of messages.hostToView) {
  await test(`host message: ${c.name}`, () => assert.deepEqual(parseHostMessage(c.data), c.want));
}

for (const c of messages.viewToHost) {
  await test(`view message: ${c.name}`, () => {
    const { type, ...fields } = c.data;
    assert.deepEqual(viewMessage(type, fields), c.want);
  });
}

for (const c of messages.viewAccepts) {
  await test(`accepts: ${c.name}`, () => {
    const self = {}, host = {}, other = {};
    const parent = c.source === 'self' ? self : host;
    const source = { parent: host, other, self }[c.source];
    assert.equal(acceptsHostEvent({ source, origin: c.origin, data: c.data }, { parent, self, hostOrigin: c.established }), c.accept);
  });
}

await test('a hello from an opaque origin is refused: nothing could be posted back to it alone', () => {
  const host = {};
  const data = { type: 'loupe.hello', v: 1, nonce: 'n' };
  assert.equal(acceptsHostEvent({ source: host, origin: 'null', data }, { parent: host, self: {}, hostOrigin: null }), false);
});

for (const c of messages.source) {
  await test(`source ${JSON.stringify(c.source)}`, () => assert.deepEqual(parseSource(c.source), c.want));
}

await test('follow modes', () => {
  assert.equal(parseFollowMode('active'), 'active');
  assert.equal(parseFollowMode('session:0f6c'), 'session:0f6c');
  for (const bad of [...follow.badModes, null, undefined, 7]) assert.equal(parseFollowMode(bad), null, JSON.stringify(bad));
});

for (const c of follow.client) {
  await test(`follow: ${c.name}`, () => {
    let state = followStart(c.mode);
    c.steps.forEach((s, i) => {
      const r = followStep(state, s.at, s.event);
      assert.deepEqual(r.action, s.want, `step ${i} at ${s.at}`);
      state = r.state;
    });
  });
}

// ---------------------------------------------------------------------------
// Follow rules the shared vectors leave out
// ---------------------------------------------------------------------------
const P = 'avd:Pixel_10', S = 'sim:5E0B', D = '39061FDJH00B7K';
const ans = (target, extra = {}) => ({
  rev: 1, mode: 'active', target, reason: target ? 'claim' : 'none', agent: 'claude', session: `s-${target}`,
  since: target ? '2026-12-29T10:04:00Z' : null, state: target ? 'up' : '', readiness: target ? 'ready' : 'none', paused: false, ...extra,
});
function run(steps, mode = 'active') {
  let state = followStart(mode);
  return steps.map(([at, event]) => {
    const r = followStep(state, at, event);
    state = r.state;
    return r.action;
  });
}
const START = [[0, { answer: ans(P), running: false }], [400, { switched: P }]];

await test('a followed device that is gone does not hold the view for 10 s', () => {
  const got = run([...START, [60000, { answer: ans(S, { since: '2026-12-29T09:00:00Z' }), running: false }]]);
  assert.deepEqual(got[2], { switch: S });
});

await test('the shown device rebooting shows waiting, then comes back', () => {
  const got = run([...START,
    [9000, { answer: ans(P, { state: 'booting', readiness: 'waiting' }), running: true }],
    [9500, { answer: ans(P), running: true }]]);
  assert.deepEqual(got.slice(2), [{ waiting: true }, { switch: P }]);
});

await test('hands off on the shown device blocks it', () => {
  const got = run([...START, [9000, { answer: ans(P, { readiness: 'blocked' }), running: true }]]);
  assert.deepEqual(got[2], { blocked: P });
});

await test('picking the shown device pauses without a switch', () => {
  const got = run([...START, [1000, { picked: P }], [60000, { answer: ans(S, { since: '2026-12-29T11:00:00Z' }), running: true }]]);
  assert.deepEqual(got.slice(2), [null, null]);
});

await test('Resume during a switch waits for it, then goes without a dwell', () => {
  const later = { answer: ans(S, { since: '2026-12-29T11:00:00Z' }), running: true };
  const got = run([...START, [1000, { picked: D }], [1100, later], [1200, { resumed: true }], [1300, { switched: D }]]);
  assert.deepEqual(got.slice(2), [{ switch: D }, null, null, { switch: S }]);
});

await test('a device lost while the switch to it runs is not shown once the switch finishes', () => {
  const none = (running) => ({ answer: ans(null, { rev: 2 }), running });
  const first = START[0];
  assert.deepEqual(run([first, [100, none(false)], [400, { switched: P }]]).slice(1), [null, { waiting: true }]);
  // The newest answer counts, whichever way it went.
  assert.deepEqual(run([first, [100, none(false)], [200, none(true)], [400, { switched: P }]]).slice(1), [null, null, null]);
  assert.deepEqual(run([first, [100, none(true)], [200, none(false)], [400, { switched: P }]]).slice(1), [null, null, { waiting: true }]);
  // Lost after the switch finished.
  assert.deepEqual(run([...START, [500, none(false)]]).slice(1), [null, { waiting: true }]);
  // With another device to follow there is nothing to dwell on.
  assert.deepEqual(run([first, [100, { answer: ans(S), running: false }], [400, { switched: P }]]).slice(1), [null, { switch: S }]);
  // What was seen of one device says nothing about the next.
  assert.deepEqual(run([first, [100, { picked: D }], [200, none(false)], [400, { switched: P }], [700, { switched: D }], [800, { resumed: true }]]).slice(1),
    [null, null, { switch: D }, null, null]);
});

// ---------------------------------------------------------------------------
// mount
// ---------------------------------------------------------------------------
const HOST = messages.hostOrigin;

function fakeWindow(search, { framed = true } = {}) {
  const listeners = {};
  const posted = [];
  const timers = new Map();
  let nextTimer = 0;
  const win = {
    clock: 0,
    location: { search },
    addEventListener(type, fn) { (listeners[type] ||= new Set()).add(fn); },
    removeEventListener(type, fn) { if (listeners[type]) listeners[type].delete(fn); },
    setTimeout(fn, ms) { timers.set(++nextTimer, { fn, at: win.clock + ms }); return nextTimer; },
    clearTimeout(id) { timers.delete(id); },
    resizeTo() { throw new Error('an embedded view resized its window'); },
    resizeBy() { throw new Error('an embedded view resized its window'); },
  };
  const host = { postMessage: (data, origin) => posted.push({ data, origin }) };
  win.parent = framed ? host : win;
  win.postMessage = () => { throw new Error('posted to itself'); };
  return {
    win, host, posted, listeners, timers,
    say: (data, { source = host, origin = HOST } = {}) => {
      for (const fn of [...(listeners.message || [])]) fn({ source, origin, data });
    },
    // Moves the clock, running each timer that falls due in order.
    async advance(ms) {
      const end = win.clock + ms;
      for (;;) {
        const due = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at)[0];
        if (!due) break;
        timers.delete(due[0]);
        win.clock = Math.max(win.clock, due[1].at);
        due[1].fn();
        await settle();
      }
      win.clock = end;
      await settle();
    },
  };
}
const settle = async () => { for (let i = 0; i < 12; i++) await tick(); };

// A server whose long-polls the test answers by hand, and one transport slot.
function harness(search, { rows = [], framed, hidden = false, slow = false, startTarget, deps } = {}) {
  const w = fakeWindow(search, { framed });
  const polls = [];
  const switches = [];
  const h = {
    ...w, polls, switches, rows, views: [], shown: null, hidden,
    async answer(body) { polls.at(-1).resolve(body); await settle(); },
    async fail(status) { const e = new Error(`HTTP ${status}`); e.status = status; polls.at(-1).reject(e); await settle(); },
    states: () => w.posted.filter((p) => p.data.type === 'loupe.state').map((p) => p.data),
  };
  h.embed = mount(w.win, {
    getJSON: (path, signal) => new Promise((resolve, reject) => polls.push({ path, signal, resolve, reject })),
    currentTarget: () => h.shown,
    targetEpoch: () => h.switches.length,
    likelyQuery, iosTree,
    switchTarget: (id) => new Promise((resolve) => {
      h.shown = id;
      switches.push({ id, done: async () => { resolve(); await settle(); } });
      if (!slow) resolve();
    }),
    capabilities: async () => ['embed', 'follow'],
    targets: async () => h.rows,
    hidden: () => h.hidden,
    now: () => w.win.clock,
    startTarget,
    onView: (v) => h.views.push(v),
    ...deps,
  });
  return h;
}
const row = (id, extra = {}) => ({ id, label: `Label ${id}`, available: true, ...extra });
// A row whose claim is the one ans(id) follows.
const claimed = (id, extra = {}) => row(id, {
  claim: { target: id, agent: 'claude', session: `s-${id}`, since: id === S ? '2026-12-29T10:06:30Z' : '2026-12-29T10:04:00Z', ...extra },
});
const hello = { type: 'loupe.hello', v: 1, nonce: 'n1' };
const command = (type, fields) => ({ ...hello, type: 'loupe.' + type, ...fields });

await test('outside an embedded view mount touches nothing but the query', () => {
  const win = new Proxy({ location: { search: '?peek=1' } }, {
    get(t, k) { if (k in t) return t[k]; throw new Error(`touched window.${String(k)}`); },
  });
  const e = mount(win, {});
  assert.equal(e.active, false);
  e.picked('x'); e.resume(); e.flagRaised(1, 'x'); e.openSource({ source: 'a.kt:1' });
  e.action('capture'); e.notify(); e.stop();
});

await test('nothing is posted before a hello, then only to the origin that said it', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P)] });
  await settle();
  await h.answer(ans(P));
  h.embed.openSource({ source: 'MessageList.kt:661' });
  h.embed.flagRaised(4, P);
  assert.deepEqual(h.posted, []);
  h.say(hello, { source: {}, origin: 'https://example.com' });
  await settle();
  assert.deepEqual(h.posted, []);
  h.say(hello);
  await settle();
  assert.deepEqual(h.posted[0], {
    data: { type: 'loupe.ready', v: 1, nonce: 'n1', capabilities: ['embed', 'follow', 'theme', 'actions', 'targets', 'hostFlag'] },
    origin: HOST,
  });
  assert.deepEqual(h.states(), [{
    type: 'loupe.state', target: P, label: `Label ${P}`, follow: 'active', paused: false,
    claim: { agent: 'claude', session: `s-${P}` }, state: 'streaming',
    targets: [{ id: P, name: `Label ${P}`, claim: null }],
    humanHeld: false, inspectActive: false, flagActive: false,
  }]);
  h.embed.openSource({ source: 'MessageList.kt:661' });
  h.embed.openSource({ source: '/Users/dev/MessageList.kt:661' });
  h.embed.flagRaised(4, P);
  assert.deepEqual(h.posted.slice(2).map((p) => p.data), [
    { type: 'loupe.openSource', file: 'MessageList.kt', line: 661 },
    { type: 'loupe.flagRaised', flagId: 4, target: P },
  ]);
  assert.ok(h.posted.every((p) => p.origin === HOST));
  h.embed.stop();
});

await test('commands require the pinned parent and origin, version and current nonce', async () => {
  const events = [];
  const h = harness('?embed=1', { deps: {
    onHosted: () => events.push('hosted'),
    onAction: (name) => events.push(name),
    onTheme: (theme) => events.push(theme),
  } });
  h.embed.noteRows([row(P)]);
  const commands = [
    command('action', { action: 'takeover' }),
    command('theme', { theme: { bg: '#fff' } }),
    command('selectTarget', { target: P }),
    command('follow', { mode: 'active' }),
  ];
  for (const msg of commands) h.say(msg);
  h.say(hello, { origin: 'null' });
  h.say(hello, { source: {} });
  assert.deepEqual(events, []);
  h.say(hello);
  await settle();
  const next = { ...hello, nonce: 'other', hostActions: true };
  h.say(next, { source: {} });
  h.say(next, { origin: 'https://example.org' });
  h.say(next, { origin: 'null' });
  h.say({ ...next, v: 2 });
  h.say({ ...next, nonce: '' });
  for (const msg of commands) {
    h.say(msg, { source: {} });
    h.say(msg, { origin: 'https://example.org' });
    for (const bad of [{ v: 2 }, { v: undefined }, { nonce: 'other' }, { nonce: undefined }]) h.say({ ...msg, ...bad });
  }
  h.say({ type: 'loupe.follow', mode: 'active' });
  await settle();
  assert.deepEqual(events, ['hosted']);
  assert.deepEqual(h.switches, []);
  assert.deepEqual(h.polls, []);
  assert.equal(h.posted.length, 2);
  h.say(next);
  await settle();
  assert.deepEqual(h.posted.map(p => p.data.nonce), ['n1', undefined, 'other', undefined]);
  assert.ok(h.posted.every(p => p.origin === HOST));
  for (const msg of commands) h.say(msg);
  assert.deepEqual(events, ['hosted', 'hosted']);
  assert.deepEqual(h.switches, []);
  assert.deepEqual(h.polls, []);
  for (const msg of commands) h.say({ ...msg, nonce: next.nonce });
  assert.deepEqual(events, ['hosted', 'hosted', 'takeover', { bg: '#fff' }]);
  assert.equal(h.shown, P);
  assert.equal(h.polls.length, 1);
  h.embed.stop();
});

await test('each hello tells the view whether the host supplies actions, only for literal true', async () => {
  const hosted = [];
  const h = harness('?embed=1', { deps: { onHosted: options => hosted.push(options) } });
  const offered = { ...hello, hostActions: true };
  assert.deepEqual(parseHostMessage(offered), offered);
  for (const hostActions of [false, 1, 'true', null, {}]) {
    assert.deepEqual(parseHostMessage({ ...hello, hostActions }), hello);
  }
  h.say(hello);
  h.say(offered);
  h.say({ ...hello, nonce: 'n2', hostActions: 'true' });
  assert.deepEqual(hosted, [{ hostActions: false }, { hostActions: true }, { hostActions: false }]);
  await settle();
  h.embed.stop();
});

await test('themes accept only literal colors in the six palette slots', () => {
  const theme = {
    bg: '#123', surface: '#1234', border: '#aAbBcC', fg: '#abcdef80',
    muted: 'rgba(10, 20, 30, .6)', accent: 'oklch(70% 0.15 240 / 90%)',
  };
  const msg = command('theme', { theme });
  assert.deepEqual(parseHostMessage({ ...msg, token: 'private' }), msg);
  for (const bg of ['rgb(1 2 3 / 50%)', 'hsl(120deg 50% 30%)', 'hsla(20, 80%, 50%, 1)', 'oklch(.5 .2 30)']) {
    const data = command('theme', { theme: { bg } });
    assert.deepEqual(parseHostMessage(data), data);
  }
  for (const bg of [null, 1, ['#fff'], 'red', '#12', '#12345', '#ffffff;', 'var(--bg)', 'url(x)',
    'rgb(1 2)', 'rgb(3,4 5)', 'rgb(1 2 3 /)', 'rgba(calc(1) 2 3)', 'hsl(blue 0% 0%)',
    'oklch(1 .2 3) url(x)', 'oklch(1 .2 3 / 1 / 1)', 'rgb(1 2 3); color: #fff']) {
    assert.equal(parseHostMessage(command('theme', { theme: { ...theme, bg } })), null, String(bg));
  }
  for (const bad of [null, [], new Map(), 'dark', { backgroundImage: 'url(x)' }]) {
    assert.equal(parseHostMessage(command('theme', { theme: bad })), null);
  }
});

await test('dock and host use the same actions and only a hosted capture sends a PNG', async () => {
  const actions = [];
  const capture = { target: P, dataUrl: 'data:image/png;base64,iVBORw0KGgo=', width: 120, height: 240 };
  const h = harness('?embed=1', { deps: {
    onAction(name) { actions.push(name); return { ...capture, nonce: 'other', token: 'private' }; },
  } });
  h.embed.action('capture');
  assert.deepEqual(actions, ['capture']);
  assert.deepEqual(h.posted, []);
  h.say(hello);
  await settle();
  const names = ['flag', 'inspect', 'capture', 'home', 'rotate', 'keyboard', 'takeover'];
  for (const action of [...names, 'other', 'constructor', ['capture'], null]) h.say(command('action', { action }));
  h.embed.action('capture');
  h.embed.action('other');
  h.embed.stop();
  h.embed.action('home');
  assert.deepEqual(actions, ['capture', ...names, 'capture']);
  const sent = { origin: HOST, data: command('captured', capture) };
  assert.deepEqual(h.posted.slice(2), [sent, sent]);
  for (const bad of [{ dataUrl: 'data:image/jpeg;base64,AAAA' }, { dataUrl: 'data:image/png;base64,' },
    { width: 0 }, { height: 1.5 }, { target: null }, { nonce: '' }]) {
    assert.equal(viewMessage('loupe.captured', { ...sent.data, ...bad }), null);
  }
});

await test('a capture after hello waits for ready and is dropped if the view stops', async () => {
  for (const stop of [true, false]) {
    let finish;
    const h = harness('?embed=1', { deps: {
      capabilities: () => new Promise((resolve) => { finish = resolve; }),
      onAction: () => ({ target: P, dataUrl: 'data:image/png;base64,iVBORw0KGgo=', width: 120, height: 240 }),
    } });
    h.say(hello);
    h.embed.action('capture');
    assert.deepEqual(h.posted, []);
    if (stop) h.embed.stop();
    finish([]);
    await settle();
    assert.deepEqual(h.posted.map((p) => p.data.type), stop ? [] : ['loupe.ready', 'loupe.state', 'loupe.captured']);
    h.embed.stop();
  }
});

await test('a nonce change closes the old handshake even if its nonce is reused', async () => {
  const finish = [];
  const h = harness('?embed=1', { deps: {
    capabilities: () => new Promise(resolve => finish.push(resolve)),
    onAction: () => ({ target: h.shown, dataUrl: 'data:image/png;base64,AAAA', width: 1, height: 1 }),
  } });
  h.say({ ...hello, nonce: 'initial', likelySource: true });
  finish[0]([]);
  await settle();
  assert.equal(h.embed.offersLikelySource(), true);
  h.posted.length = 0;

  for (const [nonce, target] of [['a', P], ['b', D], ['a', S]]) {
    h.say({ ...hello, nonce, likelySource: true });
    assert.equal(h.embed.offersLikelySource(), false);
    h.shown = target;
    h.embed.flagRaised(4, target);
    h.say(command('action', { nonce, action: 'capture' }));
    assert.deepEqual(h.posted, []);
  }
  finish[2](['stale']);
  await settle();
  assert.deepEqual(h.posted, []);
  finish[3](['current']);
  await settle();
  assert.equal(h.embed.offersLikelySource(), true);
  finish[1](['stale']);
  await settle();
  assert.deepEqual(h.posted.map(p => p.data.type), ['loupe.ready', 'loupe.state', 'loupe.captured']);
  assert.equal(h.posted[0].data.nonce, 'a');
  assert.ok(h.posted[0].data.capabilities.includes('current'));
  assert.equal(h.posted[1].data.target, S);
  assert.equal(h.posted[2].data.nonce, 'a');
  assert.equal(h.posted[2].data.target, S);
  h.embed.stop();
});

await test('host picks only listed targets and null resumes the paused follow', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P), row(D)] });
  h.say(hello);
  await h.answer(ans(P));
  const select = (target) => h.say(command('selectTarget', { target }));
  for (const bad of [undefined, '', 'missing', [D], 42]) select(bad);
  assert.equal(h.embed.view().paused, false);
  select(D);
  await settle();
  assert.equal(h.states().at(-1).paused, true);
  select(null);
  await settle();
  assert.equal(h.states().at(-1).paused, false);
  h.embed.noteRows([row(P)]);
  select(D);
  assert.deepEqual(h.switches.map((s) => s.id), [P, D, P]);
  h.embed.stop();
});

await test('state changes track the public target list and local controls only', async () => {
  const controls = { humanHeld: true, inspectActive: false, flagActive: true, token: 'private', target: 'other' };
  const h = harness('?embed=1', { deps: { extraState: () => controls } });
  const rows = [{ ...claimed(P), os: 'android', state: 'device', serial: 'private' }, { id: S }];
  h.embed.noteRows(rows);
  h.say(hello);
  await settle();
  assert.deepEqual(h.states()[0], {
    type: 'loupe.state', target: null, label: '', follow: null, paused: false, state: 'waiting', claim: null,
    targets: [{ id: P, name: `Label ${P}`, platform: 'android', state: 'device', claim: { agent: 'claude' } },
      { id: S, name: S, claim: null }],
    humanHeld: true, inspectActive: false, flagActive: true,
  });
  rows[0].claim.session = 'other';
  h.embed.noteRows(rows);
  h.embed.notify();
  assert.equal(h.states().length, 1);
  controls.inspectActive = true;
  h.embed.notify();
  assert.equal(h.states().at(-1).inspectActive, true);
  h.embed.noteRows(rows.slice(1));
  assert.equal(h.states().length, 3);
  assert.deepEqual(h.states().at(-1).targets, [{ id: S, name: S, claim: null }]);
  h.embed.stop();
});

await test('a top-level tab posts nothing and still follows', async () => {
  const h = harness('?embed=1&follow=active', { framed: false, rows: [row(P)] });
  h.say(hello, { source: h.win });
  await settle();
  await h.answer(ans(P));
  assert.equal(h.shown, P);
  assert.deepEqual(h.posted, []);
  h.embed.stop();
});

await test('a booting device opens no transport until it is ready, and then one', async () => {
  const h = harness('?embed=1&follow=active&peek=1', { rows: [row(P, { bootsOnOpen: true })] });
  h.say(hello);
  await settle();
  await h.answer(ans(P, { rev: 3, reason: 'boot', state: 'booting', readiness: 'waiting' }));
  assert.deepEqual(h.switches, []);
  assert.equal(h.states().at(-1).state, 'booting');
  assert.equal(h.views.at(-1).view, 'waiting');
  assert.match(h.polls.at(-1).path, /[?&]after=3(&|$)/);
  h.rows = [row(P)];
  await h.answer(ans(P, { rev: 4 }));
  assert.deepEqual(h.switches.map((s) => s.id), [P]);
  assert.equal(h.views.at(-1).view, 'target');
  h.embed.stop();
});

await test('a pick during a switch waits for it', async () => {
  const h = harness('?embed=1&follow=active', { slow: true, rows: [row(P), row(D)] });
  await settle();
  await h.answer(ans(P));
  h.embed.picked(D);
  await settle();
  assert.deepEqual(h.switches.map((s) => s.id), [P]);
  await h.switches[0].done();
  assert.deepEqual(h.switches.map((s) => s.id), [P, D]);
  assert.equal(h.views.at(-1).paused, true);
  h.embed.stop();
});

await test('the dwell runs on a timer, not on the next answer', async () => {
  const h = harness('?embed=1&follow=active', { rows: [claimed(P), claimed(S)] });
  await settle();
  await h.answer(ans(P));
  await h.advance(1000);
  await h.answer(ans(S, { rev: 2, since: '2026-12-29T10:06:30Z' }));
  await h.advance(1999);
  assert.equal(h.shown, P);
  await h.advance(1);
  assert.equal(h.shown, S);
  h.embed.stop();
});

await test('a pick pauses, and Resume goes back to the followed device', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P), row(D)] });
  await settle();
  await h.answer(ans(P));
  h.embed.picked(D);
  await settle();
  assert.equal(h.shown, D);
  assert.equal(h.views.at(-1).paused, true);
  h.embed.resume();
  await settle();
  assert.equal(h.shown, P);
  assert.equal(h.views.at(-1).paused, false);
  h.embed.stop();
});

await test('the claim on the shown device ending while a newer claim waits holds the view for 10 s', async () => {
  const newer = ans(S, { rev: 2, since: '2026-12-29T10:06:30Z' });
  // Opens P, then S is claimed at 1 s. next is what happens at 2 s.
  async function waiting(next) {
    const h = harness('?embed=1&follow=active', { rows: [claimed(P), row(S)] });
    await settle();
    await h.answer(ans(P));
    await h.advance(1000);
    h.rows = [claimed(P), claimed(S)];
    await h.answer(newer);
    await h.advance(1000);
    await next(h);
    return h;
  }
  async function switchesAt(h, at) {
    await h.advance(at - 1 - h.win.clock);
    assert.equal(h.shown, P, `before ${at}`);
    await h.advance(1);
    assert.equal(h.shown, S, `at ${at}`);
    h.embed.stop();
  }
  const again = { ...newer, rev: 3 };

  await switchesAt(await waiting(async (h) => { h.rows = [row(P), claimed(S)]; await h.answer(again); }), 12000);
  // Another session took P over, so the claim that was followed ended too.
  await switchesAt(await waiting(async (h) => { h.rows = [claimed(P, { session: 'other' }), claimed(S)]; await h.answer(again); }), 12000);
  // A later answer does not start the 10 s again.
  await switchesAt(await waiting(async (h) => {
    h.rows = [row(P), claimed(S)];
    await h.answer(again);
    await h.advance(3000);
    await h.answer({ ...newer, rev: 4 });
  }), 12000);
  // Still claimed: 3 s, however the time is written and however idle it is.
  await switchesAt(await waiting(async (h) => {
    h.rows = [claimed(P, { since: '2026-12-29T12:04:00+02:00', idleMs: 900 }), claimed(S)];
    await h.answer(again);
  }), 3000);
  // A list that could not be read shows nothing about the claim.
  await switchesAt(await waiting(async (h) => { h.rows = null; await h.answer(again); }), 3000);
});

await test('a list that failed while hidden is not read as the claim ending', async () => {
  const h = harness('?embed=1&follow=active', { rows: [claimed(P)] });
  await settle();
  await h.answer(ans(P));
  await h.advance(5000);
  h.hidden = true;
  h.embed.noteRows([row(P)]);
  h.rows = null;
  await h.answer(ans(S, { rev: 2, since: '2026-12-29T10:06:30Z' }));
  h.hidden = false;
  h.embed.wake();
  await settle();
  assert.equal(h.shown, S);
  h.embed.stop();
});

await test('a device lost during the switch to it leaves no stream, even if the next list fails', async () => {
  for (const failsNext of [false, true]) {
    const h = harness('?embed=1&follow=active', { slow: true, rows: [claimed(P)] });
    await settle();
    await h.answer(ans(P));
    h.rows = [];
    await h.answer(ans(null, { rev: 2 }));
    if (failsNext) { h.rows = null; await h.answer(ans(null, { rev: 3 })); }
    await h.switches[0].done();
    assert.equal(h.views.at(-1).view, 'waiting');
    assert.deepEqual(h.switches.map((s) => s.id), [P]);
    h.embed.stop();
  }
});

await test('a failed list after a mode change does not lose the shown device', async () => {
  const h = harness('?embed=1&follow=active', { rows: [claimed(P)] });
  h.say(hello);
  await settle();
  await h.answer(ans(P));
  h.say(command('follow', { mode: 'session:abc' }));
  await settle();
  h.rows = null;
  await h.answer(ans(null, { rev: 2, mode: 'session:abc' }));
  assert.deepEqual([h.views.at(-1).view, h.views.at(-1).target], ['target', P]);
  h.embed.stop();
});

await test('the host asking for the mode already followed leaves a pause alone', async () => {
  const h = harness('?embed=1&follow=active', { rows: [claimed(P), row(D)] });
  await settle();
  await h.answer(ans(P));
  h.embed.picked(D);
  await settle();
  // The VS Code webview sends the URL's mode once the view says it is ready,
  // which can be after the person has picked.
  h.say(hello);
  await settle();
  const polls = h.polls.length;
  h.say(command('follow', { mode: 'active' }));
  await settle();
  assert.equal(h.shown, D);
  assert.equal(h.views.at(-1).paused, true);
  assert.equal(h.states().at(-1).paused, true);
  assert.equal(h.polls.length, polls);
  h.embed.resume();
  await settle();
  assert.equal(h.shown, P);
  h.embed.stop();
});

await test('without a follow mode a pick only switches', async () => {
  const h = harness('?embed=1', { rows: [row(D)] });
  await settle();
  h.embed.picked(D);
  await settle();
  assert.equal(h.shown, D);
  assert.deepEqual(h.polls, []);
  assert.equal(h.views.at(-1).paused, false);
  h.embed.stop();
});

await test('the host turns following on with loupe.follow', async () => {
  const h = harness('?embed=1', { rows: [row(P)] });
  h.say(hello);
  await settle();
  h.say(command('follow', { mode: 'session:abc' }));
  await settle();
  assert.match(h.polls[0].path, /mode=session%3Aabc/);
  assert.doesNotMatch(h.polls[0].path, /after=/);
  h.embed.stop();
});

await test('an answer for the mode just left is dropped', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P), row(S)] });
  h.say(hello);
  await settle();
  const old = h.polls[0];
  h.say(command('follow', { mode: 'session:abc' }));
  await settle();
  old.resolve(ans(P));
  await settle();
  assert.equal(h.shown, null);
  await h.answer(ans(S, { mode: 'session:abc' }));
  assert.equal(h.shown, S);
  h.embed.stop();
});

await test('a server with no follow route opens the URL\'s running target', async () => {
  const h = harness('?embed=1&follow=active&target=x', { rows: [row(P)], startTarget: P });
  await settle();
  await h.fail(501);
  assert.equal(h.shown, P);
  assert.equal(h.views.at(-1).unsupported, true);
  // It keeps asking, slowly, so an updated server is picked up.
  assert.equal(h.polls.length, 1);
  await h.advance(30000);
  assert.equal(h.polls.length, 2);
  await h.answer(ans(P));
  assert.equal(h.views.at(-1).unsupported, false);
  h.embed.stop();
});

await test('a server with no follow route does not boot a stopped target', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P, { bootsOnOpen: true })], startTarget: P });
  await settle();
  await h.fail(501);
  assert.equal(h.shown, null);
  assert.equal(h.views.at(-1).view, 'waiting');
  h.embed.stop();
});

await test('failed polls back off, and an answer that repeats itself at once is not asked for in a loop', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P)] });
  await settle();
  await h.fail(500);
  await h.advance(999);
  assert.equal(h.polls.length, 1);
  await h.advance(1);
  assert.equal(h.polls.length, 2);
  await h.fail(500);
  await h.advance(1000);
  assert.equal(h.polls.length, 2);
  await h.advance(1000);
  assert.equal(h.polls.length, 3);
  await h.answer(ans(P));
  assert.equal(h.polls.length, 4);
  await h.answer(ans(P));
  assert.equal(h.polls.length, 4);
  await h.advance(1000);
  assert.equal(h.polls.length, 5);
  h.embed.stop();
});

await test('a view that cannot draw switches when it can', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P)], hidden: true });
  await settle();
  await h.answer(ans(P));
  assert.equal(h.shown, null);
  h.hidden = false;
  h.embed.wake();
  await settle();
  assert.equal(h.shown, P);
  h.embed.stop();
});

await test('a device that leaves the list shows waiting; one that is blocked shows why', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P)] });
  h.say(hello);
  await settle();
  await h.answer(ans(P));
  h.rows = [];
  await h.answer(ans(null, { rev: 2 }));
  assert.equal(h.views.at(-1).view, 'waiting');
  assert.equal(h.states().at(-1).state, 'waiting');
  h.rows = [row(D, { available: false, reason: 'needs a cable' })];
  await h.answer(ans(D, { rev: 3, readiness: 'blocked' }));
  assert.deepEqual([h.views.at(-1).view, h.views.at(-1).target], ['blocked', D]);
  assert.equal(h.states().at(-1).state, 'blocked');
  assert.equal(h.switches.length, 1);
  h.embed.stop();
});

await test('stop ends polling, timers and listening', async () => {
  const h = harness('?embed=1&follow=active', { rows: [row(P)] });
  h.say(hello);
  await settle();
  h.embed.stop();
  const n = h.posted.length;
  await h.answer(ans(P));
  h.say(hello);
  await h.advance(60000);
  assert.equal(h.shown, null);
  assert.equal(h.posted.length, n);
  assert.equal(h.polls.length, 1);
  assert.equal(h.timers.size, 0);
});

// ---------------------------------------------------------------------------
// What the page shows
// ---------------------------------------------------------------------------
await test('the page states', () => {
  assert.equal(tooNarrow(239.9), true);
  assert.equal(tooNarrow(240), false);
  assert.equal(viewState({ view: 'target' }, { rows: [] }), null);
  assert.equal(viewState({ view: 'target' }, { rows: [], narrow: true }).title, 'Widen the panel');
  const waiting = viewState({ view: 'waiting' }, { rows: [row(P), row(D, { available: false, reason: 'offline' })] });
  assert.equal(waiting.title, 'Waiting for an agent to claim or boot a device');
  assert.deepEqual(waiting.actions.map((a) => [a.target, a.label]), [[P, `Label ${P}`]]);
  const blocked = viewState({ view: 'blocked', target: D }, { rows: [row(D, { reason: 'needs a cable' })] });
  assert.equal(blocked.body, 'needs a cable');
  assert.match(viewState({ view: 'blocked', target: D }, { rows: [row(D, { handsOff: true })] }).body, /hands off/i);
});

await test('a device on its way is the title, not one of the choices', () => {
  const s = viewState({ view: 'waiting', booting: D }, { rows: [row(P), row(D)] });
  assert.equal(s.title, `Label ${D} is starting`);
  assert.deepEqual(s.actions.map((a) => a.target), [P]);
  assert.equal(viewState({ view: 'waiting', booting: D }, { rows: [] }).title, `${D} is starting`);
});

await test('an empty list names both platforms, and says whether following still works', () => {
  const s = viewState({ view: 'waiting' }, { rows: [] });
  assert.equal(s.title, 'No devices yet');
  assert.match(s.body, /iOS simulator.*Android emulator.*opens here by itself/);
  assert.match(viewState({ view: 'waiting', unsupported: true }, { rows: [] }).body, /can\u2019t follow/);
  assert.match(viewState({ view: 'waiting' }, { rows: [], listed: false }).title, /^Waiting/);
});

await test('a guest is offered no devices', () => {
  assert.deepEqual(viewState({ view: 'waiting' }, { rows: [row(P)], pick: false }).actions, []);
});

// ---------------------------------------------------------------------------
// One transport (trap 41): the real panes and pane behind a follow switch
// ---------------------------------------------------------------------------
function realPanes(hooks) {
  const conns = [];
  const noop = () => {};
  const mount = () => new Proxy({}, { get: (_, k) => (k === 'then' ? undefined : k === 'hasControl' ? () => false : k === 'headers' ? () => ({}) : noop) });
  const modules = {};
  for (const n of ['touches', 'cursor', 'overlays', 'control', 'inspect', 'eventlog', 'record', 'flag']) modules[n] = mount;
  const create = (targetId, id) => {
    const m = {};
    for (const k of ['fps', 'dec', 'rtt', 'jit', 'q', 'drop', 'buf', 'trans', 'shed', 'rate']) m[k] = new FakeElement('span');
    const canvas = new FakeElement('canvas');
    canvas.getContext = () => ({ drawImage() {} });
    return createPane({
      id, targetId,
      els: { canvas, root: new FakeElement('div'), overlay: new FakeElement('div'), m },
      lib: {
        // Each handshake waits for the test to open or refuse it.
        connectTransport: (opts) => new Promise((resolve, reject) => {
          const conn = { name: 'websocket', open: true, closed: false, send: noop, sendFrameAck: noop, close() { this.open = false; this.closed = true; } };
          conns.push({
            target: opts.target, conn, opened: false, onControl: opts.onControl, onFrame: opts.onFrame,
            async open() { this.opened = true; resolve(conn); await settle(); },
            async refuse() { reject(new Error('refused')); await settle(); },
            async init() {
              const body = new TextEncoder().encode(JSON.stringify({ codec: 'avc1.42E01F', codedWidth: 1080, codedHeight: 2400, control: true }));
              opts.onControl(new Uint8Array([0x01, ...body]));
              await settle();
            },
          });
        }),
        ArrivalJitter, JitterBuffer, createRotator, closedExhausted, MSG_ROTATE, secondRtt,
        mountOverlay: () => ({ show: noop, hide: noop, state: () => null }),
        reconnectingState: states.reconnectingState, shutDownState: states.shutDownState,
        connectingState: states.connectingState, afterClose: states.afterClose, afterResume: states.afterResume,
        endedFromClose: states.endedFromClose, previewFailedState: states.previewFailedState,
        turnPoint, unturnPoint, unturnVector,
      },
      modules,
      moduleDeps: { doc: fakeDocument, fetch: () => Promise.reject(new Error('no fetch')), toast: new FakeElement('div'), inspectSheet: new FakeElement('div'), pillRec: new FakeElement('span'), postInput: noop, takeOver: noop, storage: null, onInspectToggle: noop, logIsOpen: () => false },
      createDecoder: () => ({ state: 'unconfigured', decodeQueueSize: 0, configure: noop, decode: noop, close: noop }),
      raf: () => 1, cancelRaf: noop, now: () => 0,
      setTimeout: (fn, ms) => (ms > 0 ? 0 : setTimeout(fn, 0)), clearTimeout: (t) => clearTimeout(t),
      preferWebTransport: false, report: noop, onStatus: noop, onShape: noop, onControlMessage: noop,
      hidden: () => false,
      ...hooks,
    });
  };
  const panes = createPanes({ create, destroy: noop, max: 4 });
  panes.open(null);
  return { panes, conns, openConns: () => conns.filter((c) => c.opened && !c.conn.closed) };
}

await test('a switch during a switch leaves one transport open', async () => {
  let switcher;
  const settled = (p) => switcher.settled(p.targetId);
  const { panes, conns, openConns } = realPanes({ onInit: settled, onClosed: settled, onConnectFailed: settled });
  const w = fakeWindow('?embed=1&follow=active');
  switcher = createSwitcher({ go: (id) => { panes.pick(id); }, setTimeout: w.win.setTimeout, clearTimeout: w.win.clearTimeout });
  const polls = [];
  const e = mount(w.win, {
    getJSON: () => new Promise((resolve) => polls.push(resolve)),
    currentTarget: () => panes.focused().targetId,
    switchTarget: (id) => switcher.to(id),
    capabilities: async () => [],
    targets: async () => [row(P), row(S), row(D)],
    now: () => w.win.clock,
  });
  await settle();
  polls[0](ans(P));
  await settle();
  assert.deepEqual(conns.map((c) => c.target), [P]);
  // Two picks and a newer claim land while P's handshake is still open.
  e.picked(D);
  e.picked(S);
  polls.at(-1)(ans(D, { rev: 2, since: '2026-12-29T11:00:00Z' }));
  await settle();
  assert.equal(conns.length, 1, 'no second handshake beside the first');
  await conns[0].open();
  await conns[0].init();
  assert.deepEqual(conns.map((c) => c.target), [P, S]);
  await conns[1].open();
  await conns[1].init();
  assert.deepEqual(openConns().map((c) => c.target), [S]);
  assert.equal(panes.focused().targetId, S);
  e.stop();
});

await test('a switch that never connects does not hold up the next one', async () => {
  let switcher;
  const settled = (p) => switcher.settled(p.targetId);
  const { panes, conns, openConns } = realPanes({ onInit: settled, onClosed: settled, onConnectFailed: settled });
  const w = fakeWindow('');
  switcher = createSwitcher({ go: (id) => { panes.pick(id); }, setTimeout: w.win.setTimeout, clearTimeout: w.win.clearTimeout });
  let done = 0;
  switcher.to(P).then(() => done++);
  await settle();
  await conns[0].refuse();
  assert.equal(done, 1);
  switcher.to(S).then(() => done++);
  await settle();
  await w.advance(10000);
  assert.equal(done, 2, 'a handshake that hangs gives up its turn');
  // Its replacement still ends with one transport: the pane's generation drops the late one.
  switcher.to(D).then(() => done++);
  await settle();
  await conns[1].open();
  await conns.at(-1).open();
  await conns.at(-1).init();
  assert.equal(done, 3);
  assert.deepEqual(openConns().map((c) => c.target), [D]);
});

await test('a switch to where the view already is finishes at once', async () => {
  const switcher = createSwitcher({ go: () => true, setTimeout: () => assert.fail('waited'), clearTimeout: () => {} });
  await switcher.to(P);
});

// ---- What the page's own modules hand the bridge ----
const { mount: mountDock } = await import('./embed-dock.js');
const { mount: mountFlag, annotateFlag } = await import('./flag.js');
const answered = (status, body) => ({ ok: status < 300, status, json: async () => body, text: async () => JSON.stringify(body), headers: { get: () => null } });

async function tapSource(openSource) {
  const layer = document.createElement('div'), card = document.createElement('div');
  const node = { class: 'View', composable: 'Row', source: 'List.kt:12', bounds: [0, 0, 100, 100], center: [50, 50], children: [] };
  const rect = { left: 0, top: 0, width: 100, height: 100 };
  const m = mountInspect(layer, {
    targetId: () => P, screenRect: () => rect, card, openSource,
    fetchImpl: async () => answered(200, { width: 100, height: 100, nodes: [node] }),
  });
  m.run();
  await tick(2);
  layer.dispatch('click', { clientX: 50, clientY: 50 });
  assert.ok(card.textContent.includes('List.kt:12'));
  return { node, link: card.querySelector('.inspectSource') };
}

await test('the inspected source opens in the editor, and is plain text without one', async () => {
  const opened = [];
  const { node, link } = await tapSource((n) => opened.push(n.source));
  link.dispatch('click');
  assert.deepEqual(opened, [node.source]);
  assert.equal((await tapSource(null)).link, null);
});

await test('likelyQuery gives an input its identifier alone', () => {
  const all = { id: 'porch.name', text: 'Porch name', desc: 'The porch', parentId: 'form' };
  const alone = { ...all, text: '', desc: '' };
  const node = (more) => ({ id: all.id, text: all.text, desc: all.desc, ...more });
  // An input's words can be what was typed, with or without a value or a
  // password flag: a physical iPhone's tree reports neither.
  for (const cls of ['TextField', 'TextArea', 'SecureTextField', 'SearchField', 'ComboBox', 'EditText',
    'TextInputEditText', 'AutoCompleteTextView', 'AppCompatAutoCompleteTextView', 'SearchView$SearchAutoComplete']) {
    for (const ios of [false, true]) {
      assert.deepEqual(likelyQuery(node({ class: cls }), 'form', ios), alone, cls);
      assert.deepEqual(likelyQuery(node({ class: cls, value: 'typed' }), 'form', ios), alone, cls);
      assert.equal(likelyQuery({ class: cls, text: 'typed', desc: 'typed' }, 'form', ios), null, cls);
    }
  }
  // TextView is an input on iOS and a label, Compose's text among them, on Android.
  assert.deepEqual(likelyQuery(node({ class: 'TextView' }), 'form', true), alone);
  assert.deepEqual(likelyQuery(node({ class: 'TextView' }), 'form', false), all);
  assert.deepEqual(likelyQuery(node({ class: 'View', composable: 'Text' }), 'form', false), all);
  assert.deepEqual(likelyQuery(node({ class: 'View', password: true }), 'form'), alone);
  assert.deepEqual(likelyQuery(node({ class: 'Other', value: all.text }), 'form'), { ...all, text: '' });
  assert.equal(likelyQuery({ class: 'View' }, 'form'), null);
});

await test('likelyQuery drops what the message to the host would not carry', () => {
  for (const bad of ['two\nlines', 'a\ttab', 'x'.repeat(513), 7]) {
    assert.equal(likelyQuery({ text: bad, desc: bad, id: bad }, 'form'), null);
    assert.deepEqual(likelyQuery({ id: 'save', text: bad, desc: bad }, bad), { id: 'save', text: '', desc: '', parentId: '' });
  }
  const long = 'x'.repeat(512);
  assert.deepEqual(likelyQuery({ text: long }, ''), { id: '', text: long, desc: '', parentId: '' });
});

// clickInspector(root, y) mounts the inspector over the tree and clicks the
// screen at height y.
async function clickInspector(root, y, offered = true, target = P) {
  const layer = document.createElement('div'), card = document.createElement('div');
  const asked = [];
  const rect = { left: 0, top: 0, width: 100, height: 100 };
  const m = mountInspect(layer, {
    targetId: () => target, screenRect: () => rect, card, openSource: () => {},
    likelySource: { offered: () => offered, find: (q) => asked.push(q) },
    fetchImpl: async () => answered(200, { width: 100, height: 100, nodes: [root] }),
  });
  m.run();
  await tick(2);
  layer.dispatch('click', { clientX: 50, clientY: y });
  return { card, asked, button: card.querySelector('.inspectLikely') };
}

async function tapLikely(node, offered, { target = P, rootClass = 'View' } = {}) {
  const box = { bounds: [0, 0, 100, 100], center: [50, 50], children: [] };
  const tree = { ...box, class: rootClass, id: 'profile.form', children: [{ ...box, class: 'Other', children: [{ ...box, class: 'Button', ...node }] }] };
  return clickInspector(tree, 50, offered, target);
}

// What a click on the StaticText inside wrap -> Other sends, or null for no button.
async function sentFrom(wrap, leaf, rootClass) {
  const node = (cls, height, more) => ({ class: cls, bounds: [0, 0, 100, height], center: [50, height / 2], children: [], ...more });
  const inner = node('Other', 30, { children: [node('StaticText', 20, leaf)] });
  const sibling = node('StaticText', 20, { bounds: [0, 60, 100, 80], center: [50, 70], text: 'Save' });
  const tree = node(rootClass, 100, { id: 'profile.form', children: [node(wrap.class, 40, { ...wrap, children: [inner] }), sibling] });
  const send = async (y) => {
    const { asked, button } = await clickInspector(tree, y);
    if (!button) return null;
    button.dispatch('click');
    return asked[0];
  };
  return { child: await send(10), sibling: await send(70) };
}

await test('the inspector sends identifiers alone for a node inside an input or password node', async () => {
  const echo = { id: 'field.echo', text: 'hunter2', desc: 'hunter2' };
  const save = { id: '', text: 'Save', desc: '', parentId: 'profile.form' };
  for (const [wrap, rootClass] of [
    [{ class: 'SecureTextField', id: 'profile.secret' }, 'Application'],
    [{ class: 'TextField', id: 'profile.name' }, 'Application'],
    [{ class: 'TextView', id: 'profile.notes' }, 'Application'],
    [{ class: 'EditText', id: 'profile.name' }, 'FrameLayout'],
    [{ class: 'Other', id: 'profile.pin', password: true }, 'FrameLayout'],
  ]) {
    const { child, sibling } = await sentFrom(wrap, echo, rootClass);
    assert.deepEqual(child, { id: 'field.echo', text: '', desc: '', parentId: wrap.id }, wrap.class);
    assert.deepEqual(sibling, save, `${wrap.class}: a sibling of the input keeps its text`);
    assert.equal((await sentFrom(wrap, { text: 'hunter2' }, rootClass)).child, null, `${wrap.class}: no identifier, no button`);
  }
  // On Android a TextView is a label, and so is what it holds.
  const { child } = await sentFrom({ class: 'TextView', id: 'profile.title' }, echo, 'FrameLayout');
  assert.deepEqual(child, { ...echo, parentId: 'profile.title' });
});

await test('a node with no source offers a likely-source search, only to a host that has one', async () => {
  const { card, asked, button } = await tapLikely({ text: 'Save' }, true);
  assert.ok(card.textContent.includes('likely source'));
  assert.deepEqual(asked, [], 'nothing is sent before the person asks');
  button.dispatch('click');
  assert.deepEqual(asked, [{ id: '', text: 'Save', desc: '', parentId: 'profile.form' }]);
  assert.equal((await tapLikely({ text: 'Save' }, false)).button, null);
  assert.equal((await tapLikely({ composable: 'Row', source: 'List.kt:12' }, true)).button, null, 'an exact source needs no guess');
  assert.equal((await tapLikely({}, true)).button, null, 'nothing to search for');
  for (const text of ['two\nlines', 'x'.repeat(513)]) {
    assert.equal((await tapLikely({ text }, true)).button, null, 'the host would drop it');
  }
});

await test('the inspector treats a TextView as an input on an iOS target only', async () => {
  const node = { class: 'TextView', text: 'Dear diary' };
  for (const where of [{ rootClass: 'Application' }, { target: 'ios:phone', rootClass: '' }, { target: 'mini/ios:phone', rootClass: '' }]) {
    assert.equal((await tapLikely(node, true, where)).button, null, JSON.stringify(where));
  }
  assert.ok((await tapLikely(node, true, { rootClass: 'FrameLayout' })).button);
});

await test('a likely-source message reaches only a host that offered the search', async () => {
  for (const offers of [true, false]) {
    const w = fakeWindow('?embed=1');
    const view = mount(w.win, { getJSON: async () => ({}), currentTarget: () => P, switchTarget: async () => {}, capabilities: async () => [], targets: async () => [] });
    assert.equal(view.offersLikelySource(), false, 'before a hello');
    w.say({ type: 'loupe.hello', v: 1, nonce: 'n', ...(offers && { likelySource: true }) });
    await settle();
    assert.equal(view.offersLikelySource(), offers);
    view.likelySource({ id: '', text: 'Save', desc: '', parentId: '' });
    const sent = w.posted.map((p) => p.data).filter((msg) => msg.type === 'loupe.likelySource');
    assert.deepEqual(sent, offers ? [{ type: 'loupe.likelySource', id: '', text: 'Save', desc: '', parentId: '' }] : []);
    view.stop();
  }
});

const flagHello = { ...hello, hostFlag: true };
const flagPNG = {
  dataUrl: 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAPAAAAB4AQAAAADkzUKKAAAAGklEQVR4nO3BMQEAAADCoPVPbQsvoAAAAOBnDogAARwZszIAAAAASUVORK5CYII=',
  width: 240, height: 120,
  box: { x: 60, y: 30, w: 120, h: 60 },
};
const flagged = h => h.posted.filter(p => p.data.type === 'loupe.flagCaptured');

const flagAction = command('action', { action: 'flag' });

function flagHarness(deps = {}) {
  const h = harness('?embed=1', { deps: {
    onAction(name, capture) { assert.equal(name, 'flag'); h.captures.push(capture); },
    captureFlag: () => flagPNG,
    toast: message => h.toasts.push(message),
    ...deps,
  } });
  h.captures = [];
  h.toasts = [];
  h.shown = P;
  h.begin = () => { h.say(flagAction); return h.captures.at(-1); };
  return h;
}

await test('only a verified host flag command with a boolean opt-in gets a capture callback', async () => {
  const h = flagHarness();
  assert.deepEqual(parseHostMessage(flagHello), flagHello);
  h.say(flagHello, { source: {} });
  h.say(flagHello, { origin: 'null' });
  h.say(flagAction);
  assert.deepEqual(h.captures, []);
  for (const hostFlag of [undefined, false, 'true', 1, {}, null]) {
    assert.deepEqual(parseHostMessage({ ...hello, hostFlag }), hello);
    h.say({ ...hello, hostActions: true, hostFlag });
    h.say(flagHello, { origin: 'https://example.org' });
    assert.equal(h.begin(), null);
  }
  h.say(flagHello);
  const before = h.captures.length;
  h.say(flagAction, { source: {} });
  h.say(flagAction, { origin: 'https://example.org' });
  h.say({ ...flagAction, nonce: 'wrong' });
  h.say({ ...flagAction, v: 2 });
  assert.equal(h.captures.length, before);
  assert.equal(typeof h.begin(), 'function');
  h.say(hello);
  assert.equal(h.begin(), null);
  await settle();
  h.embed.stop();
});

await test('a host Flag drag captures the turned picture and only intersecting device nodes', async () => {
  const layer = new FakeElement('div');
  layer._rect = { left: 0, top: 0, width: 480, height: 240 };
  const pane = {
    info: {}, targetId: P, open: true, hasPicture: true, contentTurn: 1,
    els: { canvas: { width: 120, height: 240 } }, mods: {},
  };
  const ops = [];
  const ctx = {
    save() {}, translate() {}, rotate(q) { ops.push(q); },
    drawImage(src) { ops.push(src); }, restore() { ops.push('restore'); },
    fillRect() { ops.push(this.fillStyle); },
  };
  const doc = {
    ...fakeDocument, body: new FakeElement('body'),
    createElement: tag => tag === 'canvas' ? {
      getContext: () => ctx, toDataURL() { ops.push('encode'); return flagPNG.dataUrl; },
    } : new FakeElement(tag),
  };
  const dock = mountDock(doc, { focused: () => pane, action: name => h.embed.action(name), report() {} });
  const toasts = [];
  const h = harness('?embed=1', { deps: {
    toast: message => toasts.push(message), onAction: dock.run, extraState: () => ({ flagActive: pane.mods.flag.on() }),
    captureFlag: region => annotateFlag(dock.flagPicture(), region),
  } });
  h.shown = P;
  h.embed.noteRows([row(P)]);
  pane.mods.flag = mountFlag(layer, {
    doc, targetId: () => P, pictureRect: () => layer._rect,
    fetch: async () => answered(200, {}), storage: null,
    onToggle: () => h.embed.notify(),
  });
  const drag = () => {
    layer.dispatch('pointerdown', { pointerId: 1, clientX: 120, clientY: 60 });
    layer.dispatch('pointermove', { pointerId: 1, clientX: 360, clientY: 180 });
    layer.dispatch('pointerup', { pointerId: 1, clientX: 360, clientY: 180 });
  };
  for (const hostFlag of [false, undefined]) {
    h.say({ ...hello, hostFlag });
    await settle();
    h.say(command('action', { action: 'flag' }));
    drag();
    assert.equal(doc.body.querySelector('.flagPanel').hidden, false);
    assert.equal(pane.mods.flag.on(), true);
    assert.deepEqual(h.polls, []);
    pane.mods.flag.off();
  }
  h.say(flagHello);
  await settle();
  for (const open of [
    () => pane.mods.flag.toggle(), // keyboard shortcut
    () => pane.mods.flag.run(), // More menu
    () => doc.body.querySelector('[aria-label="Flag for an agent"]').dispatch('click'),
  ]) {
    open();
    drag();
    assert.equal(doc.body.querySelector('.flagPanel').hidden, false);
    assert.equal(pane.mods.flag.on(), true);
    assert.deepEqual(h.polls, []);
    assert.deepEqual(ops, []);
    pane.mods.flag.off();
  }
  h.say(flagAction);
  assert.equal(h.states().at(-1).flagActive, true);
  assert.equal(doc.body.querySelector('.flagPanel').hidden, true);
  drag();
  assert.equal(h.states().at(-1).flagActive, false);
  assert.deepEqual(ops, [Math.PI / 2, pane.els.canvas, 'restore', ...Array(4).fill('#ff2d2d'), 'encode']);
  assert.deepEqual(flagged(h), []);
  assert.equal(h.polls[0].path, '/api/ui?target=avd%3APixel_10');
  // At device scale the box runs from (300,150) to (900,450).
  const label = { text: 'Save', id: 'save', desc: 'button', source: 'Save.kt:42' };
  const extra = Array.from({ length: 14 }, (_, i) => ({ text: String(i) }));
  await h.answer({ target: P, width: 1200, height: 600, nodes: [
    { text: 'outside', bounds: [60, 30, 180, 90] },
    { text: 'edge', bounds: [900, 150, 920, 450] },
    { text: 'secret', password: true, bounds: [300, 200, 500, 400] },
    { bounds: [0, 0, 1200, 600], children: [
      { ...label, token: 'private', bounds: [290, 140, 301, 151] },
      ...extra.map(node => ({ ...node, bounds: [400, 200, 450, 250] })),
    ] },
  ] });
  assert.deepEqual(flagged(h), [{ origin: HOST, data: command('flagCaptured', {
    ...flagPNG, target: P, targetName: row(P).label, nodes: [label, ...extra.slice(0, 11)],
  }) }]);
  assert.equal(h.timers.size, 0);
  pane.hasPicture = false;
  h.say(flagAction);
  drag();
  assert.match(toasts[0], /capture/i);
  assert.equal(h.polls.length, 1, 'the previous target’s canvas cannot be captured');
  assert.equal(flagged(h).length, 1);
  h.embed.stop();
});

await test('flag nodes protect inputs and descendants and skip entire password subtrees', async () => {
  const bounds = [80, 40, 120, 80];
  const words = { bounds, text: 'typed', desc: 'private' };
  for (const [target, root, ios] of [[P, 'View', false], [S, 'Application', true], ['peer/ios:phone', '', true]]) {
    const h = flagHarness();
    h.shown = target;
    h.say(flagHello);
    h.begin()();
    await h.answer({ target, width: 240, height: 120, nodes: [{ class: root, children: [
      { ...words, id: 'password', password: true, children: [{ ...words, id: 'secret' }] },
      { ...words, id: 'input', class: 'EditText', children: [
        { children: [{ ...words, id: 'child' }, words] },
      ] },
      { ...words, id: 'field', class: 'TextView', children: [{ ...words, source: 'Form.swift:2' }] },
      { ...words, value: 'typed', desc: 'label' },
    ] }] });
    const labels = ios ? [] : [
      { id: 'field', text: 'typed', desc: 'private' },
      { source: 'Form.swift:2', text: 'typed', desc: 'private' },
    ];
    assert.deepEqual(flagged(h)[0].data.nodes, [
      ...labels, { desc: 'label' }, { id: 'input' }, { id: 'child' },
      ...(ios ? [{ id: 'field' }, { source: 'Form.swift:2' }] : []),
    ], target);
    h.embed.stop();
  }
});

await test('a labelled control inside twelve id-only wrappers survives the flag node limit', async () => {
  const h = flagHarness();
  h.say(flagHello);
  h.begin()();
  const bounds = [80, 40, 120, 80];
  let node = { bounds, desc: 'Save' };
  for (let i = 0; i < 12; i++) node = { bounds, id: 'wrapper' + i, children: [node] };
  await h.answer({ target: P, width: 240, height: 120, nodes: [node] });
  const nodes = flagged(h)[0].data.nodes;
  assert.equal(nodes.length, 12);
  assert.deepEqual(nodes[0], { desc: 'Save' });
  h.embed.stop();
});

await test('a pending flag survives a same-target transport change but not a round trip to another target', async () => {
  const { panes, conns } = realPanes({});
  panes.pick(P);
  await settle();
  const pane = panes.focused();
  conns[0].conn.name = 'webtransport';
  await conns[0].open();
  await conns[0].init();
  const h = flagHarness({ currentTarget: () => pane.targetId, targetEpoch: () => pane.targetEpoch });
  h.say(flagHello);
  h.begin()();
  const generation = pane.generation;
  conns[0].onControl(new Uint8Array([MSG_ROTATE]));
  await conns[1].open();
  await conns[1].init();
  conns[1].onFrame({ key: true, ptsMicros: 5000, payload: new Uint8Array([0, 0, 0, 1, 0x65]) });
  assert.notEqual(pane.generation, generation);
  await h.answer(null);
  assert.equal(flagged(h).length, 1);
  h.begin()();
  pane.switchTarget(S);
  pane.switchTarget(P);
  await h.answer(null);
  assert.equal(flagged(h).length, 1);
  h.embed.stop();
});

await test('a slow or failed UI read delivers the PNG once with no nodes', async () => {
  const h = flagHarness();
  h.say(flagHello);
  h.begin()();
  await h.advance(1499);
  assert.deepEqual(flagged(h), []);
  await h.advance(1);
  assert.equal(h.polls[0].signal.aborted, true);
  assert.deepEqual(flagged(h).map(p => p.data.nodes), [[]]);
  await h.answer({ target: P, width: 240, height: 120, nodes: [{ text: 'late', bounds: [0, 0, 240, 120] }] });
  h.begin()();
  await h.fail(503);
  h.begin()();
  await h.answer({ target: S, width: 240, height: 120, nodes: [{ text: 'wrong', bounds: [0, 0, 240, 120] }] });
  assert.deepEqual(flagged(h).map(p => p.data.nodes), [[], [], []]);
  h.embed.stop();
});

await test('a flag cannot cross a handshake, opt-out, target switch or stop', async () => {
  for (const change of [
    h => { h.say({ ...flagHello, nonce: 'new' }); h.say(flagHello); },
    h => { h.say(hello); h.say(flagHello); },
    h => { h.shown = S; },
    h => { h.embed.picked(S); h.embed.picked(P); },
    h => h.embed.stop(),
  ]) {
    const h = flagHarness();
    h.say(flagHello);
    await settle();
    const finish = h.begin();
    finish();
    change(h);
    await h.answer(null);
    await finish();
    assert.equal(h.polls.length, 1);
    assert.deepEqual(flagged(h), []);
    h.embed.stop();
  }
});

await test('flag captures wait for ready and reject missing pictures, malformed PNGs and out-of-bounds boxes', async () => {
  let ready, picture = null;
  const h = flagHarness({
    captureFlag: () => { if (picture instanceof Error) throw picture; return picture; },
    capabilities: () => new Promise(resolve => { ready = resolve; }),
  });
  h.say(flagHello);
  for (picture of [null, new Error('canvas'), { ...flagPNG, dataUrl: 'data:,' },
    { ...flagPNG, dataUrl: 'data:image/png;base64,AAAA' }, { ...flagPNG, dataUrl: 'data:image/png;base64,iVBORw0KGgo=' }]) {
    await h.begin()();
    assert.match(h.toasts.shift(), /capture/i);
    assert.deepEqual(flagged(h), []);
  }
  assert.deepEqual(h.polls, []);
  picture = flagPNG;
  h.begin()();
  await h.answer(null);
  assert.deepEqual(h.posted, []);
  ready([]);
  await settle();
  assert.deepEqual(h.posted.map(p => p.data.type), ['loupe.ready', 'loupe.state', 'loupe.flagCaptured']);
  const data = flagged(h)[0].data;
  for (const bad of [{ dataUrl: 'data:,' }, { width: 0 }, { box: null }, ...[
    { x: -1 }, { y: 0.1 }, { w: 0 }, { h: 100 }, { x: 130 },
  ].map(box => ({ box: { ...data.box, ...box } }))]) {
    assert.equal(viewMessage(data.type, { ...data, ...bad }), null);
  }
  h.embed.stop();
});

await test('a filed flag is reported for the target it was filed on, even if the sheet closed first', async () => {
  for (const close of [false, true]) {
    const layer = new FakeElement('div'), host = new FakeElement('div'), toast = new FakeElement('div');
    let target = P, answer;
    const raised = [];
    const flag = mountFlag(layer, {
      doc: fakeDocument, host, toast, report() {},
      targetId: () => target,
      pictureRect: () => ({ left: 0, top: 0, width: 100, height: 100 }),
      onFlagRaised: (id, on) => raised.push([id, on]),
      fetch: async (url, init) => init.method === 'POST' ? new Promise((r) => { answer = r; })
        : answered(200, url.startsWith('/api/flags/listeners') ? { pick: { agent: 'a', session: 's' }, listeners: [{ agent: 'a', session: 's' }], active: [] } : {}),
    });
    flag.run();
    await tick(4);
    host.querySelector('.flagSend').dispatch('click');
    await tick(2);
    if (close) flag.run();
    target = S;
    answer(answered(201, { id: 7 }));
    await tick(4);
    assert.deepEqual(raised, [[7, P]]);
  }
});

await test('app.js never sizes a window from an embedded view', () => {
  const app = readFileSync(new URL('./app.js', import.meta.url), 'utf8');
  const calls = app.split('\n').flatMap((l, i, all) => (l.includes('peek.sizeTo(') ? [all.slice(Math.max(0, i - 3), i).join('\n')] : []));
  assert.equal(calls.length, 1);
  assert.match(calls[0], /if \(peek\.active && !embedded &&/);
});

await test('t3.device.* v1 handshake replies with strict v:1 + nonce on every message and maps openSource to openFile', async () => {
  const posted = [];
  let listener;
  const parent = { postMessage(msg, origin) { posted.push({ msg, origin }); } };
  const win = {
    location: { search: '?embed=1&follow=active' },
    parent,
    addEventListener(type, fn) { if (type === 'message') listener = fn; },
    removeEventListener() {},
    setTimeout,
    clearTimeout,
  };
  let themed = null;
  let hosted = null;
  let selected = null;
  let followMode = 'active';
  const bridge = mountBridge(win, {
    mountFollow(_w, { notify }) {
      return {
        following: () => true,
        view: () => ({ view: 'target', target: 'sim:1' }),
        snapshot: () => ({ view: 'target', target: 'sim:1', label: 'iPhone 17', mode: followMode, paused: false, claim: null, targets: [{ id: 'sim:1', label: 'iPhone 17', os: 'ios', state: 'booted' }], booting: false }),
        setMode(m) { followMode = m; notify(); },
        selectTarget(id) { selected = id; },
        picked() {}, resume() {}, wake() {}, noteRows() {}, stop() {},
      };
    },
    capabilities: async () => ['follow'],
    currentTarget: () => 'sim:1',
    targetEpoch: () => 1,
    onHosted(h) { hosted = h; },
    onTheme(t) { themed = t; },
    onAction(name) {
      if (name === 'capture') return { target: 'sim:1', dataUrl: 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB', width: 1, height: 1 };
    },
    extraState: () => ({ humanHeld: false, inspectActive: false, flagActive: false }),
  });

  listener({ source: parent, origin: 't3code://app', data: { type: 't3.device.hello', v: 1, nonce: 'n-t3', hostActions: true, hostFlag: true } });
  await new Promise((r) => setTimeout(r, 10));

  assert.deepEqual(hosted, { hostActions: true });
  const ready = posted.find((p) => p.msg.type === 't3.device.ready');
  assert.ok(ready, 'expected t3.device.ready');
  assert.equal(ready.msg.v, 1);
  assert.equal(ready.msg.nonce, 'n-t3');
  assert.ok(ready.msg.capabilities.includes('hostFlag'));

  const state = posted.find((p) => p.msg.type === 't3.device.state');
  assert.ok(state, 'expected t3.device.state');
  assert.equal(state.msg.v, 1);
  assert.equal(state.msg.nonce, 'n-t3');

  // Cross-prefix message must be ignored once t3.device.* is negotiated
  listener({ source: parent, origin: 't3code://app', data: { type: 'loupe.selectTarget', v: 1, nonce: 'n-t3', target: 'sim:bad' } });
  assert.equal(selected, null);

  listener({ source: parent, origin: 't3code://app', data: { type: 't3.device.selectTarget', v: 1, nonce: 'n-t3', target: 'sim:1' } });
  assert.equal(selected, 'sim:1');

  listener({ source: parent, origin: 't3code://app', data: { type: 't3.device.theme', v: 1, nonce: 'n-t3', theme: { bg: '#09090b' } } });
  assert.deepEqual(themed, { bg: '#09090b' });

  bridge.openSource({ source: 'Sources/CheckoutView.swift:42' });
  const openFile = posted.find((p) => p.msg.type === 't3.device.openFile');
  assert.deepEqual(openFile?.msg, { type: 't3.device.openFile', v: 1, nonce: 'n-t3', file: 'Sources/CheckoutView.swift', line: 42 });

  bridge.flagRaised(7, 'sim:1');
  const flagRaised = posted.find((p) => p.msg.type === 't3.device.flagRaised');
  assert.deepEqual(flagRaised?.msg, { type: 't3.device.flagRaised', v: 1, nonce: 'n-t3', flagId: 7, target: 'sim:1' });

  bridge.stop();
});

if (failures) { console.log(`${failures} failed`); process.exit(1); }
