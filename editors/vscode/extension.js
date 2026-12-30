'use strict';

const { randomUUID } = require('node:crypto');
const { realpath } = require('node:fs/promises');
const path = require('node:path');
const { setTimeout: delay } = require('node:timers/promises');
const client = require('./client');
const { html, parseViewMessage, acceptsViewEvent } = require('./webview');

const VIEW_IDS = Object.freeze(['loupe.device', 'loupe.deviceSidebar']);
const STATES = Object.freeze(['noBinary', 'stopped', 'starting', 'outdated', 'ready', 'error']);

async function legacyHost({ version, commands }) {
  const [major, minor] = version.split('.').map(Number);
  if (!(major > 1 || (major === 1 && minor >= 106))) return true;
  // Some forks report a recent Code version but ignore secondarySidebar.
  const ids = await commands.getCommands(true);
  return !ids.includes('workbench.view.extension.loupe');
}

async function inWorkspace(workspace, uri) {
  const root = workspace.getWorkspaceFolder(uri)?.uri;
  if (uri.scheme !== 'file' || root?.scheme !== 'file') return false;
  try {
    const relative = path.relative(await realpath(root.fsPath), await realpath(uri.fsPath));
    return relative && !path.isAbsolute(relative) && relative.split(path.sep)[0] !== '..';
  } catch {
    return false;
  }
}

async function openSource(vscode, { file, line }) {
  const { workspace, window } = vscode;
  const matches = await workspace.findFiles('**/' + file, '**/{node_modules,build,.gradle,DerivedData}/**', 5);
  const choices = [];
  for (const uri of matches) {
    if (await inWorkspace(workspace, uri)) choices.push({ label: workspace.asRelativePath(uri, true), uri });
  }
  if (!choices.length) return window.showInformationMessage(`No ${file} in this workspace`);
  const picked = choices.length === 1 ? choices[0] : await window.showQuickPick(choices);
  if (!picked || !await inWorkspace(workspace, picked.uri)) return;
  await window.showTextDocument(picked.uri, { selection: new vscode.Range(line - 1, 0, line - 1, 0) });
}

class DeviceView {
  constructor(vscode, log) {
    this.vscode = vscode;
    this.log = log;
    this.label = 'vscode:' + randomUUID();
    this.flags = new Map();
  }

  resolveWebviewView(view) {
    this.dispose();
    this.view = view;
    view.webview.options = { enableScripts: true, localResourceRoots: [] };
    this.listeners = [
      view.onDidDispose(() => this.dispose()),
      view.webview.onDidReceiveMessage(msg => this.receive(msg)),
      view.onDidChangeVisibility(() => {
        // VS Code recreates the document on show. Replace the spent link
        // while hidden, without interrupting the stream during pairing.
        if (!view.visible && this.signedIn && this.url.hash) {
          this.url = new URL('/' + this.url.search, this.url);
          this.render('ready', this.url);
        }
      }),
    ];
    return this.load();
  }

  dispose() {
    this.controller?.abort();
    this.withdraw();
    for (const listener of this.listeners || []) listener.dispose();
    this.listeners = [];
    this.view = undefined;
    this.flags.clear();
    return this.cleanup;
  }

  // keepSession can sign the iframe in without spending the code.
  // Serialize cleanup with the next mint, including across view disposal.
  withdraw() {
    if (!this.pending) return;
    this.cleanup = this.pending.then(pair => pair.withdraw()).catch(() => {
      // A server that went away will expire the code after 120 seconds.
    });
    this.pending = undefined;
  }

  render(state, url) {
    this.state = state;
    this.nonce = randomUUID();
    this.signedIn = false;
    this.view.description = undefined;
    this.view.webview.html = html(state, this.nonce, url);
  }

  error(reason) {
    this.controller.abort();
    this.withdraw();
    this.log.appendLine(reason);
    this.render('error');
  }

  async load(start = false) {
    if (!this.view) return;
    this.controller?.abort();
    this.withdraw();
    this.controller = new AbortController();
    const { signal } = this.controller;
    this.flags.clear();
    this.updateBadge();
    const config = this.vscode.workspace.getConfiguration('loupe');
    let reason = 'Check loupe.url and the server certificate.';
    try {
      if (start) {
        this.render('starting');
        reason = 'loupe start failed. Check the Loupe service log.';
        await client.start(this.binary, this.origin);
      }
      const { origin, up } = await client.probe(config.get('url'), signal);
      if (signal.aborted) return;
      this.origin = origin;
      if (!up) {
        if (start) return this.error('Loupe did not respond after starting.');
        this.binary = await client.findBinary();
        if (!signal.aborted) this.render(this.binary ? 'stopped' : 'noBinary');
        return;
      }
      reason = 'Could not read the Loupe version. Check loupe.tokenFile or LOUPE_TOKEN.';
      const api = await client.connect(origin, config.get('tokenFile'), signal);
      if (signal.aborted) return;
      if (!api) return this.render('outdated');
      reason = 'Pairing failed. Check that the Loupe credential can pair devices.';
      await this.cleanup;
      if (signal.aborted) return;
      this.pending = api.pair(this.label);
      const { code } = await this.pending;
      if (signal.aborted) return;
      this.url = new URL('/pair?embed=1', origin);
      const mode = config.get('follow');
      this.url.searchParams.set('follow', typeof mode === 'string' && /^session:\S+$/.test(mode) ? mode : 'active');
      this.url.hash = 'code=' + code;
      this.render('ready', this.url);
      this.poll(api, signal);
    } catch {
      // Never log process output, response bodies or exception text.
      if (!signal.aborted) this.error(reason);
    }
  }

  async receive(data) {
    if (!this.view || !data) return;
    if (data.nonce === this.nonce) {
      if (this.state === 'stopped' && data.type === 'start') return this.load(true);
      if (this.state === 'error' && data.type === 'log') return this.log.show();
      if (this.state === 'error' && data.type === 'retry') return this.load();
      if (this.state === 'ready' && data.type === 'timeout') return this.error('The Loupe view did not respond.');
    }
    if (this.state !== 'ready') return;
    const msg = parseViewMessage(data);
    if (!msg) return;
    if (msg.type === 'loupe.ready') {
      if (msg.nonce !== this.nonce) return;
      this.signedIn = true;
      this.withdraw();
      return;
    }
    if (!this.signedIn) return;
    if (msg.type === 'loupe.state') this.view.description = msg.state;
    if (msg.type === 'loupe.openSource') {
      await openSource(this.vscode, msg).catch(() => this.log.appendLine('Could not open the source file.'));
    }
  }

  async poll(api, signal) {
    let after = 0;
    while (!signal.aborted) {
      try {
        const { rev, flags } = await api.flags(after);
        if (signal.aborted) return;
        if (!Number.isSafeInteger(rev) || rev < 0 || !Array.isArray(flags)) throw new Error();
        if (rev < after) this.flags.clear();
        after = rev;
        for (const flag of flags) this.flags.set(flag.id, flag);
        // The server retains its last 32 flags. Capture updates revise a flag in place.
        while (this.flags.size > 32) this.flags.delete(this.flags.keys().next().value);
        this.updateBadge();
      } catch {
        if (signal.aborted) return;
        await delay(5000, undefined, { signal }).catch(() => {});
      }
    }
  }

  updateBadge() {
    const value = this.flags.size;
    this.view.badge = value ? { value, tooltip: 'Loupe flags' } : undefined;
  }

  async copyFlag() {
    const { window, env } = this.vscode;
    const choices = [...this.flags.values()].reverse().map(flag => ({
      label: `#${flag.id} · ${flag.target}`, description: flag.note, flag,
    }));
    if (!choices.length) return window.showInformationMessage('No Loupe flags');
    const picked = choices.length === 1 ? choices[0] : await window.showQuickPick(choices);
    if (!picked) return;
    const { id, target, note, region } = picked.flag;
    const lines = [`Loupe flag #${id} on ${target}`];
    if (note) lines.push(note);
    if (region) lines.push(`Region at (${region.x}, ${region.y}), ${region.width} × ${region.height} px`);
    await env.clipboard.writeText(lines.join('\n'));
    if (this.flags.get(id) === picked.flag) {
      this.flags.delete(id);
      this.updateBadge();
    }
  }
}

async function activate(context, vscode = require('vscode')) {
  const { commands, window, workspace } = vscode;
  await commands.executeCommand('setContext', 'loupe.legacyHost', await legacyHost(vscode));
  const log = window.createOutputChannel('Loupe');
  const provider = new DeviceView(vscode, log);
  context.subscriptions.push(log, provider,
    ...VIEW_IDS.map(id => window.registerWebviewViewProvider(id, provider, {
      webviewOptions: { retainContextWhenHidden: false },
    })),
    commands.registerCommand('loupe.copyFlag', () => provider.copyFlag()),
    workspace.onDidChangeConfiguration(event => {
      if (event.affectsConfiguration('loupe')) return provider.load();
    }),
  );
}

function deactivate() {} // VS Code disposes context.subscriptions.

module.exports = { VIEW_IDS, STATES, parseViewMessage, acceptsViewEvent, activate, deactivate };
