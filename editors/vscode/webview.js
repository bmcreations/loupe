'use strict';

const { randomBytes } = require('node:crypto');

const loupeHostSDK = require('./sdk/embed-host');
const { parseViewMessage, acceptsViewEvent } = loupeHostSDK();

function bridge({ createLoupeEmbed }, nonce, likelySource) {
  const host = acquireVsCodeApi();
  const frame = document.querySelector('iframe');
  const picker = document.querySelector('select');
  const viewer = createLoupeEmbed(frame, { nonce, likelySource });
  let observer;
  function theme() {
    if (!viewer.supports('theme')) return;
    const style = getComputedStyle(document.body);
    const colors = {};
    for (const [key, name] of Object.entries({
      bg: 'sideBar-background', surface: 'dropdown-background', border: 'panel-border',
      fg: 'foreground', muted: 'descriptionForeground', accent: 'focusBorder',
    })) {
      const color = style.getPropertyValue('--vscode-' + name).trim();
      if (color) colors[key] = color;
    }
    viewer.setTheme(colors);
  }
  function updatePicker({ target, label, paused }, rows) {
    const names = new Map();
    if (Array.isArray(rows)) {
      for (const row of rows) {
        if (typeof row?.id === 'string' && row.id && typeof row.name === 'string') {
          names.set(row.id, row.name || row.id);
        }
      }
    }
    const follow = viewer.supports('follow');
    const current = names.get(target) || label || target;
    const options = [];
    if (follow) {
      const title = paused ? 'Resume following' : current ? 'Following · ' + current : 'Follow agent';
      options.push(new Option(title, ''));
    }
    if ((paused || !follow) && !names.has(target)) {
      const missing = new Option(current || 'Select device', '');
      missing.disabled = true;
      options.push(missing);
    }
    for (const [id, name] of names) options.push(new Option(name, id));
    picker.replaceChildren(...options);
    picker.selectedIndex = follow && !paused ? 0 : options.findIndex(o => o.disabled || o.value === target);
    picker.hidden = !names.size && !(follow && paused);
  }
  picker.onchange = () => {
    if (!picker.hidden && (picker.value || viewer.supports('follow'))) viewer.selectTarget(picker.value || null);
  };
  viewer.on('load', () => {
    observer?.disconnect();
    picker.hidden = true;
  });
  viewer.on('ready', msg => {
    if (viewer.supports('theme')) {
      theme();
      observer = new MutationObserver(theme);
      for (const node of [document.documentElement, document.body]) {
        observer.observe(node, { attributes: true, attributeFilter: ['style', 'class', 'data-vscode-theme-id'] });
      }
    }
    host.postMessage(msg);
  });
  viewer.on('state', ({ targets, ...state }) => {
    if (viewer.supports('targets')) updatePicker(state, targets);
    host.postMessage(state);
  });
  for (const name of ['timeout', 'captured', 'flagRaised', 'openSource', 'likelySource']) {
    viewer.on(name, msg => host.postMessage(msg));
  }
}

const messages = {
  noBinary: 'Install Loupe to start a local server.',
  stopped: 'Loupe is stopped.',
  starting: 'Starting Loupe…',
  outdated: 'Update loupe to use this view',
  error: 'Could not open Loupe.',
};

function html(state, nonce, url, likelySource = false) {
  const scriptNonce = randomBytes(16).toString('base64');
  const origin = url ? url.origin : "'none'";
  const csp = `default-src 'none'; frame-src ${origin}; script-src 'nonce-${scriptNonce}'; style-src 'unsafe-inline'`;
  const controls = {
    noBinary: '<a href="https://github.com/bmcreations/loupe/blob/main/docs/getting-started.md">Install Loupe</a> <button id="retry">Retry</button>',
    stopped: '<button id="start">Start Loupe</button> <button id="retry">Retry</button>',
    error: '<button id="log">Show log</button> <button id="retry">Retry</button>',
  };
  const body = url
    ? `<select hidden aria-label="Device"></select>
       <iframe title="Loupe" src="${url.href.replaceAll('&', '&amp;')}" referrerpolicy="no-referrer"></iframe>`
    : `<main><p>${messages[state]}</p>${controls[state] || ''}</main>`;
  const script = url
    ? `(${bridge})((${loupeHostSDK})(), "${nonce}", ${likelySource});`
    : `const host = acquireVsCodeApi();
       for (const button of document.querySelectorAll('button')) {
         button.onclick = () => host.postMessage({ type: button.id, nonce: "${nonce}" });
       }`;
  return `<!DOCTYPE html><html><head>
    <meta http-equiv="Content-Security-Policy" content="${csp}">
    <style>
      body { padding: 0; margin: 0; }
      main { padding: 12px; }
      body[data-state="ready"] { display: flex; flex-direction: column; height: 100vh; }
      select { margin: 4px 8px; min-width: 0; padding: 3px 6px; font: inherit;
        color: var(--vscode-dropdown-foreground); background: var(--vscode-dropdown-background);
        border: 1px solid var(--vscode-dropdown-border, transparent); border-radius: 3px; }
      select:focus { outline: 1px solid var(--vscode-focusBorder); }
      iframe { flex: 1; min-height: 0; border: 0; width: 100%; }
      button { color: var(--vscode-button-foreground); background: var(--vscode-button-background);
        border: 0; padding: 6px 10px; font: inherit; cursor: pointer; }
      button:hover { background: var(--vscode-button-hoverBackground); }
    </style></head><body data-state="${state}">${body}
    <script nonce="${scriptNonce}">${script}</script></body></html>`;
}

module.exports = { html, parseViewMessage, acceptsViewEvent };
