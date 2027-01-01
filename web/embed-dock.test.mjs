import assert from 'node:assert/strict';
import test from 'node:test';
import { hostHasTool, dockFocus } from './embed-dock.js';

test('the dock leaves Flag, Inspect and Capture to a host that said it has them', () => {
  const all = ['flag', 'inspect', 'capture', 'home', 'rotate', 'keyboard', 'takeover'];
  const left = (hostActions) => all.filter((name) => !hostHasTool(name, hostActions));
  assert.deepEqual(left(true), ['home', 'rotate', 'keyboard', 'takeover']);
  for (const no of [false, undefined, null, 1, 'true']) assert.deepEqual(left(no), all);
});

test('focus goes from a hidden dock button to Capture, or the first tool that can hold it', () => {
  const tools = { flag: {}, capture: {}, home: { disabled: true }, rotate: {} };
  assert.equal(dockFocus(tools), tools.capture);
  tools.flag.hidden = tools.capture.hidden = true;
  assert.equal(dockFocus(tools), tools.rotate);
  tools.rotate.disabled = true;
  assert.equal(dockFocus(tools), null);
});
