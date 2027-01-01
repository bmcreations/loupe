import assert from 'node:assert/strict';
import test from 'node:test';
import { applyEmbedTheme } from './embed-theme.js';

test('changing the palette clears old overrides and restores the saved appearance', () => {
  const tokens = new Map();
  const style = { setProperty: (k, v) => tokens.set(k, v), removeProperty: k => tokens.delete(k) };
  const ctx = {
    fillRect() {},
    getImageData() { return { data: Array(3).fill(this.fillStyle === '#fff' ? 255 : 0) }; },
  };
  const doc = { documentElement: { style }, createElement: () => ({ getContext: () => ctx }) };
  const apply = theme => applyEmbedTheme(doc, theme, {
    appearance: 'auto', applyAppearance(root, mode) { root.mode = mode; },
  });
  apply({ bg: '#000', surface: '#444', accent: '#fff' });
  assert.equal(doc.documentElement.mode, 'dark');
  assert.equal(tokens.get('--embed-on-tint'), '#000');
  assert.equal(tokens.get('--background-secondary'), '#444');
  apply({ fg: '#000', accent: '#000' });
  assert.equal(doc.documentElement.mode, 'light');
  assert.equal(tokens.get('--embed-on-tint'), '#fff');
  assert.equal(tokens.has('--background-secondary'), false);
  apply({});
  assert.equal(doc.documentElement.mode, 'auto');
  assert.equal(tokens.size, 0);
});
