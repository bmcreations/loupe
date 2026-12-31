// Tests for one pane: a target's connection, decoder and render loop.
// Run: node web/pane.test.mjs
//
// The transport, the decoder, timers and raf are fakes the test drives by
// hand, so nothing waits on the network or the clock. The rotator, the jitter
// buffers and states.js's pure helpers are the real ones: pane.js gets them
// through deps.lib, as app.js hands them over.
import assert from 'node:assert/strict';

const { createPane, touchPacket, scrollPacket, SYNC_POINTER_ID } = await import('./pane.js');
const { mount: mountSync } = await import('./sync.js');
const { installFakeDom, FakeElement, tick } = await import('./fakedom.js');
const { JitterBuffer, ArrivalJitter } = await import('./jitter.js');
const { createRotator, closedExhausted, MSG_ROTATE } = await import('./rotate.js');
const { secondRtt } = await import('./health.js');
const states = await import('./states.js');
const { mount: mountControl } = await import('./control.js');
const { fakeDocument } = await import('./fakedom.js');
const { turnPoint, unturnPoint, unturnVector } = await import('./orientation.js');

installFakeDom();

let failures = 0;
async function test(name, fn) {
  try { await fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.stack}`); }
}

const MSG_INIT = 0x01;
const enc = new TextEncoder();
function control(type, obj) {
  const body = enc.encode(JSON.stringify(obj));
  const buf = new Uint8Array(1 + body.length);
  buf[0] = type;
  buf.set(body, 1);
  return buf;
}
const INIT = { codec: 'avc1.42E01F', codedWidth: 1080, codedHeight: 2400, control: true };
function frame(key = true, pts = 1000) {
  return { bytes: 10, key, config: false, payload: new Uint8Array([0, 0, 0, 1, 0x65]), ptsMicros: pts };
}

// fakeMount stands in for one per-pane module's mount: every method the pane
// or the page calls is logged as "name.method".
const MODULE_METHODS = ['onInit', 'onEvent', 'clear', 'off', 'notifyResize', 'noteInit', 'handleEvent',
  'handleMessage', 'onTargetSwitch', 'relayout', 'sync'];
function fakeMount(name, log) {
  return (...args) => {
    const api = { deps: args.at(-1), headers: () => ({}), hasControl: () => false };
    for (const m of MODULE_METHODS) api[m] = () => log.push(`${name}.${m}`);
    return api;
  };
}
function fakeModules(log, real = {}) {
  const mods = {};
  for (const n of ['touches', 'cursor', 'overlays', 'control', 'inspect', 'eventlog', 'record', 'flag']) mods[n] = real[n] || fakeMount(n, log);
  return mods;
}

// harness builds the fakes shared by one or more panes in a test.
function harness({ transportName = 'websocket' } = {}) {
  const calls = [];
  const timers = [];
  let nextTimer = 1;
  const rafs = [];
  const decoders = [];
  const reports = [];
  let hidden = false;
  let clock = 0;

  const connectTransport = (opts) => {
    const conn = {
      name: transportName, open: true, sent: [], closed: false,
      send(b) { this.sent.push(b); },
      acks: [],
      sendFrameAck(pts) { this.acks.push(pts); },
      close() { this.closed = true; this.open = false; },
    };
    calls.push({ opts, conn });
    return Promise.resolve(conn);
  };

  const fakeOverlay = () => {
    let shown = null;
    return {
      show(s) { shown = s.key; },
      hide() { shown = null; },
      state() { return shown; },
    };
  };

  const lib = {
    connectTransport, ArrivalJitter, JitterBuffer, createRotator, closedExhausted, MSG_ROTATE,
    secondRtt, mountOverlay: fakeOverlay,
    reconnectingState: states.reconnectingState,
    shutDownState: states.shutDownState,
    connectingState: states.connectingState,
    afterClose: states.afterClose,
    afterResume: states.afterResume,
    endedFromClose: states.endedFromClose,
    previewFailedState: states.previewFailedState,
    turnPoint, unturnPoint, unturnVector,
  };

  function els() {
    const m = {};
    for (const k of ['fps', 'dec', 'rtt', 'jit', 'q', 'drop', 'buf', 'trans', 'shed', 'rate']) m[k] = new FakeElement('span');
    const canvas = new FakeElement('canvas');
    canvas.getContext = () => ({ drawImage() {} });
    return {
      canvas, root: new FakeElement('div'),
      overlay: new FakeElement('div'), m,
    };
  }

  // make builds a pane. Its control module is control.js's real mount unless
  // modules says otherwise; the rest are fakes logging into moduleCalls.
  const moduleCalls = [];
  function make(id, targetId, { modules, label, hooks = {}, mdeps = {} } = {}) {
    return createPane({
      ...hooks,
      id, targetId, els: els(), lib, label,
      modules: modules || fakeModules(moduleCalls, { control: mountControl }),
      moduleDeps: {
        doc: fakeDocument,
        fetch: () => Promise.reject(new Error('no fetch in tests')),
        toast: new FakeElement('div'),
        inspectSheet: new FakeElement('div'),
        pillRec: new FakeElement('span'),
        postInput: async () => {},
        takeOver: () => {},
        storage: null,
        onInspectToggle: () => {},
        logIsOpen: () => false,
        ...mdeps,
      },
      createDecoder: (init) => {
        const d = {
          init, state: 'unconfigured', decodes: 0, decodeQueueSize: 0,
          configure() { this.state = 'configured'; },
          decode() { this.decodes++; },
          close() { this.state = 'closed'; },
        };
        decoders.push({ pane: id, d });
        return d;
      },
      raf: (fn) => { rafs.push(fn); return rafs.length; },
      cancelRaf: () => {},
      now: () => clock,
      setTimeout: (fn, ms) => { const t = { id: nextTimer++, fn, ms }; timers.push(t); return t.id; },
      clearTimeout: (handle) => {
        const i = timers.findIndex((t) => t.id === handle);
        if (i >= 0) timers.splice(i, 1);
      },
      hidden: () => hidden,
      preferWebTransport: true,
      report: (rec) => reports.push(rec),
      onInit: () => {},
      onStatus: () => {},
      onShape: () => {},
      onControlMessage: () => {},
    });
  }

  // runTimers fires every queued timer, including ones queued while running,
  // and lets each connect's awaited handshake settle.
  async function runTimers() {
    for (let n = 0; timers.length && n < 50; n++) {
      const t = timers.shift();
      t.fn();
      await tick();
    }
  }

  return {
    calls, timers, decoders, reports, moduleCalls, make, runTimers, rafs,
    setHidden(v) { hidden = v; },
    setNow(ms) { clock = ms; },
  };
}

// live connects a pane and delivers its init, so it is streaming.
async function live(h, pane, at = h.calls.length) {
  pane.connect();
  await tick();
  h.calls[at].opts.onControl(control(MSG_INIT, INIT));
  return h.calls[at];
}

// decodeAndPresent hands the decoder's output callback a frame stamped pts, as
// WebCodecs does, then runs the render loop.
function decoded(h, pts) {
  const frame = { timestamp: pts, closed: false, close() { this.closed = true; } };
  h.decoders.at(-1).d.init.output(frame);
  return frame;
}
function present(h) {
  const fns = h.rafs.splice(0);
  for (const fn of fns) fn(0);
}

await test('present acks each frame once, after it is drawn', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  const call = await live(h, pane);
  let t = 0;
  for (const pts of [1000, 17667, 34333]) {
    call.opts.onFrame(frame(pts === 1000, pts));
    decoded(h, pts);
    assert.equal(call.conn.acks.includes(pts), false, 'not acked on receive or decode');
    t += 100;
    h.setNow(t);
    present(h);
    present(h);
  }
  assert.deepEqual(call.conn.acks, [1000, 17667, 34333]);
  for (let i = 0; i < 5; i++) present(h);
  assert.equal(call.conn.acks.length, 3, 'a presented frame is not acked again');
});

await test('on the remote track every decoded frame is drawn and acked at once', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  const call = await live(h, pane);
  call.opts.onControl(control(MSG_INIT, { ...INIT, track: 'remote' }));
  // A clump of three that the main track would thin to the newest.
  const frames = [1000, 2000, 3000].map((pts) => { call.opts.onFrame(frame(pts === 1000, pts)); return decoded(h, pts); });
  assert.deepEqual(call.conn.acks, [1000, 2000, 3000], 'acked on decode, with no render tick');
  assert.ok(frames.every((f) => f.closed));
  // A later init without the field puts it back on the buffered path.
  call.opts.onControl(control(MSG_INIT, INIT));
  call.opts.onFrame(frame(false, 4000));
  decoded(h, 4000);
  assert.deepEqual(call.conn.acks, [1000, 2000, 3000], 'main track waits for the render loop');
});

await test('a frame the jitter buffer skips is never acked', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  const call = await live(h, pane);
  // Three frames due at once: only the newest is drawn, the others are
  // discarded undrawn, and the server's ack of the newest pops them.
  const frames = [1000, 2000, 3000].map((pts) => { call.opts.onFrame(frame(pts === 1000, pts)); return decoded(h, pts); });
  h.setNow(100);
  for (let i = 0; i < 20; i++) present(h);
  assert.deepEqual(call.conn.acks, [3000]);
  assert.ok(frames.every((f) => f.closed));
});

await test('a frame still queued when the pane switches target is never acked', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  const call = await live(h, pane);
  call.opts.onFrame(frame(true, 1000));
  decoded(h, 1000);
  pane.switchTarget('sim:A');
  h.setNow(100);
  for (let i = 0; i < 20; i++) present(h);
  assert.deepEqual(call.conn.acks, []);
});

await test("hasPicture is false from a switch until the new target's first frame is drawn", async () => {
  const h = harness();
  const seen = [];
  const pane = h.make('p1', 'sim:A', { hooks: { onPicture: (p) => seen.push([p.targetId, p.hasPicture]) } });
  const a = await live(h, pane);
  assert.equal(pane.hasPicture, false, 'an init alone is a blank canvas');
  a.opts.onFrame(frame(true, 1000));
  decoded(h, 1000);
  assert.equal(pane.hasPicture, false, 'decoded is not drawn');
  h.setNow(100);
  present(h); present(h);
  assert.equal(pane.hasPicture, true);

  const old = h.decoders.at(-1).d;
  pane.switchTarget('sim:B');
  assert.equal(pane.hasPicture, false, "A's pixels are not B's picture");
  await h.runTimers();
  await tick();
  const b = h.calls.at(-1);
  b.opts.onControl(control(MSG_INIT, { ...INIT, track: 'remote' }));
  const late = { timestamp: 2000, closed: false, close() { this.closed = true; } };
  old.init.output(late);
  assert.equal(late.closed, true);
  assert.equal(pane.hasPicture, false, "A's late frame is dropped");
  b.opts.onFrame(frame(true, 3000));
  decoded(h, 3000);
  assert.equal(pane.hasPicture, true);
  assert.deepEqual(seen, [['sim:A', true], ['sim:B', false], ['sim:B', true]]);
});

await test("stats() carries the server's queue numbers only once they arrive", async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  const call = await live(h, pane);
  assert.ok(Number.isNaN(pane.stats().queueMs));
  call.opts.onControl(control(0x03, { shedRate: 0, health: 'good' }));
  assert.ok(Number.isNaN(pane.stats().queueMs), 'a viewer that has not acked gets neither');
  call.opts.onControl(control(0x03, { shedRate: 0, health: 'good', queueMs: 41.5, backlog: 3 }));
  assert.equal(pane.stats().queueMs, 41.5);
  assert.equal(pane.stats().backlog, 3);
});

await test('connect opens one transport for its target', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  pane.connect();
  await tick();
  assert.equal(h.calls.length, 1);
  assert.equal(h.calls[0].opts.target, 'emulator-5554');
  assert.equal(pane.transportName, 'websocket');
});

await test("switchTarget ignores the old connection's close", async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  await live(h, pane);
  pane.switchTarget('sim:A');
  h.calls[0].opts.onClose({});
  await h.runTimers();
  assert.equal(h.calls.length, 2);
  assert.equal(h.calls[1].opts.target, 'sim:A');
  assert.equal(pane.targetId, 'sim:A');
  assert.equal(h.timers.length, 0, 'no reconnect pending');
  assert.notEqual(pane.status, 'reconnecting');
  assert.notEqual(pane.status, 'error');
});

await test('an unexpected close schedules exactly one reconnect', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  await live(h, pane);
  h.calls[0].opts.onClose({});
  assert.equal(h.timers.length, 1);
  await h.runTimers();
  assert.equal(h.calls.length, 2);
  assert.equal(h.timers.length, 0);
});

await test('suspend then resume opens one new transport', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  await live(h, pane);
  h.setHidden(true);
  pane.suspend();
  assert.equal(h.calls[0].conn.closed, true);
  assert.equal(h.timers.length, 0, 'no timer queued');
  // The suspended transport's close event arrives after; it is inert.
  h.calls[0].opts.onClose({});
  assert.equal(h.timers.length, 0);
  h.setHidden(false);
  pane.resume();
  await tick();
  assert.equal(h.calls.length, 2);
  assert.equal(h.reports.filter((r) => r.event === 'suspend').length, 1);
  assert.equal(h.reports.filter((r) => r.event === 'resume').length, 1);
});

await test('rotator promote swaps the transport without a reconnect', async () => {
  const h = harness({ transportName: 'webtransport' });
  const pane = h.make('p1', 'emulator-5554');
  const first = await live(h, pane);
  first.opts.onControl(control(MSG_ROTATE, { bytes: 1, streams: 1 }));
  await tick();
  assert.equal(h.calls.length, 2, 'the rotator opened a standby');
  assert.equal(h.calls[1].opts.noFallback, true);
  const standby = h.calls[1];
  standby.opts.onControl(control(MSG_INIT, INIT));
  standby.opts.onFrame(frame(true, 5000));
  assert.equal(first.conn.closed, true, 'the old connection is closed on promote');
  // Its close event is inert: the promote took a new generation.
  first.opts.onClose({});
  assert.equal(pane.send(new Uint8Array([1])), true);
  assert.equal(standby.conn.sent.length, 1);
  assert.equal(first.conn.sent.length, 0);
  assert.equal(h.timers.length, 0, 'no reconnect timer');
  assert.ok(h.reports.some((r) => r.event === 'rotate-promote'));
});

await test('two panes do not share state', async () => {
  const h = harness();
  const p1 = h.make('p1', 'emulator-5554');
  const p2 = h.make('p2', 'sim:A');
  await live(h, p1, 0);
  const c2 = await live(h, p2, 1);
  p1.close();
  assert.equal(h.calls[0].conn.closed, true);
  assert.equal(c2.conn.closed, false);
  c2.opts.onFrame(frame(true));
  const d1 = h.decoders.find((x) => x.pane === 'p1').d;
  const d2 = h.decoders.find((x) => x.pane === 'p2').d;
  assert.equal(d1.decodes, 0);
  assert.equal(d2.decodes, 1);
  assert.equal(p2.status, 'live');
});

await test('report fills in pane and target', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  pane.report({ kind: 'x' });
  assert.deepEqual(h.reports.at(-1), { kind: 'x', pane: 'p1', target: 'emulator-5554' });
  pane.report({ kind: 'x', target: 'other' });
  assert.deepEqual(h.reports.at(-1), { kind: 'x', pane: 'p1', target: 'other' });
});

await test("the shut-down screen names its own pane's target", async () => {
  const h = harness();
  const asked = [];
  const label = (t) => { asked.push(t); return t; };
  const p1 = h.make('p1', 'emulator-5554', { label });
  const p2 = h.make('p2', 'sim:A', { label });
  await live(h, p1, 0);
  const c2 = await live(h, p2, 1);
  c2.opts.onClose({ code: 3, reason: 'shutDown' });
  assert.equal(p2.overlay.state(), 'shutDown');
  assert.deepEqual(asked, ['sim:A']);
});

await test('close is final', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  await live(h, pane);
  pane.close();
  h.calls[0].opts.onClose({});
  assert.equal(h.timers.length, 0, 'no timer queued');
  pane.connect();
  await tick();
  assert.equal(h.calls.length, 1, 'connect after close is a no-op');
  assert.equal(pane.send(new Uint8Array([1])), false);
});

// touch dispatches a press and a release on the pane's canvas.
function touch(pane, pointerId = 1) {
  const canvas = pane.els.canvas;
  canvas._rect = { left: 0, top: 0, width: 108, height: 240 };
  canvas.dispatch('pointerdown', { pointerId, clientX: 10, clientY: 20, pressure: 1 });
  canvas.dispatch('pointerup', { pointerId, clientX: 10, clientY: 20, pressure: 1 });
}
const MSG_TOUCH = 0x10;
const touchesSent = (conn) => conn.sent.filter((b) => new Uint8Array(b)[0] === MSG_TOUCH).length;

await test('pointer input after switchTarget goes to the new transport', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  const first = await live(h, pane);
  touch(pane);
  assert.equal(touchesSent(first.conn), 2, 'down and up reach the first transport');
  pane.switchTarget('sim:A');
  await h.runTimers();
  h.calls[1].opts.onControl(control(MSG_INIT, INIT));
  touch(pane, 2);
  assert.equal(first.conn.sent.length, 2, 'nothing more went to the old transport');
  assert.equal(touchesSent(h.calls[1].conn), 2, 'down and up reach the new transport');
});

await test("control headers use the latest init's viewer id", async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  pane.connect();
  await tick();
  h.calls[0].opts.onControl(control(MSG_INIT, { ...INIT, viewer: 7 }));
  assert.equal(pane.viewerHeaders()['X-Loupe-Viewer'], '7');
  assert.equal(pane.hasControl(), true);
  pane.switchTarget('sim:A');
  assert.equal(pane.hasControl(), false, 'a switch drops the old session\'s control');
  await h.runTimers();
  h.calls[1].opts.onControl(control(MSG_INIT, { ...INIT, viewer: 9 }));
  assert.equal(pane.viewerHeaders()['X-Loupe-Viewer'], '9');
});

await test('switchTarget resets the per-pane modules', async () => {
  const h = harness();
  const log = [];
  const pane = h.make('p1', 'emulator-5554', { modules: fakeModules(log) });
  await live(h, pane);
  log.length = 0;
  pane.switchTarget('sim:A');
  for (const call of ['record.onTargetSwitch', 'flag.onTargetSwitch', 'inspect.off', 'touches.clear', 'cursor.clear', 'overlays.clear', 'control.clear']) {
    assert.equal(log.filter((c) => c === call).length, 1, call);
  }
  // reconnect's order: the recording stops first, then the overlays clear.
  assert.deepEqual(log, ['record.onTargetSwitch', 'flag.onTargetSwitch', 'inspect.off', 'touches.clear', 'cursor.clear', 'overlays.clear', 'control.clear']);
  assert.ok(pane.mods.record && pane.mods.eventlog, 'mods exposes each module');
});

await test('each pane mounts its own modules into its own host', async () => {
  const h = harness();
  const p1 = h.make('p1', 'emulator-5554');
  const p2 = h.make('p2', 'sim:A');
  const pill = (p) => p.els.root.querySelector('.agentPill');
  assert.ok(pill(p1), 'p1 has an agent pill under its root');
  assert.ok(pill(p2), 'p2 has an agent pill under its root');
  assert.notEqual(pill(p1), pill(p2));
  assert.equal(fakeDocument.body.querySelector('.agentPill'), null, 'none under body');
  const log = [];
  const p3 = h.make('p3', 'sim:B', { modules: fakeModules(log) });
  assert.equal(p3.mods.record.deps.host, p3.els.root, 'record mounts into the pane root');
  assert.equal(p3.mods.record.deps.targetId(), 'sim:B');
  assert.equal(p3.mods.touches.deps.canvas, p3.els.canvas);
});

// ---- synced input (sync.js) -------------------------------------------------

const bytes = (b) => Array.from(new Uint8Array(b));

await test('touchPacket and scrollPacket are MSG_TOUCH and MSG_SCROLL byte for byte', () => {
  assert.deepEqual(bytes(touchPacket(2, 0x7fffffff, 540, 1200, 1)), [
    0x10, 2, 0x7f, 0xff, 0xff, 0xff, 0, 0, 0x02, 0x1c, 0, 0, 0x04, 0xb0, 0xff, 0xff,
  ]);
  assert.deepEqual(bytes(touchPacket(0, 3, -1, 7, 0.5)), [
    0x10, 0, 0, 0, 0, 3, 0xff, 0xff, 0xff, 0xff, 0, 0, 0, 7, 0x80, 0x00,
  ]);
  const sc = scrollPacket(10, 20, 0, -1);
  assert.equal(sc.byteLength, 17);
  const dv = new DataView(sc);
  assert.deepEqual([dv.getUint8(0), dv.getInt32(1), dv.getInt32(5), dv.getFloat32(9), dv.getFloat32(13)], [0x12, 10, 20, 0, -1]);
});

// sized gives the canvas the stream's size and a 108x240 box on the page.
function sized(pane) {
  pane.els.canvas.width = 1080;
  pane.els.canvas.height = 2400;
  pane.els.canvas._rect = { left: 0, top: 0, width: 108, height: 240 };
}

await test('sendTouchNorm puts a touch at a relative point under the reserved pointer id', async () => {
  const h = harness();
  const seen = [];
  const pane = h.make('p1', 'emulator-5554', { hooks: { onPointer: (...a) => seen.push(a), onWheel: (...a) => seen.push(a) } });
  assert.equal(pane.sendTouchNorm(0, 0.5, 0.5), false, 'nothing before a session');
  const { conn } = await live(h, pane);
  assert.equal(pane.sendTouchNorm(0, 0.5, 0.25), true);
  assert.deepEqual(bytes(conn.sent.at(-1)), bytes(touchPacket(0, SYNC_POINTER_ID, 540, 600, 1)));
  assert.equal(pane.sendTouchNorm(1, 1.5, -1), true, 'clamped to the stream');
  assert.deepEqual(bytes(conn.sent.at(-1)), bytes(touchPacket(1, SYNC_POINTER_ID, 1080, 0, 1)));
  assert.equal(pane.sendScrollNorm(0.1, 0.2, 0, 2), true);
  assert.deepEqual(bytes(conn.sent.at(-1)), bytes(scrollPacket(108, 480, 0, 2)));
  assert.deepEqual(seen, [], 'injected input calls no hook, so it is never mirrored again');
});

await test('sendTouchNorm and sendScrollNorm send nothing without control', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  pane.connect();
  await tick();
  h.calls[0].opts.onControl(control(MSG_INIT, { ...INIT, control: false }));
  assert.equal(pane.sendTouchNorm(0, 0.5, 0.5), false);
  assert.equal(pane.sendScrollNorm(0.5, 0.5, 0, 1), false);
  assert.equal(h.calls[0].conn.sent.filter((b) => [0x10, 0x12].includes(new Uint8Array(b)[0])).length, 0);
});

await test('a view share pane reads every init as without control', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554', { hooks: { viewOnly: true } });
  // live's init says control: true, which sendTouchNorm otherwise sends on.
  await live(h, pane);
  sized(pane);
  assert.equal(pane.sendTouchNorm(0, 0.5, 0.5), false);
  assert.equal(pane.sendScrollNorm(0.5, 0.5, 0, 1), false);
  assert.equal(h.calls[0].conn.sent.filter((b) => [0x10, 0x11, 0x12].includes(new Uint8Array(b)[0])).length, 0);
});

await test('endWith shows the ended screen and stops the retries', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  const { conn } = await live(h, pane);
  const calls = h.calls.length;
  pane.endWith('shareEnded');
  assert.equal(pane.overlay.state(), 'shutDown');
  assert.equal(pane.ended, 'shareEnded');
  assert.equal(conn.closed, true);
  // The socket's own close lands after; it must not schedule a reconnect.
  h.calls[calls - 1].opts.onClose({ code: 1000, reason: '' });
  await h.runTimers();
  assert.equal(h.calls.length, calls, 'no reconnect');
  assert.equal(pane.overlay.state(), 'shutDown');
});

await test('a share that runs out while offline ends the pane and stops its retries', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  await live(h, pane);
  // The link drops: a reconnect is armed and the pane shows Reconnecting.
  h.calls[0].opts.onClose({});
  assert.equal(pane.overlay.state(), 'reconnecting');
  const reconnects = h.timers.length;
  assert.equal(reconnects, 1);
  // The deadline passes by the page's own clock, still offline. app.js wires
  // shareDeadline to endWith the same way.
  const deadline = [];
  let clock = 1000;
  states.shareDeadline({ notAfter: 2000 }, () => pane.endWith('shareEnded'), {
    now: () => clock,
    setTimer: (fn, ms) => { deadline.push({ fn, ms }); return deadline.length; },
    clearTimer: () => {},
  });
  assert.equal(deadline[0].ms, 1000);
  clock = 2000;
  deadline.shift().fn();
  assert.equal(pane.ended, 'shareEnded');
  assert.equal(pane.overlay.state(), 'shutDown');
  assert.equal(h.timers.length, 0, 'the armed reconnect is cleared');
  const calls = h.calls.length;
  // Nothing brings it back on its own: no timer, no resume, no retry.
  await h.runTimers();
  pane.connect();
  await tick();
  assert.equal(h.calls.length, calls, 'no connect after the share ended');
  assert.equal(pane.overlay.state(), 'shutDown');
});

await test('a share that runs out mid-reconnect drops the connect in flight', async () => {
  const h = harness();
  const pane = h.make('p1', 'emulator-5554');
  await live(h, pane);
  h.calls[0].opts.onClose({});
  // The reconnect timer fires and a connect starts; the deadline lands before
  // its handshake settles.
  h.timers.shift().fn();
  pane.endWith('shareEnded');
  await tick();
  const late = h.calls.at(-1);
  assert.equal(late.conn.closed, true, 'the connect that landed after the end is closed');
  assert.equal(pane.ended, 'shareEnded');
  assert.equal(pane.overlay.state(), 'shutDown');
  await h.runTimers();
  assert.equal(h.timers.length, 0);
});

await test('onPointer and onWheel fire after the send, at a relative point', async () => {
  const h = harness();
  const seen = [];
  let conn = null;
  const pane = h.make('p1', 'emulator-5554', { hooks: {
    onPointer: (p, action, nx, ny) => seen.push(['p', action, nx, ny, conn.sent.length]),
    onWheel: (p, nx, ny, hh, v) => seen.push(['w', nx, ny, hh, v, conn.sent.length]),
  } });
  ({ conn } = await live(h, pane));
  sized(pane);
  const before = conn.sent.length;
  touch(pane);
  pane.els.canvas.dispatch('wheel', { clientX: 54, clientY: 60, deltaX: 0, deltaY: 120, preventDefault() {} });
  assert.deepEqual(seen, [
    ['p', 0, 100 / 1080, 200 / 2400, before + 1],
    ['p', 1, 100 / 1080, 200 / 2400, before + 2],
    ['w', 0.5, 0.25, -0, -1, before + 3],
  ]);
});

await test('a simulator turned to landscape maps the pointer back into its portrait pixels', async () => {
  // contentRotation 3 (landscapeLeft): the 1080x2400 portrait canvas is drawn
  // turned three times clockwise, so on screen it is 240 wide and 108 tall.
  // The display's top-left is the stream's top-right, and its bottom-left is
  // the stream's top-left.
  const h = harness();
  const seen = [];
  let conn = null;
  const pane = h.make('p1', 'sim:76EF000F', { hooks: {
    onPointer: (p, action, nx, ny) => seen.push(['p', action, nx, ny]),
    onWheel: (p, nx, ny, hh, v) => seen.push(['w', nx, ny, hh, v]),
  } });
  ({ conn } = await live(h, pane));
  sized(pane);
  pane.contentTurn = 3;
  const canvas = pane.els.canvas;
  canvas._rect = { left: 0, top: 0, width: 240, height: 108 };
  canvas.dispatch('pointerdown', { pointerId: 1, clientX: 0, clientY: 0, pressure: 1 });
  canvas.dispatch('pointerup', { pointerId: 1, clientX: 0, clientY: 108, pressure: 1 });
  // A wheel at the display's centre, scrolling down the page: down the
  // turned picture is along the stream's +x.
  canvas.dispatch('wheel', { clientX: 120, clientY: 54, deltaX: 0, deltaY: 120, preventDefault() {} });
  assert.deepEqual(seen, [
    ['p', 0, 1, 0],
    ['p', 1, 0, 0],
    // -0: no sideways scroll on the page, negated as it always was.
    ['w', 0.5, 0.5, 1, -0],
  ]);
  const touches = conn.sent.filter((b) => new Uint8Array(b)[0] === MSG_TOUCH);
  assert.equal(touches.length, 2);
});

await test('an Android pane ignores a stray contentTurn of 0 and maps as before', async () => {
  const h = harness();
  const seen = [];
  const pane = h.make('p1', 'emulator-5554', { hooks: { onPointer: (p, a, nx, ny) => seen.push([a, nx, ny]) } });
  await live(h, pane);
  sized(pane);
  assert.equal(pane.contentTurn, 0, 'a pane starts unturned');
  touch(pane);
  assert.deepEqual(seen, [[0, 100 / 1080, 200 / 2400], [1, 100 / 1080, 200 / 2400]]);
});

await test('switchTarget drops the old target\'s turn', async () => {
  const h = harness();
  const pane = h.make('p1', 'sim:A');
  await live(h, pane);
  pane.contentTurn = 1;
  pane.switchTarget('emulator-5554');
  assert.equal(pane.contentTurn, 0);
});

await test('source latency: with sync on and every fetch hanging, each MSG_TOUCH goes out in the pointer event', async () => {
  const h = harness();
  const never = () => new Promise(() => {});
  const panes = [];
  const sync = mountSync({
    panes: { list: () => panes, focused: () => panes[0] },
    fetchImpl: never,
    pickTarget: () => null,
    treeIsStale: () => false,
  });
  const a = h.make('p1', 'emulator-5554', { hooks: { onPointer: (...x) => sync.pointer(...x), onWheel: (...x) => sync.wheel(...x) } });
  const b = h.make('p2', 'emulator-5556');
  panes.push(a, b);
  const { conn } = await live(h, a, 0);
  await live(h, b, 1);
  sized(a);
  assert.equal(sync.setOn(true), true);
  const canvas = a.els.canvas;
  canvas.dispatch('pointerdown', { pointerId: 1, clientX: 10, clientY: 20, pressure: 1 });
  assert.equal(touchesSent(conn), 1, 'down sent in the same task');
  canvas.dispatch('pointermove', { pointerId: 1, clientX: 30, clientY: 20, pressure: 1, buttons: 1 });
  assert.equal(touchesSent(conn), 2, 'move sent in the same task');
  canvas.dispatch('pointerup', { pointerId: 1, clientX: 30, clientY: 20, pressure: 1 });
  assert.equal(touchesSent(conn), 3, 'up sent in the same task');
});

await test('source latency: with a sibling /api/input and the source /api/ui both hanging, down, move and up still go out in the event', async () => {
  const h = harness();
  const { pickTarget, treeIsStale } = await import('./inspect.js');
  const tree = {
    target: 'emulator-5554', width: 1080, height: 2400,
    nodes: [{ id: 'com.a:id/row', clickable: true, bounds: [0, 0, 1080, 2400], children: [{ text: 'Settings', bounds: [0, 0, 1080, 400] }] }],
  };
  const fetches = [];
  let uiReads = 0;
  const panes = [];
  const sync = mountSync({
    panes: { list: () => panes, focused: () => panes[0] },
    // The first tree read answers so a tap goes by element; every read and
    // every sibling call after it never does.
    fetchImpl: (url) => {
      fetches.push(url);
      if (url.startsWith('/api/ui') && uiReads++ === 0) return Promise.resolve({ ok: true, status: 200, json: async () => tree });
      return new Promise(() => {});
    },
    pickTarget,
    treeIsStale,
    now: () => 0,
    setTimeout: () => 0,
    clearTimeout: () => {},
  });
  const a = h.make('p1', 'emulator-5554', { hooks: { onPointer: (...x) => sync.pointer(...x), onWheel: (...x) => sync.wheel(...x) } });
  const b = h.make('p2', 'emulator-5556');
  panes.push(a, b);
  const { conn } = await live(h, a, 0);
  await live(h, b, 1);
  sized(a);
  assert.equal(sync.setOn(true), true);
  await tick();
  const canvas = a.els.canvas;
  // A tap: the sibling's /api/input goes out and hangs.
  canvas.dispatch('pointerdown', { pointerId: 1, clientX: 10, clientY: 20, pressure: 1 });
  canvas.dispatch('pointerup', { pointerId: 1, clientX: 10, clientY: 20, pressure: 1 });
  await tick();
  assert.equal(fetches.filter((u) => u.startsWith('/api/input')).length, 1, 'the sibling call is out');
  // A tree read that hangs too.
  sync.hover(a, true);
  await tick();
  assert.equal(fetches.filter((u) => u.startsWith('/api/ui')).length, 2, 'the source tree read is out');
  const before = touchesSent(conn);
  canvas.dispatch('pointerdown', { pointerId: 1, clientX: 10, clientY: 20, pressure: 1 });
  assert.equal(touchesSent(conn), before + 1, 'down sent in the same task');
  canvas.dispatch('pointermove', { pointerId: 1, clientX: 30, clientY: 20, pressure: 1, buttons: 1 });
  assert.equal(touchesSent(conn), before + 2, 'move sent in the same task');
  canvas.dispatch('pointerup', { pointerId: 1, clientX: 30, clientY: 20, pressure: 1 });
  assert.equal(touchesSent(conn), before + 3, 'up sent in the same task');
});

// previewFetch answers /api/preview with each answer in turn: an object is
// the JSON body, an Error a failed request, and past the end the request
// stays open.
function previewFetch(answers, seen) {
  return (url) => {
    seen.push(url);
    const a = answers.shift();
    if (a === undefined) return new Promise(() => {});
    if (a instanceof Error) return Promise.reject(a);
    return Promise.resolve({ ok: true, json: async () => a });
  };
}

await test('a preview end waits for ready, then rejoins without start', async () => {
  const h = harness();
  const seen = [];
  const pane = h.make('p1', 'apksim:demo', { mdeps: { fetch: previewFetch([{ state: 'preparing', seq: 3 }, { state: 'ready', seq: 4, start: 2 }], seen) } });
  await live(h, pane);
  const calls = h.calls.length;
  h.calls[0].opts.onClose({ code: 3, reason: 'preview' });
  assert.equal(pane.overlay.state(), 'updating');
  assert.equal(h.calls.length, calls, 'no connect while preparing');
  await tick(5);
  assert.deepEqual(seen, [
    '/api/preview?target=apksim%3Ademo&seq=0&wait=25s',
    '/api/preview?target=apksim%3Ademo&seq=3&wait=25s',
  ]);
  assert.equal(h.calls.length, calls + 1, 'rejoined once');
  assert.equal(h.calls.at(-1).opts.start, false, 'no start=1');
  assert.equal(pane.ended, null);
});

await test('a superseded preview keeps waiting; a failed one says why', async () => {
  const h = harness();
  const seen = [];
  const answers = [
    { state: 'failed', code: 'superseded', seq: 2 },
    { state: 'failed', stage: 'ready', code: 'crashed', error: 'the app crashed', seq: 3 },
  ];
  const pane = h.make('p1', 'apksim:demo', { mdeps: { fetch: previewFetch(answers, seen) } });
  await live(h, pane);
  const calls = h.calls.length;
  h.calls[0].opts.onClose({ code: 3, reason: 'preview' });
  await tick(5);
  assert.equal(seen.length, 2, 'polled past superseded');
  assert.equal(pane.overlay.state(), 'shutDown');
  assert.equal(pane.ended, 'previewFailed');
  assert.deepEqual(h.reports.filter((r) => r.event === 'preview-failed').map((r) => r.code), ['crashed']);
  assert.equal(h.calls.length, calls, 'no rejoin onto a failed build');
});

await test('a poll that fails, or 150 s without ready, shows the shut-down screen', async () => {
  for (const answers of [[new Error('offline')], [{ state: 'preparing', seq: 1 }]]) {
    const h = harness();
    const seen = [];
    const pane = h.make('p1', 'apksim:demo', { mdeps: { fetch: previewFetch(answers, seen) } });
    await live(h, pane);
    const calls = h.calls.length;
    h.calls[0].opts.onClose({ code: 3, reason: 'preview' });
    h.setNow(150001);
    await tick(5);
    assert.equal(seen.length, 1);
    assert.equal(pane.overlay.state(), 'shutDown');
    assert.equal(pane.ended, 'shutDown');
    assert.equal(h.calls.length, calls, 'no connect');
  }
});

await test('a share that ends during an update stops the wait', async () => {
  const h = harness();
  let answer;
  const pane = h.make('p1', 'apksim:demo', { mdeps: { fetch: () => new Promise((r) => { answer = r; }) } });
  await live(h, pane);
  const calls = h.calls.length;
  h.calls[0].opts.onClose({ code: 3, reason: 'preview' });
  pane.endWith('shareEnded');
  assert.equal(pane.ended, 'shareEnded');
  answer({ ok: true, json: async () => ({ state: 'ready', seq: 5 }) });
  await tick(5);
  assert.equal(h.calls.length, calls, 'a late ready does not rejoin an ended share');
  assert.equal(pane.ended, 'shareEnded');
});

await test('a guest whose share ended mid-wait sees share ended, not Start', async () => {
  const answers = {
    revoked: () => Promise.resolve({ ok: false, status: 401, json: async () => ({}) }),
    'cut short': () => Promise.resolve({ ok: true, json: async () => { throw new SyntaxError('Unexpected end of JSON input'); } }),
    offline: () => Promise.reject(new Error('offline')),
  };
  for (const [name, fetch] of Object.entries(answers)) {
    const h = harness();
    const pane = h.make('p1', 'apksim:demo', { hooks: { shareEnded: async () => true }, mdeps: { fetch } });
    await live(h, pane);
    const calls = h.calls.length;
    h.calls[0].opts.onClose({ code: 3, reason: 'preview' });
    await tick(5);
    assert.equal(pane.ended, 'shareEnded', name);
    assert.equal(pane.overlay.state(), 'shutDown', name);
    assert.equal(h.calls.length, calls, `${name}: no rejoin`);
    assert.equal(h.reports.filter((r) => r.event === 'preview-gave-up').length, 0, name);
  }
});

await test('a failed poll on a standing share still shows the shut-down screen', async () => {
  for (const shareEnded of [async () => false, async () => { throw new Error('offline'); }]) {
    const h = harness();
    const pane = h.make('p1', 'apksim:demo', { hooks: { shareEnded }, mdeps: { fetch: () => Promise.reject(new Error('offline')) } });
    await live(h, pane);
    h.calls[0].opts.onClose({ code: 3, reason: 'preview' });
    await tick(5);
    assert.equal(pane.ended, 'shutDown');
    assert.equal(h.reports.filter((r) => r.event === 'preview-gave-up').length, 1);
  }
});


if (failures) {
  console.log(`\n${failures} failed`);
  process.exit(1);
}
