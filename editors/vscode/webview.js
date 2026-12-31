'use strict';

const { randomBytes } = require('node:crypto');

// These two functions also run inside the webview. Keep them self-contained.
function parseViewMessage(data) {
  if (!data || typeof data !== 'object' || Array.isArray(data)) return null;
  const { type, v, nonce, capabilities, target, label, follow, paused, claim, state, file, line, flagId } = data;
  const text = s => typeof s === 'string';
  const positive = n => Number.isSafeInteger(n) && n > 0;
  switch (type) {
    case 'loupe.ready':
      if (v === 1 && text(nonce) && nonce && Array.isArray(capabilities) && capabilities.every(text)) {
        return { type, v, nonce, capabilities };
      }
      break;
    case 'loupe.state':
      if ((target === null || text(target)) && text(label) && typeof paused === 'boolean' &&
          text(follow) && /^(active|session:\S+)$/.test(follow) &&
          ['waiting', 'booting', 'streaming', 'blocked'].includes(state) &&
          (claim === null || (text(claim?.agent) && text(claim.session)))) {
        return { type, target, label, follow, paused, state,
          claim: claim && { agent: claim.agent, session: claim.session } };
      }
      break;
    case 'loupe.captured': {
      const { dataUrl, width, height } = data;
      const prefix = 'data:image/png;base64,';
      // Limit the encoded payload to 32 MiB before sending it to the extension.
      if (v === 1 && text(nonce) && nonce && text(target) && target &&
          positive(width) && positive(height) && width * height <= 32 * 1024 * 1024 &&
          text(dataUrl) && dataUrl.startsWith(prefix) && dataUrl.length <= prefix.length + 32 * 1024 * 1024 &&
          (dataUrl.length - prefix.length) % 4 === 0 && /^[a-zA-Z0-9+/]+={0,2}$/.test(dataUrl.slice(prefix.length))) {
        return { type, v, nonce, target, dataUrl, width, height };
      }
      break;
    }
    case 'loupe.openSource':
      // openSource escapes literal brackets in route names such as [id].tsx.
      if (positive(line) && text(file) && !/[\\:\x00-\x1f*?{}]/.test(file) &&
          file.split('/').every(part => part && part !== '.' && part !== '..')) {
        return { type, file, line };
      }
      break;
    case 'loupe.likelySource': {
      const field = s => text(s) && s.length <= 512 && !/[\x00-\x1f]/.test(s) ? s : '';
      const node = { id: field(data.id), text: field(data.text), desc: field(data.desc), parentId: field(data.parentId) };
      if (node.id || node.text || node.desc) return { type, ...node };
      break;
    }
    case 'loupe.flagRaised':
      if (positive(flagId) && text(target) && target) return { type, flagId, target };
      break;
  }
  return null;
}

function acceptsViewEvent(event, frameWindow, loupeOrigin) {
  return !!frameWindow && event.source === frameWindow && event.origin === loupeOrigin;
}

function bridge(parse, accepts, nonce, likelySource) {
  const host = acquireVsCodeApi();
  const frame = document.querySelector('iframe');
  const picker = document.querySelector('select');
  const { origin, searchParams } = new URL(frame.src);
  const mode = searchParams.get('follow');
  let capabilities, observer;
  function send(type, fields) {
    frame.contentWindow.postMessage({ type, v: 1, nonce, ...fields }, origin);
  }
  function hello() {
    send('loupe.hello', likelySource && { likelySource });
  }
  function theme() {
    if (!capabilities?.includes('theme')) return;
    const style = getComputedStyle(document.body);
    const colors = {};
    for (const [key, name] of Object.entries({
      bg: 'sideBar-background', surface: 'dropdown-background', border: 'panel-border',
      fg: 'foreground', muted: 'descriptionForeground', accent: 'focusBorder',
    })) {
      const color = style.getPropertyValue('--vscode-' + name).trim();
      if (color) colors[key] = color;
    }
    send('loupe.theme', { theme: colors });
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
    const follow = capabilities.includes('follow');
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
    if (!picker.hidden && capabilities?.includes('targets') && (picker.value || capabilities.includes('follow'))) {
      send('loupe.selectTarget', { target: picker.value || null });
    }
  };
  frame.addEventListener('load', () => {
    capabilities = null;
    observer?.disconnect();
    picker.hidden = true;
    hello();
  });
  window.addEventListener('message', event => {
    if (!accepts(event, frame.contentWindow, origin)) return;
    if (event.data?.type === 'loupe.captured' &&
        (!capabilities?.includes('actions') || event.data.nonce !== nonce)) return;
    const msg = parse(event.data);
    if (!msg) return;
    if (msg.type === 'loupe.ready') {
      if (capabilities || msg.nonce !== nonce) return;
      capabilities = msg.capabilities;
      if (capabilities.includes('follow')) send('loupe.follow', { mode });
      if (capabilities.includes('theme')) {
        theme();
        observer = new MutationObserver(theme);
        for (const node of [document.documentElement, document.body]) {
          observer.observe(node, { attributes: true, attributeFilter: ['style', 'class', 'data-vscode-theme-id'] });
        }
      }
    }
    if (!capabilities) return;
    if (msg.type === 'loupe.state' && capabilities.includes('targets')) updatePicker(msg, event.data.targets);
    host.postMessage(msg);
  });
  // The pair page navigates and the viewer mounts asynchronously.
  const timer = setInterval(() => { if (!capabilities) hello(); }, 500);
  setTimeout(() => {
    clearInterval(timer);
    if (!capabilities) host.postMessage({ type: 'timeout', nonce });
  }, 30000);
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
    ? `(${bridge})(${parseViewMessage}, ${acceptsViewEvent}, "${nonce}", ${likelySource});`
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
