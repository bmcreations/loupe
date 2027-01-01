import test from 'node:test';
import assert from 'node:assert/strict';
import loupeHostSDK from '../sdk/embed-host.js';

const { createLoupeEmbed } = loupeHostSDK();
const origin = 'https://loupe.example';
function setup(t, options = {}) {
  const sent = [];
  const win = new EventTarget();
  let seq = 0;
  win.crypto = { randomUUID: () => String(++seq) };
  const frame = Object.assign(new EventTarget(), {
    src: origin + '/?embed=1', ownerDocument: { defaultView: win },
    contentWindow: { postMessage: (msg, to) => { assert.equal(to, origin); sent.push(msg); } },
  });
  const client = createLoupeEmbed(frame, options);
  t.after(() => client.dispose());
  const load = () => frame.dispatchEvent(new Event('load'));
  const receive = (data, overrides) => win.dispatchEvent(Object.assign(new Event('message'), {
    data, source: frame.contentWindow, origin, ...overrides,
  }));
  load();
  const ready = { type: 'loupe.ready', v: 1, nonce: sent[0].nonce, capabilities: ['actions', 'theme', 'targets'] };
  return { client, sent, receive, ready, load };
}

test('the SDK binds commands to the current frame, origin, capabilities and nonce', t => {
  assert.throws(() => setup(t, { origin: '*' }), /origin/);
  const theme = { bg: '#111' };
  const { client, sent, receive, ready, load } = setup(t, { theme, hostActions: true });
  assert.equal(sent[0].hostActions, true);
  receive(ready, { origin: 'null' });
  receive(ready, { source: {} });
  receive({ ...ready, nonce: 'wrong' });
  assert.equal(client.action('inspect'), false);
  receive(ready);
  assert.deepEqual(sent[1], { type: 'loupe.theme', v: 1, nonce: ready.nonce, theme });
  assert.equal(client.follow('active'), false);
  assert.equal(client.action('inspect'), true);
  assert.equal(client.selectTarget(null), true);
  assert.deepEqual(sent.at(-1), { type: 'loupe.selectTarget', v: 1, nonce: ready.nonce, target: null });
  load();
  const next = sent.at(-1).nonce;
  assert.notEqual(next, ready.nonce);
  receive(ready);
  assert.equal(client.action('home'), false);
  receive({ ...ready, nonce: next });
  assert.equal(client.action('home'), true);
  assert.equal(sent.at(-1).nonce, next);
  client.dispose();
  const count = sent.length;
  load();
  assert.equal(sent.length, count);
  assert.equal(client.action('home'), false);
});

test('host-owned capture accepts only one current reply and state drops extra fields', t => {
  const { client, receive, ready } = setup(t, { hostActions: true });
  receive(ready);
  const captures = [];
  client.on('captured', msg => captures.push(msg));
  const png = { type: 'loupe.captured', nonce: ready.nonce, v: 1, target: 'a', dataUrl: 'data:image/png;base64,AAAA', width: 1, height: 1 };
  receive(png);
  assert.equal(captures.length, 0);
  client.action('capture');
  receive({ ...png, nonce: 'old' });
  receive(png);
  receive(png);
  assert.deepEqual(captures, [png]);
  const states = [];
  const off = client.on('state', msg => states.push(msg));
  const state = { type: 'loupe.state', follow: null, target: 'a', label: 'A', state: 'streaming',
    claim: null, paused: false, humanHeld: true, flagActive: false, inspectActive: true };
  receive({ ...state, targets: [{ id: 'a', name: 'A', claim: { agent: 'B', secret: true }, extra: 1 }] });
  off();
  receive(state);
  assert.deepEqual(states, [{ ...state, targets: [{ id: 'a', name: 'A', claim: { agent: 'B' } }] }]);
});
