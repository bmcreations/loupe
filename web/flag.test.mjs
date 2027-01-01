import assert from 'node:assert/strict';
import { test } from 'node:test';
import { fractionAt, regionOf, annotateFlag, requestBody, flagShortcut, mount, sendOptions, chooseKey, sessionLabel, MAX_NOTE, AUTO, TO_KEY } from './flag.js';
import { fakeDocument, FakeElement, jsonResponse, tick } from './fakedom.js';

test('fractionAt maps a point against the picture rect and holds it to the picture', () => {
  const rect = { left: 50, top: 10, width: 200, height: 400 };
  assert.deepEqual(fractionAt(rect, 150, 210), [0.5, 0.5]);
  assert.deepEqual(fractionAt(rect, 0, 1000), [0, 1]);
  assert.deepEqual(fractionAt({ left: 0, top: 0, width: 0, height: 0 }, 5, 5), [0, 0]);
});

test('regionOf orders the corners and refuses a box with no area', () => {
  assert.deepEqual(regionOf([0.75, 0.75], [0.25, 0.25]), [0.25, 0.25, 0.75, 0.75]);
  assert.equal(regionOf([0.5, 0.2], [0.5, 0.8]), null);
  assert.equal(regionOf([0.2, 0.5], [0.8, 0.5]), null);
});

test('requestBody trims the note and leaves out what was not given', () => {
  assert.deepEqual(requestBody({ note: '  odd  ', region: [0, 0.1, 0.5, 0.9], watch: true }),
    { note: 'odd', region: [0, 0.1, 0.5, 0.9], watch: true });
  assert.deepEqual(requestBody({ note: '   ' }), {});
  assert.equal(Array.from(requestBody({ note: 'x'.repeat(MAX_NOTE + 5) }).note).length, MAX_NOTE);
});

test('requestBody carries to when given', () => {
  assert.deepEqual(requestBody({ to: { agent: 'claude', session: 's1' } }), { to: { agent: 'claude', session: 's1' } });
  assert.deepEqual(requestBody({ to: null }), {});
});

test('sendOptions lists Auto, sessions with an id, the holder, T3 projects, commands and webhooks', () => {
  const opts = sendOptions(
    {
      pick: { agent: 'claude', session: 'aaaaaaaa-1111' },
      holder: { agent: 'claude', session: 'aaaaaaaa-1111' },
      listeners: [
        { agent: 'claude', session: 'aaaaaaaa-1111', holds: true },
        { agent: 'codex', session: 'bbbbbbbb-2222' },
        { agent: 'old' },
      ],
    },
    {
      t3: { projects: [{ path: '/dev/loupe', name: 'loupe' }, { name: 'no path' }] },
      commands: [{ name: 'claude', label: 'Claude Code (new run)' }],
      webhooks: [{ name: 'triage' }],
    },
  );
  assert.deepEqual(opts.map((o) => [o.key, o.label]), [
    [AUTO, 'Auto (claude aaaaaaaa)'],
    ['s:aaaaaaaa-1111', 'claude aaaaaaaa (holds it)'],
    ['s:bbbbbbbb-2222', 'codex bbbbbbbb'],
    ['p:/dev/loupe', 'New thread in loupe'],
    ['c:claude', 'Claude Code (new run)'],
    ['w:triage', 'triage'],
  ]);
  assert.equal(opts[0].to, null, 'Auto sends no to');
  assert.deepEqual(opts[2].to, { agent: 'codex', session: 'bbbbbbbb-2222' });
  assert.deepEqual(opts[3].to, { t3Project: '/dev/loupe' });
  assert.equal(opts[3].sent, 'a new thread in loupe');
  assert.deepEqual(opts[5].to, { webhook: 'triage' });
  assert.deepEqual(sendOptions(null, null), []);
  assert.equal(sessionLabel({ agent: '', session: 'cccccccc-3' }), 'agent cccccccc');
});

test('chooseKey keeps a choice, else Auto, else the last choice, else nothing', () => {
  const o = (...keys) => keys.map((key) => ({ key }));
  assert.equal(chooseKey(o(AUTO, 's:a'), 's:a', 'p:x'), 's:a');
  assert.equal(chooseKey(o(AUTO, 's:a', 'p:x'), '', 'p:x'), AUTO);
  assert.equal(chooseKey(o('s:a', 'p:x'), '', 'p:x'), 'p:x');
  assert.equal(chooseKey(o('s:a'), 's:gone', 'p:x'), '');
});

test('flagShortcut is Alt+Meta+F or Alt+Ctrl+F by key position', () => {
  assert.equal(flagShortcut({ altKey: true, metaKey: true, code: 'KeyF' }), true);
  assert.equal(flagShortcut({ altKey: true, ctrlKey: true, code: 'KeyF' }), true);
  assert.equal(flagShortcut({ altKey: true, code: 'KeyF' }), false);
  assert.equal(flagShortcut({ metaKey: true, code: 'KeyF' }), false);
  assert.equal(flagShortcut({ altKey: true, metaKey: true, shiftKey: true, code: 'KeyF' }), false);
  assert.equal(flagShortcut({ altKey: true, metaKey: true, code: 'KeyG' }), false);
});

// A 300x500 layer with the picture letterboxed inside it: 200 wide, 400 tall,
// 50 in from the left and 20 down.
// HOLD as setup's listeners never answers.
const HOLD = Symbol('hold');
const PICKED = { pick: { agent: 'claude', session: 'aaaaaaaa-1111' }, listeners: [{ agent: 'claude', session: 'aaaaaaaa-1111' }], active: [] };

function fakeStorage(init = {}) {
  const m = new Map(Object.entries(init));
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), map: m };
}

// setup's fetch sends POSTs to post and GETs (the Send-to menu's) to
// listeners and destinations, and records only the POSTs in calls.
function setup({
  post = async () => jsonResponse(201, { id: 7, watching: true }),
  headers = { 'X-Loupe-Viewer': '3' },
  listeners = PICKED,
  destinations = {},
  storage = fakeStorage(),
} = {}) {
  const layer = new FakeElement('div');
  layer._rect = { left: 0, top: 0, width: 300, height: 500 };
  const host = new FakeElement('div');
  const toast = new FakeElement('div');
  toast.hidden = true;
  const picture = { left: 50, top: 20, width: 200, height: 400 };
  const calls = [];
  const gets = [];
  const states = [];
  const flag = mount(layer, {
    doc: fakeDocument,
    host,
    targetId: () => 'emulator-5554',
    pictureRect: () => picture,
    fetch: async (url, init) => {
      if (init.method !== 'POST') {
        gets.push({ url, init });
        if (url.startsWith('/api/flags/listeners')) return listeners === HOLD ? new Promise(() => {}) : jsonResponse(200, listeners);
        return jsonResponse(200, destinations);
      }
      calls.push({ url, init, body: init.body ? JSON.parse(init.body) : null });
      return post(url, init);
    },
    headers: () => headers,
    toast,
    report() {},
    onToggle: (on) => states.push(on),
    storage,
  });
  const q = (sel) => host.querySelector(sel) || layer.querySelector(sel);
  const press = (type, x, y, id = 1) => layer.dispatch(type, { clientX: x, clientY: y, pointerId: id, button: 0 });
  const drag = (x0, y0, x1, y1, id = 1) => { press('pointerdown', x0, y0, id); press('pointermove', x1, y1, id); press('pointerup', x1, y1, id); };
  const pick = (key) => { const sel = q('.flagTo'); sel.value = key; sel.dispatch('change'); };
  const menu = () => q('.flagTo').children.map((o) => o.value);
  return { flag, layer, host, toast, calls, gets, states, q, press, drag, pick, menu, storage };
}

test('a host flag leaves the layer before capture and never opens the panel or contacts destinations', () => {
  const captures = [];
  const s = setup();
  s.flag.toggle(region => captures.push({ region, on: s.flag.on(), hidden: s.layer.hidden }));
  assert.equal(s.q('.flagPanel').hidden, true);
  assert.notEqual(fakeDocument.activeElement, s.q('.flagNote'));
  s.drag(90, 100, 91, 101);
  s.drag(60, 100, 60, 300);
  s.press('pointerdown', 90, 100);
  s.press('pointercancel', 90, 100);
  s.q('.flagSend').dispatch('click');
  assert.deepEqual(captures, []);
  assert.equal(s.flag.on(), true);
  s.drag(260, 430, 100, 120);
  assert.deepEqual(captures, [{ region: [0.25, 0.25, 1, 1], on: false, hidden: true }]);
  assert.deepEqual(s.states, [true, false]);
  assert.deepEqual(s.gets, []);
  assert.deepEqual(s.calls, []);
});

test('a local command replaces an armed host drag with the ordinary panel', () => {
  for (const command of ['run', 'toggle']) {
    const s = setup();
    s.flag.toggle(() => assert.fail('local drag reached the host'));
    s.flag[command]();
    s.drag(90, 100, 160, 300);
    assert.equal(s.flag.on(), true);
    assert.equal(s.q('.flagPanel').hidden, false);
    s.flag.off();
  }
});

test('a target switch discards a host drag and the next Flag can open the ordinary panel', () => {
  const s = setup();
  s.flag.toggle(() => assert.fail('stale flag'));
  s.press('pointerdown', 90, 100);
  s.press('pointermove', 160, 300);
  s.flag.onTargetSwitch();
  s.press('pointerup', 160, 300);
  s.flag.run();
  assert.equal(s.q('.flagPanel').hidden, false);
  assert.equal(fakeDocument.activeElement, s.q('.flagNote'));
  assert.equal(s.gets.length, 2);
  s.flag.off();
});

test('the PNG encodes all four red edges inside the selected pixels', () => {
  const edges = [];
  const ctx = { fillRect(...args) { edges.push([this.fillStyle, ...args]); } };
  const picture = {
    width: 1000, height: 2000, getContext: () => ctx,
    toDataURL(type) { assert.equal(type, 'image/png'); assert.equal(edges.length, 4); return 'png'; },
  };
  assert.deepEqual(annotateFlag(picture, [0.25, 0.5, 1, 1]), {
    dataUrl: 'png', width: 1000, height: 2000, box: { x: 250, y: 1000, w: 750, h: 1000 },
  });
  assert.deepEqual(edges, [
    ['#ff2d2d', 250, 1000, 750, 5], ['#ff2d2d', 250, 1995, 750, 5],
    ['#ff2d2d', 250, 1000, 5, 1000], ['#ff2d2d', 995, 1000, 5, 1000],
  ]);
  assert.equal(annotateFlag(picture, [0, 0, 0.0001, 1]), null);
  assert.equal(annotateFlag(null, [0, 0, 1, 1]), null);
});

test('a drag draws a box in picture fractions, through the letterboxing', () => {
  const s = setup();
  s.flag.run();
  assert.equal(s.layer.hidden, false);
  // Left of the picture is clamped to its edge; (150, 220) is 0.5, 0.5.
  s.drag(150, 220, 250, 420);
  const box = s.q('.flagBox');
  assert.equal(box.hidden, false);
  assert.equal(box.style.left, '50%');
  assert.equal(box.style.top, '50%');
  assert.equal(box.style.width, '50%');
  assert.equal(box.style.height, '50%');
  // The picture clip is the canvas rect as percentages of the layer.
  const pic = s.q('.flagPic');
  assert.equal(pic.style.left, `${(50 / 300) * 100}%`);
  assert.equal(pic.style.width, `${(200 / 300) * 100}%`);
  assert.equal(s.q('.flagHint').hidden, true);
});

test('a drag that leaves the picture is held to its edge', async () => {
  const s = setup();
  s.flag.run();
  s.drag(0, 0, 150, 220);
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.deepEqual(s.calls[0].body.region, [0, 0, 0.5, 0.5]);
});

test('a click without a drag clears the box and brings the hint back', () => {
  const s = setup();
  s.flag.run();
  s.drag(100, 100, 200, 300);
  assert.equal(s.q('.flagBox').hidden, false);
  assert.equal(s.q('.flagBtn').hidden, false, 'Clear Box shows with a box');
  s.press('pointerdown', 120, 120);
  s.press('pointerup', 121, 121);
  assert.equal(s.q('.flagBox').hidden, true);
  assert.equal(s.q('.flagHint').hidden, false);
  assert.equal(s.q('.flagBtn').hidden, true, 'Clear Box hides with no box');
});

test('Clear Box removes the box', () => {
  const s = setup();
  s.flag.run();
  s.drag(100, 100, 200, 300);
  s.q('.flagBtn').dispatch('click');
  assert.equal(s.q('.flagBox').hidden, true);
});

test('Send posts the trimmed note, region and watch as the viewer, then closes with a toast', async () => {
  const s = setup({ post: async () => jsonResponse(201, { id: 7, watching: false }) });
  s.flag.run();
  s.drag(50, 20, 150, 220);
  const note = s.q('.flagNote');
  note.value = '  button is clipped  ';
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.equal(s.calls.length, 1);
  assert.equal(s.calls[0].url, '/api/flags?target=emulator-5554');
  assert.equal(s.calls[0].init.method, 'POST');
  assert.equal(s.calls[0].init.headers['X-Loupe-Viewer'], '3');
  assert.deepEqual(s.calls[0].body, { note: 'button is clipped', region: [0, 0, 0.5, 0.5] });
  assert.equal(s.flag.on(), false);
  assert.equal(s.layer.hidden, true);
  assert.equal(s.toast.textContent, 'Flag sent');
  assert.deepEqual(s.states, [true, false]);
});

test('Enter sends, Shift+Enter does not', async () => {
  const s = setup();
  s.flag.run();
  let prevented = false;
  s.q('.flagNote').dispatch('keydown', { key: 'Enter', shiftKey: true, preventDefault() { prevented = true; } });
  await tick();
  assert.equal(s.calls.length, 0);
  assert.equal(prevented, false);
  s.q('.flagNote').dispatch('keydown', { key: 'Enter', preventDefault() { prevented = true; } });
  await tick();
  assert.equal(s.calls.length, 1);
  assert.equal(prevented, true);
});

test('Escape and Cancel leave flag mode without posting', () => {
  const s = setup();
  s.flag.run();
  fakeDocument.dispatch('keydown', { key: 'Escape' });
  assert.equal(s.flag.on(), false);
  s.flag.run();
  const cancel = s.host.all().find((e) => e.textContent === 'Cancel');
  cancel.dispatch('click');
  assert.equal(s.flag.on(), false);
  assert.equal(s.calls.length, 0);
});

test('a failed POST keeps the panel and the box and shows the error', async () => {
  const s = setup({ post: async () => jsonResponse(409, { error: 'no such target' }) });
  s.flag.run();
  s.drag(100, 100, 200, 300);
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.equal(s.flag.on(), true);
  assert.equal(s.q('.flagPanel').hidden, false);
  assert.equal(s.q('.flagError').hidden, false);
  assert.match(s.q('.flagError').textContent, /no such target/);
  assert.equal(s.q('.flagBox').hidden, false);
  assert.equal(s.q('.flagSend').disabled, false, 'Send works again');
});

test('Send and Watch leaves flag mode and shows the pill; Stop posts /api/flags/end', async () => {
  const s = setup();
  s.flag.run();
  const check = s.q('input');
  check.checked = true;
  check.dispatch('change');
  assert.equal(s.q('.flagSend').textContent, 'Send and Watch');
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.equal(s.calls[0].body.watch, true);
  assert.equal(s.flag.on(), false, 'touches go to the device again');
  assert.equal(s.layer.hidden, true);
  assert.equal(s.q('.flagPill').hidden, false);
  assert.equal(s.flag.watching(), true);
  assert.equal(s.toast.hidden, true, 'no toast while the watch runs');

  s.q('.flagStop').dispatch('click');
  await tick();
  assert.equal(s.calls[1].url, '/api/flags/end?id=7');
  assert.equal(s.calls[1].init.method, 'POST');
  assert.equal(s.calls[1].init.headers['X-Loupe-Viewer'], '3');
  assert.equal(s.q('.flagPill').hidden, true);
  assert.equal(s.flag.watching(), false);
});

test('a failed Stop keeps the pill so it can be tried again', async () => {
  let n = 0;
  const s = setup({ post: async () => (n++ === 0 ? jsonResponse(201, { id: 9, watching: true }) : jsonResponse(500, { error: 'boom' })) });
  s.flag.run();
  s.q('input').checked = true;
  s.q('.flagSend').dispatch('click');
  await tick();
  s.q('.flagStop').dispatch('click');
  await tick();
  assert.equal(s.q('.flagPill').hidden, false);
  assert.equal(s.flag.watching(), true);
  assert.match(s.toast.textContent, /boom/);
});

// DELETE /api/flags can remove a watch while it runs. Its end is then a 404
// for good, so keeping the pill would leave a Stop that can never work.
test('a Stop answered 404 drops the pill: the flag is gone', async () => {
  let n = 0;
  const s = setup({ post: async () => (n++ === 0 ? jsonResponse(201, { id: 9, watching: true }) : jsonResponse(404, { error: 'no flag 9' })) });
  s.flag.run();
  s.q('input').checked = true;
  s.q('.flagSend').dispatch('click');
  await tick();
  s.q('.flagStop').dispatch('click');
  await tick();
  assert.equal(s.q('.flagPill').hidden, true);
  assert.equal(s.flag.watching(), false);
  assert.match(s.toast.textContent, /deleted/);
  s.flag.onTargetSwitch();
  await tick();
  assert.equal(s.calls.length, 2, 'a target switch does not try to end it again');
});

test('a drag does nothing while flag mode is off', () => {
  const s = setup();
  s.drag(100, 100, 200, 300);
  assert.equal(s.q('.flagBox').hidden, true);
});

test('the menu starts on Auto: the flag goes without to and the toast names who got it', async () => {
  const s = setup({ post: async () => jsonResponse(201, { id: 7, watching: false, for: { agent: 'claude', session: 'aaaaaaaa-1111' } }) });
  s.flag.run();
  await tick();
  assert.equal(s.gets[0].url, '/api/flags/listeners?target=emulator-5554');
  assert.equal(s.gets[0].init.headers['X-Loupe-Viewer'], '3');
  assert.equal(s.q('.flagTo').value, AUTO);
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.equal(s.calls[0].body.to, undefined);
  assert.equal(s.toast.textContent, 'Flag sent to claude aaaaaaaa');
  assert.equal(s.storage.map.has(TO_KEY), false, 'Auto is not remembered');
});

test('with no pick the person must choose, and the choice is sent and remembered', async () => {
  const listeners = { listeners: [{ agent: 'claude', session: 'aaaaaaaa-1111' }, { agent: 'codex', session: 'bbbbbbbb-2222' }], active: [] };
  const s = setup({ listeners, post: async () => jsonResponse(201, { id: 7, watching: false, to: { agent: 'codex', session: 'bbbbbbbb-2222' } }) });
  s.flag.run();
  await tick();
  assert.deepEqual(s.menu(), ['', 's:aaaaaaaa-1111', 's:bbbbbbbb-2222']);
  assert.equal(s.q('.flagTo').value, '');
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.equal(s.calls.length, 0, 'nothing is sent without a choice');
  assert.match(s.q('.flagError').textContent, /Pick who gets it/);
  assert.equal(s.flag.on(), true);

  s.pick('s:bbbbbbbb-2222');
  assert.equal(s.q('.flagError').hidden, true, 'choosing clears the error');
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.deepEqual(s.calls[0].body.to, { agent: 'codex', session: 'bbbbbbbb-2222' });
  assert.equal(s.toast.textContent, 'Flag sent to codex bbbbbbbb');
  assert.equal(s.storage.map.get(TO_KEY), 's:bbbbbbbb-2222');

  // Next time, with still no pick, the last choice is already selected.
  s.flag.run();
  await tick();
  assert.equal(s.q('.flagTo').value, 's:bbbbbbbb-2222');
});

test('a new thread in a T3 project is sent as t3Project', async () => {
  const s = setup({
    listeners: { listeners: [], active: [] },
    destinations: { t3: { projects: [{ path: '/dev/loupe', name: 'loupe' }] } },
    post: async () => jsonResponse(201, { id: 7, watching: false, to: { t3Project: '/dev/loupe' } }),
  });
  s.flag.run();
  await tick();
  s.pick('p:/dev/loupe');
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.deepEqual(s.calls[0].body.to, { t3Project: '/dev/loupe' });
  assert.equal(s.toast.textContent, 'Flag sent to a new thread in loupe');
});

test('with nobody listening and no destination, Send says so and posts nothing', async () => {
  const s = setup({ listeners: { listeners: [], active: [] } });
  s.flag.run();
  await tick();
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.equal(s.calls.length, 0);
  assert.match(s.q('.flagError').textContent, /No agent is listening/);
});

// The menu loads after the card opens. A Send before it answers goes without
// to, and the server's toRequired answer fills the menu instead.
test('a toRequired 409 keeps the card and fills the menu from its listeners', async () => {
  const s = setup({
    listeners: HOLD,
    post: async () => jsonResponse(409, { code: 'toRequired', error: 'No one to send this flag to', listeners: [{ agent: 'claude', session: 'aaaaaaaa-1111' }] }),
  });
  s.flag.run();
  await tick();
  assert.deepEqual(s.menu(), [''], 'the listeners have not answered');
  s.q('.flagSend').dispatch('click');
  await tick();
  assert.equal(s.calls[0].body.to, undefined, 'sent without to: the server picks');
  assert.equal(s.flag.on(), true);
  assert.match(s.q('.flagError').textContent, /Pick who gets it/);
  assert.deepEqual(s.menu(), ['', 's:aaaaaaaa-1111']);
  assert.equal(s.q('.flagSend').disabled, false);
});
