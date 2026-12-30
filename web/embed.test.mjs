// Tests for the embedded view. Run: node web/embed.test.mjs
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const { isEmbed, mount } = await import('./embed.js');

let failures = 0;
function test(name, fn) {
  try { fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.message}`); }
}

const QUERIES = ['?embed=1', '?embed=1&follow=active', '?target=avd:x&embed', '?embedded=1', '?follow=embed', '?peek=1', ''];

test('isEmbed reads the query parameter alone', () => {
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

test('the prepaint agrees with isEmbed, and adds the peek class too', () => {
  assert.ok(prepaint, 'no prepaint block names ?embed');
  for (const q of QUERIES) {
    const want = isEmbed(q) ? ['embed', 'peek'] : q === '?peek=1' ? ['peek'] : [];
    assert.deepEqual(classesFor(q), want, q);
  }
});

test('the mount stub leaves the window alone', () => {
  const win = new Proxy({}, { get(_, k) { throw new Error(`touched window.${String(k)}`); } });
  assert.equal(mount(win, {}).active, false);
});

if (failures) { console.log(`${failures} failed`); process.exit(1); }
