'use strict';

const { randomUUID } = require('node:crypto');
const { realpath } = require('node:fs/promises');
const { homedir } = require('node:os');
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
  if (!root || root.scheme !== uri.scheme || root.authority !== uri.authority) return false;
  if (uri.scheme === 'vscode-remote') {
    // The UI extension host cannot resolve remote paths with local realpath.
    if (!uri.path.startsWith('/') || uri.query || uri.fragment ||
        uri.path.includes('\\') || uri.path.split('/').includes('..')) return false;
    const relative = path.posix.relative(root.path, uri.path);
    return !!relative && relative.split('/')[0] !== '..';
  }
  if (uri.scheme !== 'file') return false;
  try {
    const relative = path.relative(await realpath(root.fsPath), await realpath(uri.fsPath));
    return relative && !path.isAbsolute(relative) && relative.split(path.sep)[0] !== '..';
  } catch {
    return false;
  }
}

async function openSource(vscode, { file, line }) {
  const { workspace, window } = vscode;
  const literal = file.replace(/[\[\]]/g, bracket => `[${bracket}]`);
  const matches = await workspace.findFiles('**/' + literal, '**/{node_modules,build,.gradle,DerivedData}/**', 5);
  const choices = [];
  for (const uri of matches) {
    if (await inWorkspace(workspace, uri)) choices.push({ label: workspace.asRelativePath(uri, true), uri });
  }
  if (!choices.length) return window.showInformationMessage(`No ${file} in this workspace`);
  const picked = choices.length === 1 ? choices[0] : await window.showQuickPick(choices);
  if (!picked || !await inWorkspace(workspace, picked.uri)) return;
  await window.showTextDocument(picked.uri, { selection: new vscode.Range(line - 1, 0, line - 1, 0) });
}

const localFolders = workspace => (workspace.workspaceFolders || []).filter(folder => folder.uri.scheme === 'file');

// A likely source is a guess from the node's identifier and label, and every
// message about one says so. The search runs here because the project is here:
// the server does not know it.
async function openLikelySource(vscode, binary, node) {
  const { workspace, window } = vscode;
  const choices = new Map();
  let partial = false;
  for (const folder of localFolders(workspace)) {
    const found = await client.likelySource(binary, folder.uri.fsPath, node);
    partial ||= found.partial;
    for (const { file, line, why } of found.hits) {
      // The same path and line rules as an exact source.
      if (!parseViewMessage({ type: 'loupe.openSource', file, line })) continue;
      const uri = vscode.Uri.joinPath(folder.uri, ...file.split('/'));
      if (!await inWorkspace(workspace, uri)) continue;
      const label = `${workspace.asRelativePath(uri, true)}:${line}`;
      choices.set(label, { label, description: typeof why === 'string' ? why : '', uri, line });
    }
  }
  const list = [...choices.values()];
  if (!list.length) {
    window.showInformationMessage(partial
      ? 'No likely source found before the search stopped.' : 'No likely source found.');
    return;
  }
  const only = list.length === 1 && !partial;
  const picked = only ? list[0] : await window.showQuickPick(list, {
    title: 'Likely source (a guess)',
    placeHolder: partial ? 'Lines that name this node; the list may be incomplete' : 'Lines that name this node',
  });
  if (!picked || !await inWorkspace(workspace, picked.uri)) return;
  await window.showTextDocument(picked.uri, { selection: new vscode.Range(picked.line - 1, 0, picked.line - 1, 0) });
  // Not awaited: the notice stays up until it is dismissed.
  if (only) window.showInformationMessage(`Likely source (a guess): ${picked.label}`);
}

function flagText(origin, { id, target, note, width, height, region, regionNodes = [], start }) {
  const lines = [`Loupe flag #${id} on ${target}`];
  if (note) lines.push(note);
  lines.push(region ? `Region at (${region.x}, ${region.y}), ${region.width} × ${region.height} px` : 'Whole screen');
  if (width && height) lines.push(`Screen size ${width} × ${height} px`);
  for (const { class: name, id, text, desc, bounds } of regionNodes) {
    lines.push('UI node ' + JSON.stringify({ class: name, id, text, desc, bounds }));
  }
  // Use only the probed origin and numeric id, never a server-supplied URL or error.
  if (start?.screenshotError) {
    lines.push('Screenshot unavailable');
  } else {
    const shot = `${origin}/api/flags/shot?id=${id}&which=start`;
    lines.push(`Screenshot${start?.pending ? ' pending' : ''} (Loupe authentication required) ${shot}`);
  }
  return lines.join('\n');
}

async function saveCapture({ window, workspace, Uri }, { dataUrl, width, height }) {
  const png = Buffer.from(dataUrl.slice('data:image/png;base64,'.length), 'base64');
  // Check the PNG signature, IHDR dimensions and final IEND before prompting.
  if (png.length < 57 || png.toString('hex', 0, 16) !== '89504e470d0a1a0a0000000d49484452' ||
      png.readUInt32BE(16) !== width || png.readUInt32BE(20) !== height ||
      png.toString('hex', png.length - 12) !== '0000000049454e44ae426082') return;
  const uri = await window.showSaveDialog({
    title: 'Save Loupe capture', defaultUri: Uri.file(path.join(homedir(), 'loupe.png')),
    filters: { PNG: ['png'] },
  });
  if (!uri) return;
  if (uri.scheme !== 'file' || uri.authority || path.extname(uri.fsPath).toLowerCase() !== '.png') {
    return window.showInformationMessage('Choose a local PNG file for the capture.');
  }
  await workspace.fs.writeFile(uri, png);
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
    this.view.webview.html = html(state, this.nonce, url, !!this.finder);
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
    this.finder = undefined;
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
      // Search needs a project on this machine and a loupe that has the command.
      if (localFolders(this.vscode.workspace).length) {
        const binary = await client.findBinary();
        if (binary && await client.likelySupport(binary)) this.finder = binary;
        if (signal.aborted) return;
      }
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
      if (data.type === 'retry' && ['noBinary', 'stopped', 'error'].includes(this.state)) return this.load();
      if (this.state === 'ready' && data.type === 'timeout') return this.error('The Loupe view did not respond.');
    }
    if (this.state !== 'ready') return;
    const msg = parseViewMessage(data);
    if (!msg) return;
    if (msg.type === 'loupe.ready') {
      if (msg.nonce !== this.nonce) return;
      this.signedIn = true;
      this.canCapture = msg.capabilities.includes('actions');
      this.withdraw();
      return;
    }
    if (!this.signedIn) return;
    if (msg.type === 'loupe.captured' && this.canCapture && msg.nonce === this.nonce && !this.saving) {
      this.saving = true;
      try {
        await saveCapture(this.vscode, msg);
      } catch {
        this.vscode.window.showInformationMessage('Could not save the Loupe capture.');
      } finally {
        this.saving = false;
      }
    }
    if (msg.type === 'loupe.state') this.view.description = msg.state;
    if (msg.type === 'loupe.openSource') {
      await openSource(this.vscode, msg).catch(() => this.log.appendLine('Could not open the source file.'));
    }
    if (msg.type === 'loupe.likelySource' && this.finder && !this.searching) {
      this.searching = true;
      try {
        await openLikelySource(this.vscode, this.finder, msg);
      } catch {
        // The exception can carry the node's words.
        this.log.appendLine('Could not search for the likely source.');
        this.vscode.window.showInformationMessage('Could not search for the likely source.');
      } finally {
        this.searching = false;
      }
    }
  }

  async poll(api, signal) {
    // Snapshot retained flags without waiting, even on an empty server (rev 0).
    let after;
    while (!signal.aborted) {
      try {
        const { rev, flags } = await api.flags(after);
        if (signal.aborted) return;
        if (!Number.isSafeInteger(rev) || rev < 0 || !Array.isArray(flags)) throw new Error();
        if (after !== undefined && rev < after) {
          this.flags.clear();
          after = undefined;
          this.updateBadge();
          continue;
        }
        for (const flag of flags) {
          if (!Number.isSafeInteger(flag.id) || flag.id <= 0) continue;
          const entry = this.flags.get(flag.id);
          if (entry) entry.flag = flag;
          else this.flags.set(flag.id, { flag, unread: after !== undefined });
        }
        after = rev;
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
    const value = [...this.flags.values()].filter(entry => entry.unread).length;
    this.view.badge = value ? { value, tooltip: 'Loupe flags' } : undefined;
  }

  async copyFlag() {
    const { window, env } = this.vscode;
    const choices = [...this.flags.values()].reverse().map(entry => ({
      label: `#${entry.flag.id} · ${entry.flag.target}`, description: entry.flag.note, entry,
    }));
    if (!choices.length) return window.showInformationMessage('No Loupe flags');
    const picked = choices.length === 1 ? choices[0] : await window.showQuickPick(choices);
    if (!picked || this.flags.get(picked.entry.flag.id) !== picked.entry) return;
    await env.clipboard.writeText(flagText(this.origin, picked.entry.flag));
    picked.entry.unread = false;
    if (this.view) this.updateBadge();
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
