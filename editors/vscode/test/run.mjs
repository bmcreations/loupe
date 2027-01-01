// Tests for the editor extension. Run: node editors/vscode/test/run.mjs
import test from 'node:test';
import vm from 'node:vm';
import { setImmediate } from 'node:timers/promises';
import { chmodSync, mkdtempSync, mkdirSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';

const root = new URL('../../../', import.meta.url);
const readJSON = (path) => JSON.parse(readFileSync(new URL(path, root), 'utf8'));
const manifest = readJSON('editors/vscode/package.json');
const bridge = readJSON('testdata/embed/messages.json');
const extension = createRequire(import.meta.url)('../extension.js');

const client = createRequire(import.meta.url)('../client.js');

test('the manifest contributes exactly the views the code names', () => {
  const { views, viewsContainers } = manifest.contributes;
  assert.deepEqual(Object.values(views).flat().map((v) => v.id), [...extension.VIEW_IDS]);
  const containers = Object.values(viewsContainers).flat().map((c) => c.id);
  assert.deepEqual(Object.keys(views).sort(), containers.sort());
});

test('development loads the shared SDK directly without installing dependencies', () => {
  const require = createRequire(import.meta.url);
  assert.equal(require('../sdk'), require('../../../sdk/embed'));
  for (const key of ['dependencies', 'devDependencies']) assert.equal(manifest[key], undefined, key);
  assert.deepEqual(Object.keys(manifest.scripts), ['vscode:prepublish']);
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
  'loupe.likelySource': ['desc', 'id', 'parentId', 'text', 'type'],
  'loupe.flagRaised': ['flagId', 'target', 'type'],
};

test('every bridge message kept has exactly its defined fields', () => {
  const kept = [...bridge.hostToView, ...bridge.viewToHost].filter((c) => c.want !== null);
  for (const { name, want } of kept) {
    // A hello says likelySource only when the host can search.
    const fields = Object.keys(want).filter((key) => !(want.type === 'loupe.hello' && key === 'likelySource'));
    assert.deepEqual(fields.sort(), FIELDS[want.type], name);
  }
  assert.deepEqual([...new Set(kept.map((c) => c.want.type))].sort(), Object.keys(FIELDS).sort());
});

test('view messages and origin checks match the shared bridge vectors', () => {
  for (const { name, data, want } of bridge.viewToHost) {
    assert.deepEqual(extension.parseViewMessage(data), want, name);
  }
  const frame = {};
  for (const { name, source, origin, accept } of bridge.hostAccepts) {
    const event = { source: source === 'frame' ? frame : {}, origin };
    assert.equal(extension.acceptsViewEvent(event, frame, bridge.loupeOrigin), accept, name);
  }
  for (const file of ['C:\\tmp\\Foo.kt', '../foo', 'x/../foo', 'foo//bar', 'file:foo', '*', '{a,b}', '[a]*', '?']) {
    assert.equal(extension.parseViewMessage({ type: 'loupe.openSource', file, line: 1 }), null, file);
  }
  const state = bridge.viewToHost.find(c => c.data?.claim);
  const claim = { ...state.data.claim, extra: 'drop' };
  assert.deepEqual(extension.parseViewMessage({ ...state.data, claim }), state.want);
});

const token = 'dummy-host-only';
const code = 'ABCD-EFGH-JKLM';
const server = 'http://127.0.0.1:18472';
const nonce = html => html.slice(html.indexOf('<script nonce=')).match(/[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}/)[0];
const ready = bridge.viewToHost[0].data;
const noop = () => {};
const disposable = { dispose: noop };

async function editor(t, options = {}) {
  const events = {};
  const register = key => fn => {
    events[key] = fn;
    return { dispose: () => delete events[key] };
  };
  const view = {
    visible: true, onDidDispose: register('dispose'), onDidChangeVisibility: register('visibility'),
    webview: { onDidReceiveMessage: register('receive') },
  };
  const calls = [], logs = [], copied = [], opened = [], notices = [];
  const providers = new Map();
  const settings = { url: server, tokenFile: '/unused', follow: 'active', ...options.settings };
  const vscode = {
    version: options.version || '1.151.1',
    commands: {
      getCommands: async () => options.commands || ['workbench.view.extension.loupe'],
      executeCommand: (...args) => calls.push(args),
      registerCommand: (name, fn) => register(name)(fn),
    },
    window: {
      createOutputChannel: () => ({ appendLine: line => logs.push(line), show: () => logs.push('shown'), dispose: noop }),
      registerWebviewViewProvider(id, provider, opts) {
        assert.equal(opts.webviewOptions.retainContextWhenHidden, false);
        providers.set(id, provider);
        return disposable;
      },
      showTextDocument: (...args) => opened.push(args),
      showInformationMessage: text => notices.push(text),
    },
    workspace: {
      getConfiguration: () => ({ get: key => settings[key] }),
      onDidChangeConfiguration: register('config'),
    },
    env: { clipboard: { writeText: text => copied.push(text) } },
    Range: class { constructor(...coords) { this.coords = coords; } },
    Uri: { joinPath: (base, ...parts) => ({ ...base, fsPath: path.join(base.fsPath, ...parts) }) },
  };
  const subscriptions = [];
  t.after(async () => { for (const sub of subscriptions) await sub.dispose(); });
  await extension.activate({ subscriptions }, vscode);
  assert.deepEqual([...providers.keys()], extension.VIEW_IDS);
  const [provider, fallback] = providers.values();
  assert.equal(provider, fallback);
  return {
    events, calls, view, settings, logs, copied, opened, notices, ...vscode,
    resolve: () => provider.resolveWebviewView(view),
    send: data => events.receive({ nonce: nonce(view.webview.html), ...data }),
  };
}

test('startup selects the secondary container only on a supporting host', async t => {
  const { views, configuration } = manifest.contributes;
  assert.ok(manifest.activationEvents.includes('onStartupFinished'));
  assert.equal(views.loupe[0].when, '!loupe.legacyHost');
  assert.equal(views.loupeSidebar[0].when, 'loupe.legacyHost');
  for (const key of ['url', 'tokenFile']) assert.equal(configuration.properties['loupe.' + key].scope, 'machine');
  for (const [version, legacy, commands] of [
    ['1.99.0', true], ['1.105.9', true], ['1.106.0', false], ['1.107.0', false],
    ['1.151.0', false], ['1.151.1', false], ['1.151.1', true, []],
  ]) {
    const { calls } = await editor(t, { version, commands });
    assert.deepEqual(calls, [['setContext', 'loupe.legacyHost', legacy]]);
  }
});

// Every request stays in this process. The only token in the fixture is a dummy.
function network(t, options = {}) {
  const env = process.env;
  process.env = Object.create(env);
  process.env.LOUPE_TOKEN = token;
  t.after(() => { process.env = env; });
  const requests = [];
  t.mock.method(globalThis, 'fetch', async (url, init) => {
    requests.push({ url, ...init });
    const { pathname } = new URL(url);
    if (pathname === '/healthz') {
      if (options.down || url.startsWith('https://localhost:')) {
        throw new TypeError('unavailable', { cause: { code: options.failure || 'ECONNREFUSED' } });
      }
      return Response.json({ ok: true });
    }
    if (pathname === '/api/version') return Response.json({ capabilities: options.caps ?? ['embed', 'embedOnlyCodes'] });
    if (pathname === '/api/pairings') {
      await options.waitForCode;
      return Response.json({ id: 'fixture', code: options.code ?? code }, { status: 201 });
    }
    if (pathname === '/api/pairings/fixture' && init.method === 'DELETE') return Response.json({ ok: true });
    if (pathname === '/api/flags') {
      if (options.pages?.length) return Response.json(await options.pages.shift());
      return new Promise((_, reject) => init.signal.addEventListener('abort', () => reject(new Error()), { once: true }));
    }
    throw new Error('Unexpected route');
  });
  return requests;
}

test('stopped needs one explicit start, checks capabilities, and keeps credentials in the host', async t => {
  const options = { down: true };
  const requests = network(t, options);
  const start = t.mock.method(client, 'start', async () => { options.down = false; });
  t.mock.method(client, 'findBinary', async () => '/mock/loupe');
  const { view, send, resolve, logs, events } = await editor(t);
  await resolve();
  assert.match(view.webview.html, /Start Loupe/);
  assert.equal(start.mock.callCount(), 0);
  const starting = send({ type: 'start' });
  assert.match(view.webview.html, /data-state="starting"/);
  await send({ type: 'start' });
  await starting;
  assert.deepEqual(start.mock.calls.map(c => c.arguments), [['/mock/loupe', server]]);
  const { html, options: webOptions } = view.webview;
  assert.deepEqual(webOptions, { enableScripts: true, localResourceRoots: [] });
  assert.ok(html.includes(server + '/pair?embed=1&amp;follow=active#code=' + code));
  assert.ok(html.includes(`default-src 'none'; frame-src ${server}; script-src 'nonce-`));
  assert.ok(!html.includes(token));
  assert.deepEqual(logs, []);
  assert.deepEqual(requests.map(r => new URL(r.url).pathname),
    ['/healthz', '/healthz', '/api/version', '/api/pairings', '/api/flags']);
  for (const r of requests) {
    assert.equal(r.redirect, 'error');
    assert.ok(!r.url.includes(token));
    assert.equal(r.headers?.Authorization, r.url.endsWith('/healthz') ? undefined : 'Bearer ' + token);
  }
  const pairing = requests[3];
  assert.equal(pairing.method, 'POST');
  const body = JSON.parse(pairing.body);
  assert.match(body.label, /^vscode:.+/);
  assert.deepEqual(body, { label: body.label, embedOnly: true, ttlSeconds: 120 });
  await send({ ...ready, nonce: nonce(html) });
  view.visible = false;
  events.visibility();
  view.visible = true;
  events.visibility();
  assert.ok(view.webview.html.includes(server + '/?embed=1&amp;follow=active'));
  assert.ok(!view.webview.html.includes(code));
  assert.equal(requests.filter(r => r.method === 'POST').length, 1);
  await events.dispose();
  assert.ok(requests.find(r => r.url.includes('/flags')).signal.aborted);
  assert.equal(requests.at(-1).method, 'DELETE');
  assert.equal(requests.at(-1).url, server + '/api/pairings/fixture');
});

test('Retry detects an installation or an externally started server without starting Loupe', async t => {
  const options = { down: true };
  network(t, options);
  let binary;
  t.mock.method(client, 'findBinary', async () => binary);
  const start = t.mock.method(client, 'start', noop);
  const { resolve, view, send } = await editor(t);
  await resolve();
  assert.match(view.webview.html, /Install Loupe.*id="retry"/);
  binary = '/mock/loupe';
  await send({ type: 'retry' });
  assert.match(view.webview.html, /Start Loupe.*id="retry"/);
  options.down = false;
  await send({ type: 'retry' });
  assert.match(view.webview.html, /data-state="ready"/);
  assert.equal(start.mock.callCount(), 0);
});

test('no binary shows install and failed starts show a sanitized log', async t => {
  network(t, { down: true });
  let binary;
  t.mock.method(client, 'findBinary', async () => binary);
  t.mock.method(client, 'start', async () => { throw new Error(token); });
  const { view, resolve, logs, send } = await editor(t);
  await resolve();
  assert.match(view.webview.html, /href="https:.*Install Loupe/);
  binary = '/mock/loupe';
  await resolve();
  await send({ type: 'start' });
  assert.match(view.webview.html, /Show log/);
  await send({ type: 'log' });
  assert.equal(logs.at(-1), 'shown');
  assert.ok(![...logs, view.webview.html].join('').includes(token));
});

test('outdated servers never mint if either capability is missing', async t => {
  const options = {};
  const requests = network(t, options);
  const { view, resolve } = await editor(t);
  for (const caps of [[], ['embed'], ['embedOnlyCodes'], 'embed embedOnlyCodes']) {
    options.caps = caps;
    await resolve();
    assert.match(view.webview.html, /Update loupe to use this view/);
  }
  assert.ok(!requests.some(r => r.method === 'POST'));
});

test('auto probes TLS first, allows loopback HTTP and refuses certificate failures and unsafe settings', async t => {
  const options = { failure: 'ERR_SSL_WRONG_VERSION_NUMBER' };
  const requests = network(t, options);
  const { settings, resolve, view, events } = await editor(t, { settings: { url: '' } });
  await resolve();
  assert.deepEqual(requests.slice(0, 2).map(r => r.url), ['https://localhost:18456/healthz', 'http://127.0.0.1:18456/healthz']);
  assert.match(view.webview.html, /data-state="ready"/);
  await events.dispose();
  options.failure = 'CERT_HAS_EXPIRED';
  requests.length = 0;
  for (const url of ['', 'http://example.org', 'https://localhost/?token=dummy', 'https://user@example.org']) {
    settings.url = url;
    await resolve();
    assert.match(view.webview.html, /data-state="error"/);
  }
  assert.equal(requests.length, 1);
  assert.equal(requests[0].headers, undefined);
});

function runWebview(html) {
  const sent = [], forwarded = [], events = {};
  const listen = (name, fn) => { events[name] = fn; };
  const colors = {};
  const picker = {
    replaceChildren(...options) { this.options = options; },
    get value() { return this.options[this.selectedIndex].value; },
    select(index) { this.selectedIndex = index; this.onchange(); },
  };
  const frame = {
    contentWindow: { postMessage: (...args) => sent.push(args) },
    src: html.match(/<iframe .*?src="([^"]+)"/)[1].replaceAll('&amp;', '&'), addEventListener: listen,
  };
  vm.runInNewContext(html.match(/<script nonce="[^"]+">([\s\S]+)<\/script>/)[1], {
    acquireVsCodeApi: () => ({ postMessage: msg => forwarded.push(msg) }),
    document: { body: {}, documentElement: {}, querySelector: key => key === 'iframe' ? frame : picker },
    window: { addEventListener: listen },
    Option: class { constructor(text, value) { Object.assign(this, { text, value }); } },
    getComputedStyle: () => ({ getPropertyValue: key => colors[key] || '' }),
    MutationObserver: class {
      constructor(fn) { this.fn = fn; }
      observe() { events.theme = this.fn; }
      disconnect() { delete events.theme; }
    },
    URL, setInterval: noop, setTimeout: noop, clearInterval: noop, clearTimeout: noop,
  });
  events.load();
  const receive = (data, overrides) => events.message({ origin: server, source: frame.contentWindow, data, ...overrides });
  return { sent, forwarded, events, frame, receive, picker, colors };
}

test('webview script checks source, origin and hello nonce before forwarding typed messages', async t => {
  network(t);
  const follow = bridge.hostToView.find(c => c.want?.mode?.startsWith('session:')).want;
  const { resolve, view } = await editor(t, { settings: { follow: follow.mode } });
  await resolve();
  const { html } = view.webview;
  const { sent, forwarded, events, frame } = runWebview(html);
  const hello = { type: 'loupe.hello', v: 1, nonce: nonce(html) };
  assert.deepEqual(structuredClone(sent), [[hello, server]]);
  const event = { origin: server, source: frame.contentWindow, data: { ...ready, nonce: hello.nonce } };
  const source = { type: 'loupe.openSource', file: 'Foo.kt', line: 42 };
  events.message({ ...event, data: source });
  events.message({ ...event, origin: 'https://example.org' });
  events.message({ ...event, source: {} });
  events.message({ ...event, data: ready });
  assert.deepEqual(forwarded, []);
  events.message(event);
  events.message(event);
  assert.deepEqual(structuredClone(sent), [[hello, server], [{ ...follow, v: 1, nonce: hello.nonce }, server]]);
  events.message({ ...event, data: { ...source, token, code } });
  assert.deepEqual(structuredClone(forwarded), [event.data, source]);
});

test('the webview follows, pins and resumes from one picker and sends VS Code theme changes', async t => {
  network(t);
  const { resolve, view } = await editor(t);
  await resolve();
  const { html } = view.webview;
  const { sent, forwarded, picker, colors, receive, events } = runWebview(html);
  const envelope = { v: 1, nonce: nonce(html) };
  const state = {
    type: 'loupe.state', target: 'a', label: 'A', paused: false, follow: 'active', claim: null, state: 'streaming',
    targets: [{ id: 'a', name: 'Phone' }, { id: 'b', name: '<Tablet>', token }, null, { id: '', name: 'Invalid' }],
  };
  receive(state);
  assert.ok(picker.hidden);
  colors['--vscode-sideBar-background'] = ' #333 ';
  colors['--vscode-foreground'] = 'rgb(255, 255, 255)';
  receive({ ...ready, ...envelope, capabilities: ['follow', 'targets', 'theme'] });
  const theme = { bg: '#333', fg: 'rgb(255, 255, 255)' };
  assert.deepEqual(structuredClone(sent.at(-1)), [{ ...envelope, type: 'loupe.theme', theme }, server]);
  colors['--vscode-sideBar-background'] = '#444';
  events.theme();
  assert.deepEqual(structuredClone(sent.at(-1)), [{ ...envelope, type: 'loupe.theme', theme: { ...theme, bg: '#444' } }, server]);
  receive(state, { origin: 'https://example.org' });
  assert.ok(picker.hidden);
  receive(state);
  assert.ok(!picker.hidden);
  assert.equal(forwarded.at(-1).targets, undefined);
  assert.deepEqual(picker.options.map(o => o.text), ['Following · Phone', 'Phone', '<Tablet>']);
  assert.equal(picker.value, '');
  picker.select(2);
  assert.deepEqual(structuredClone(sent.at(-1)), [{ ...envelope, type: 'loupe.selectTarget', target: 'b' }, server]);
  receive({ ...state, paused: true, target: 'b' });
  assert.equal(picker.value, 'b');
  assert.equal(picker.options[0].text, 'Resume following');
  receive({ ...state, paused: true, targets: [] });
  assert.ok(!picker.hidden);
  assert.ok(picker.options[picker.selectedIndex].disabled);
  picker.select(0);
  assert.deepEqual(structuredClone(sent.at(-1)), [{ ...envelope, type: 'loupe.selectTarget', target: null }, server]);

  events.load();
  assert.equal(events.theme, undefined);
  receive({ ...ready, ...envelope });
  receive(state);
  assert.ok(picker.hidden);
  assert.deepEqual(structuredClone(sent.at(-1)), [{ ...envelope, type: 'loupe.follow', mode: 'active' }, server]);

  events.load();
  receive({ ...ready, ...envelope, capabilities: ['targets'] });
  receive(state);
  assert.equal(sent.at(-1)[0].type, 'loupe.hello');
  assert.deepEqual(picker.options.map(o => o.value), ['a', 'b']);
  assert.equal(picker.value, 'a');
});

test('only a signed-in actions viewer can offer a bounded PNG for an explicit local save', async t => {
  network(t);
  const { resolve, view, send, window, workspace, Uri, logs, notices } = await editor(t);
  await resolve();
  const { html } = view.webview;
  const { receive, forwarded, events } = runWebview(html);
  const png = 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=';
  const capture = {
    type: 'loupe.captured', v: 1, nonce: nonce(html), target: '../../private',
    width: 1, height: 1, dataUrl: 'data:image/png;base64,' + png,
  };
  const dialogs = [], saves = [];
  let choice;
  Uri.file = fsPath => ({ scheme: 'file', fsPath });
  window.showSaveDialog = options => { dialogs.push(options); return choice; };
  workspace.fs = { writeFile: (...args) => saves.push(args) };
  receive(capture);
  await send(capture);
  receive({ ...ready, nonce: capture.nonce });
  await send(forwarded.at(-1));
  receive(capture);
  await send(capture);
  events.load();
  receive({ ...ready, nonce: capture.nonce, capabilities: ['actions'] });
  await send(forwarded.at(-1));
  receive(capture, { source: {} });
  receive(capture, { origin: 'https://example.org' });
  for (const bad of [
    { nonce: 'wrong' }, { v: 2 }, { width: 0 }, { height: 1.5 }, { width: 1e9 },
    { dataUrl: 'data:image/jpeg;base64,' + png }, { dataUrl: capture.dataUrl + '!!!!' },
    { dataUrl: capture.dataUrl + 'A'.repeat(32 * 1024 * 1024) },
  ]) {
    receive({ ...capture, ...bad });
    await send({ ...capture, ...bad });
  }
  assert.deepEqual(forwarded.map(m => m.type), ['loupe.ready', 'loupe.ready']);
  await send({ ...capture, width: 2 });
  await send({ ...capture, dataUrl: capture.dataUrl.replace('iVBO', 'AAAA') });
  assert.deepEqual(dialogs, []);
  receive({ ...capture, token, path: '/tmp/unsolicited.png' });
  assert.deepEqual(structuredClone(forwarded.at(-1)), capture);
  await send(forwarded.at(-1));
  assert.equal(dialogs.length, 1);
  assert.equal(path.basename(dialogs[0].defaultUri.fsPath), 'loupe.png');
  choice = { scheme: 'vscode-remote', fsPath: '/remote.png' };
  await send(capture);
  choice = Uri.file('/local.txt');
  await send(capture);
  assert.deepEqual(saves, []);
  choice = Uri.file('/chosen.png');
  await Promise.all([send(capture), send(capture)]);
  assert.deepEqual(saves, [[choice, Buffer.from(png, 'base64')]]);
  workspace.fs.writeFile = () => { throw new Error(capture.dataUrl); };
  await send(capture);
  assert.equal(notices.at(-1), 'Could not save the Loupe capture.');
  assert.deepEqual(logs, []);
});

test('source jumps stay in the workspace, offer a pick and open the one-based line', async t => {
  network(t);
  const root = mkdtempSync(path.join(tmpdir(), 'loupe-view-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const uri = file => ({ scheme: 'file', fsPath: path.join(root, file) });
  for (const dir of ['a', 'b', 'outside']) {
    mkdirSync(uri(dir).fsPath);
    writeFileSync(uri(dir + '/Foo.kt').fsPath, '');
  }
  symlinkSync(uri('outside').fsPath, uri('a/link').fsPath);
  const { resolve, view, send, window, workspace, opened, notices } = await editor(t);
  await resolve();
  let results = [uri('a/Foo.kt')];
  const queries = [];
  workspace.findFiles = (...args) => { queries.push(args); return results; };
  workspace.asRelativePath = item => path.relative(root, item.fsPath);
  workspace.getWorkspaceFolder = item => ({ uri: uri(workspace.asRelativePath(item)[0]) });
  const source = { type: 'loupe.openSource', file: 'Foo.kt', line: 42 };
  await send(source);
  await send({ ...ready, nonce: nonce(view.webview.html) });
  await send({ ...source, file: '/Foo.kt' });
  assert.deepEqual(queries, []);
  await send(source);
  assert.deepEqual(queries[0], ['**/Foo.kt', '**/{node_modules,build,.gradle,DerivedData}/**', 5]);
  assert.deepEqual(opened[0][1].selection.coords, [41, 0, 41, 0]);
  results.push(uri('b/Foo.kt'));
  window.showQuickPick = choices => choices[1];
  await send(source);
  assert.deepEqual(opened[1][0], results[1]);
  window.showQuickPick = noop;
  await send(source);
  results = [uri('a/link/Foo.kt')];
  await send(source);
  assert.equal(opened.length, 2);
  assert.deepEqual(notices, ['No Foo.kt in this workspace']);
});

test('a React component\'s path opens at its line, not at a namesake elsewhere', async t => {
  network(t);
  const root = mkdtempSync(path.join(tmpdir(), 'loupe-view-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const file = path.join(root, 'src', 'components', 'TipCard.tsx');
  mkdirSync(path.dirname(file), { recursive: true });
  writeFileSync(file, '');
  const { resolve, view, send, workspace, opened } = await editor(t);
  await resolve();
  await send({ ...ready, nonce: nonce(view.webview.html) });
  let glob;
  workspace.findFiles = pattern => { glob = pattern; return [{ scheme: 'file', fsPath: file }]; };
  workspace.asRelativePath = item => path.relative(root, item.fsPath);
  workspace.getWorkspaceFolder = () => ({ uri: { scheme: 'file', fsPath: root } });
  await send({ type: 'loupe.openSource', file: 'src/components/TipCard.tsx', line: 12 });
  assert.equal(glob, '**/src/components/TipCard.tsx');
  assert.equal(opened[0][0].fsPath, file);
  assert.deepEqual(opened[0][1].selection.coords, [11, 0, 11, 0]);
});

test('remote source jumps match the workspace URI and search for literal route brackets', async t => {
  network(t);
  const { resolve, view, send, workspace, opened } = await editor(t);
  await resolve();
  await send({ ...ready, nonce: nonce(view.webview.html) });
  const root = { scheme: 'vscode-remote', authority: 'ssh-remote+dev', path: '/project' };
  const match = { ...root, path: '/project/app/[id].tsx' };
  workspace.getWorkspaceFolder = () => ({ uri: root });
  workspace.asRelativePath = uri => uri.path;
  let glob;
  workspace.findFiles = pattern => {
    glob = pattern;
    return [
      { ...match, authority: 'ssh-remote+other' }, { ...match, scheme: 'file' },
      { ...match, path: '/project-other/app/[id].tsx' }, { ...match, path: '/project/../app/[id].tsx' }, match,
    ];
  };
  await send({ type: 'loupe.openSource', file: 'app/[id].tsx', line: 8 });
  assert.equal(glob, '**/app/[[]id[]].tsx');
  assert.deepEqual(opened.map(([uri]) => uri), [match]);
});

test('retained flags stay copyable and only new flags count toward the badge', async t => {
  const retained = { id: 1, target: 'sim:Test', width: 800, height: 1200, start: { screenshot: '/ignored?token=' + token } };
  const node = { class: 'Button', id: 'next', text: 'Next', desc: 'Continue', bounds: [5, 6, 10, 20] };
  const flag = {
    id: 2, target: 'avd:Test', note: 'Check the label', width: 1080, height: 1920,
    region: { x: 3, y: 4, width: 20, height: 30 }, regionNodes: [{ ...node, value: token }, { text: 'Back' }],
    start: { screenshot: '/api/flags/shot?id=2&which=start' }, delivery: { output: code },
  };
  const requests = network(t, { pages: [
    { rev: 1, flags: [retained] },
    { rev: 3, flags: [retained, flag] },
  ] });
  const { resolve, view, events, copied, window } = await editor(t);
  await resolve();
  await setImmediate();
  assert.deepEqual(requests.filter(r => r.url.includes('/flags')).map(r => r.url),
    [server + '/api/flags', ...[1, 3].map(rev => server + '/api/flags?after=' + rev + '&waitMs=25000')]);
  assert.equal(view.badge.value, 1);
  window.showQuickPick = choices => choices[1];
  await events['loupe.copyFlag']();
  assert.equal(copied[0], [
    'Loupe flag #1 on sim:Test', 'Whole screen', 'Screen size 800 × 1200 px',
    'Screenshot (Loupe authentication required) ' + server + '/api/flags/shot?id=1&which=start',
  ].join('\n'));
  assert.equal(view.badge.value, 1);
  window.showQuickPick = choices => choices[0];
  await events['loupe.copyFlag']();
  assert.equal(copied[1], [
    'Loupe flag #2 on avd:Test', 'Check the label', 'Region at (3, 4), 20 × 30 px', 'Screen size 1080 × 1920 px',
    'UI node ' + JSON.stringify(node), 'UI node {"text":"Back"}',
    'Screenshot (Loupe authentication required) ' + server + '/api/flags/shot?id=2&which=start',
  ].join('\n'));
  assert.equal(view.badge, undefined);
});

test('a first flag after an empty snapshot counts once even when capture finishes after copy', async t => {
  let finish;
  const capture = new Promise(resolve => { finish = resolve; });
  const flag = { id: 1, target: 'sim:Test' };
  const requests = network(t, { pages: [
    { rev: 0, flags: [] }, { rev: 1, flags: [{ ...flag, start: { pending: true } }] }, capture,
  ] });
  const { resolve, view, events, copied } = await editor(t);
  await resolve();
  await setImmediate();
  assert.ok(requests.some(r => r.url === server + '/api/flags?after=0&waitMs=25000'));
  assert.equal(view.badge.value, 1);
  await events['loupe.copyFlag']();
  assert.match(copied[0], /Screenshot pending .*\/api\/flags\/shot\?id=1&which=start/);
  assert.equal(view.badge, undefined);
  finish({ rev: 2, flags: [{ ...flag, start: { screenshotError: token } }] });
  await setImmediate();
  assert.equal(view.badge, undefined);
  await events['loupe.copyFlag']();
  assert.equal(copied[1], 'Loupe flag #1 on sim:Test\nWhole screen\nScreenshot unavailable');
});

test('closing during a mint withdraws its result before the replacement can mint', async t => {
  let finish;
  const waitForCode = new Promise(resolve => { finish = resolve; });
  const requests = network(t, { waitForCode });
  const { resolve, view, events } = await editor(t);
  const original = resolve();
  await setImmediate();
  assert.equal(requests.at(-1).method, 'POST');
  events.dispose();
  const replacement = resolve();
  await setImmediate();
  assert.equal(requests.filter(r => r.method === 'POST').length, 1);
  finish();
  await Promise.all([original, replacement]);
  assert.deepEqual(requests.filter(r => r.method).map(r => r.method), ['POST', 'DELETE', 'POST']);
  assert.match(view.webview.html, /data-state="ready"/);
  assert.equal(requests.filter(r => r.url.includes('/flags')).length, 1);
});

test('file credentials stay out of the document and an invalid pairing response fails closed', async t => {
  const options = {};
  const requests = network(t, options);
  process.env.LOUPE_TOKEN = '';
  const dir = mkdtempSync(path.join(tmpdir(), 'loupe-token-test-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const tokenFile = path.join(dir, 'fixture');
  writeFileSync(tokenFile, token + '\n');
  const { resolve, view, logs } = await editor(t, { settings: { tokenFile } });
  await resolve();
  assert.equal(requests[1].headers.Authorization, 'Bearer ' + token);
  assert.match(view.webview.html, /data-state="ready"/);
  assert.ok(!view.webview.html.includes(token));
  options.code = token;
  await resolve();
  assert.match(view.webview.html, /data-state="error"/);
  assert.ok(![view.webview.html, ...logs].join('').includes(token));
});

// The hello the webview posts into the frame.
function helloFrom(html) {
  return runWebview(html).sent[0][0];
}

test('likely source is offered only for a local folder and a loupe that has the command', async t => {
  network(t);
  let supported = true;
  const find = t.mock.method(client, 'findBinary', async () => '/mock/loupe');
  t.mock.method(client, 'likelySupport', async () => supported);
  const { resolve, view, workspace } = await editor(t);
  for (const folders of [undefined, [], [{ uri: { scheme: 'vscode-remote', path: '/project' } }]]) {
    workspace.workspaceFolders = folders;
    await resolve();
    assert.equal(helloFrom(view.webview.html).likelySource, undefined);
  }
  assert.equal(find.mock.callCount(), 0);
  workspace.workspaceFolders = [{ uri: { scheme: 'file', fsPath: tmpdir() } }];
  await resolve();
  assert.equal(helloFrom(view.webview.html).likelySource, true);
  supported = false;
  await resolve();
  assert.equal(helloFrom(view.webview.html).likelySource, undefined);
});

test('likely source opens one hit, lists several, says when there are none and stays in the workspace', async t => {
  network(t);
  const root = mkdtempSync(path.join(tmpdir(), 'loupe-likely-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const uri = file => ({ scheme: 'file', fsPath: path.join(root, file) });
  for (const dir of ['app', 'outside']) {
    mkdirSync(uri(dir).fsPath);
    writeFileSync(uri(dir + '/View.swift').fsPath, '');
  }
  symlinkSync(uri('outside').fsPath, uri('app/link').fsPath);
  let answer = { hits: [], partial: false };
  t.mock.method(client, 'findBinary', async () => '/mock/loupe');
  t.mock.method(client, 'likelySupport', async () => true);
  const search = t.mock.method(client, 'likelySource', async () => {
    if (answer instanceof Error) throw answer;
    return answer;
  });
  const { resolve, view, send, window, workspace, opened, notices, logs } = await editor(t);
  workspace.workspaceFolders = [{ uri: uri('app') }];
  workspace.asRelativePath = item => path.relative(root, item.fsPath);
  workspace.getWorkspaceFolder = () => ({ uri: uri('app') });
  const picks = [];
  window.showQuickPick = (choices, options) => { picks.push({ choices, options }); return choices.at(-1); };
  await resolve();

  const node = { type: 'loupe.likelySource', id: '', text: 'Save', desc: '', parentId: 'form' };
  await send(node);
  await send({ ...ready, nonce: nonce(view.webview.html) });
  await send({ type: 'loupe.likelySource', parentId: 'form' });
  await send({ type: 'loupe.likelySource', text: ['Save'] });
  assert.equal(search.mock.callCount(), 0, 'nothing before sign-in, nothing for a malformed message');

  const hit = { file: 'View.swift', line: 12, why: '"Save"' };
  answer = { hits: [hit], partial: false };
  await send(node);
  assert.deepEqual(search.mock.calls[0].arguments, ['/mock/loupe', uri('app').fsPath, node]);
  assert.deepEqual(opened[0][0], uri('app/View.swift'));
  assert.deepEqual(opened[0][1].selection.coords, [11, 0, 11, 0]);
  assert.deepEqual(picks, []);
  assert.deepEqual(notices, ['Likely source (a guess): app/View.swift:12']);

  answer = { hits: [hit, { ...hit, line: 30 }], partial: false };
  await send(node);
  assert.deepEqual(picks[0].choices.map(c => c.label), ['app/View.swift:12', 'app/View.swift:30']);
  assert.equal(picks[0].options.title, 'Likely source (a guess)');
  assert.deepEqual(opened[1][1].selection.coords, [29, 0, 29, 0]);

  answer = { hits: [hit], partial: true };
  window.showQuickPick = noop;
  await send(node);
  assert.equal(opened.length, 2, 'one hit of a cut search is asked about, not opened');

  answer = { hits: [], partial: false };
  await send(node);
  answer = { hits: [
    { file: '../outside/View.swift', line: 1 }, { file: uri('outside/View.swift').fsPath, line: 1 },
    { file: 'link/View.swift', line: 1 }, { file: 'View.swift', line: 0 },
  ], partial: true };
  await send(node);
  assert.equal(opened.length, 2);
  assert.deepEqual(notices.slice(1), ['No likely source found.', 'No likely source found before the search stopped.']);

  answer = new Error('Save ' + token);
  await send(node);
  assert.equal(notices.at(-1), 'Could not search for the likely source.');
  assert.deepEqual(logs, ['Could not search for the likely source.']);
});

test('the likely-source client sends the node on stdin and reads a binary without the command as unsupported',
  { skip: process.platform === 'win32' }, async t => {
    const dir = mkdtempSync(path.join(tmpdir(), 'loupe-cli-'));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const script = (name, body) => {
      const file = path.join(dir, name);
      writeFileSync(file, '#!/bin/sh\n' + body);
      chmodSync(file, 0o755);
      return file;
    };
    const current = script('current', `[ "$2" = -h ] && exit 0
[ "$*" = likely-source ] || exit 3
cat > stdin.json
echo '{"hits":[{"file":"View.swift","line":1,"why":"x"}],"partial":true}'
`);
    const old = script('old', 'exit 2\n');
    assert.equal(await client.likelySupport(current), true);
    assert.equal(await client.likelySupport(old), false);
    const node = { id: 'save', text: "it's $(x)", desc: '', parentId: '' };
    assert.deepEqual(await client.likelySource(current, dir, { type: 'loupe.likelySource', ...node }),
      { hits: [{ file: 'View.swift', line: 1, why: 'x' }], partial: true });
    assert.deepEqual(JSON.parse(readFileSync(path.join(dir, 'stdin.json'), 'utf8')), node);
    await assert.rejects(client.likelySource(old, dir, node));
    await assert.rejects(client.likelySource(script('junk', 'cat >/dev/null\necho "{}"\n'), dir, node));
  });
