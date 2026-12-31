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
  const { origin, searchParams } = new URL(frame.src);
  const mode = searchParams.get('follow');
  let ready = false;
  function hello() {
    frame.contentWindow.postMessage({ type: 'loupe.hello', v: 1, nonce, ...(likelySource && { likelySource }) }, origin);
  }
  frame.addEventListener('load', () => {
    ready = false;
    hello();
  });
  window.addEventListener('message', event => {
    if (!accepts(event, frame.contentWindow, origin)) return;
    const msg = parse(event.data);
    if (!msg) return;
    if (msg.type === 'loupe.ready') {
      if (ready || msg.nonce !== nonce) return;
      ready = true;
      if (msg.capabilities.includes('follow')) {
        frame.contentWindow.postMessage({ type: 'loupe.follow', mode }, origin);
      }
    }
    if (ready) host.postMessage(msg);
  });
  // The pair page navigates and the viewer mounts asynchronously.
  const timer = setInterval(() => { if (!ready) hello(); }, 500);
  setTimeout(() => {
    clearInterval(timer);
    if (!ready) host.postMessage({ type: 'timeout', nonce });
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
    ? `<iframe title="Loupe" src="${url.href.replaceAll('&', '&amp;')}" referrerpolicy="no-referrer"></iframe>`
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
      iframe { display: block; border: 0; width: 100%; height: 100vh; }
      button { color: var(--vscode-button-foreground); background: var(--vscode-button-background);
        border: 0; padding: 6px 10px; font: inherit; cursor: pointer; }
      button:hover { background: var(--vscode-button-hoverBackground); }
    </style></head><body data-state="${state}">${body}
    <script nonce="${scriptNonce}">${script}</script></body></html>`;
}

module.exports = { html, parseViewMessage, acceptsViewEvent };
