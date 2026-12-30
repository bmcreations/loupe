// Tests for the editor extension. Run: node editors/vscode/test/run.mjs
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';

const root = new URL('../../../', import.meta.url);
const readJSON = (path) => JSON.parse(readFileSync(new URL(path, root), 'utf8'));
const manifest = readJSON('editors/vscode/package.json');
const bridge = readJSON('testdata/embed/messages.json');
const extension = createRequire(import.meta.url)('../extension.js');

let failures = 0;
function test(name, fn) {
  try { fn(); console.log(`  PASS ${name}`); }
  catch (err) { failures++; console.log(`  FAIL ${name}\n        ${err.message}`); }
}

test('the manifest contributes exactly the views the code names', () => {
  const { views, viewsContainers } = manifest.contributes;
  assert.deepEqual(Object.values(views).flat().map((v) => v.id), [...extension.VIEW_IDS]);
  const containers = Object.values(viewsContainers).flat().map((c) => c.id);
  assert.deepEqual(Object.keys(views).sort(), containers.sort());
});

test('there is nothing to install or build', () => {
  for (const key of ['dependencies', 'devDependencies', 'scripts']) assert.equal(manifest[key], undefined, key);
  assert.equal(manifest.main, './extension.js');
});

// The kept half of every bridge case: exactly these fields, so a secret has
// nowhere to ride.
const FIELDS = {
  'loupe.hello': ['nonce', 'type', 'v'],
  'loupe.follow': ['mode', 'type'],
  'loupe.ready': ['capabilities', 'nonce', 'type', 'v'],
  'loupe.state': ['claim', 'follow', 'label', 'paused', 'state', 'target', 'type'],
  'loupe.openSource': ['file', 'line', 'type'],
  'loupe.flagRaised': ['flagId', 'target', 'type'],
};

test('every bridge message kept has exactly its defined fields', () => {
  const kept = [...bridge.hostToView, ...bridge.viewToHost].filter((c) => c.want !== null);
  for (const { name, want } of kept) assert.deepEqual(Object.keys(want).sort(), FIELDS[want.type], name);
  assert.deepEqual([...new Set(kept.map((c) => c.want.type))].sort(), Object.keys(FIELDS).sort());
});

if (failures) { console.log(`${failures} failed`); process.exit(1); }
