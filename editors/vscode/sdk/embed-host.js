// Loupe postMessage v1 host client. This file also runs as a plain browser
// script. Keep the factory self-contained so a webview can inline it under CSP.
function loupeHostSDK() {
  'use strict';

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
            (follow === null || (text(follow) && /^(active|session:\S+)$/.test(follow))) &&
            ['waiting', 'booting', 'streaming', 'blocked'].includes(state) &&
            (claim === null || (text(claim?.agent) && text(claim.session)))) {
          const msg = { type, target, label, follow, paused, state,
            claim: claim && { agent: claim.agent, session: claim.session } };
          for (const key of ['humanHeld', 'inspectActive', 'flagActive']) {
            if (typeof data[key] === 'boolean') msg[key] = data[key];
          }
          if (Array.isArray(data.targets)) {
            msg.targets = [];
            for (const row of data.targets) {
              if (!text(row?.id) || !row.id || !text(row.name)) continue;
              const item = { id: row.id, name: row.name };
              if (text(row.platform)) item.platform = row.platform;
              if (text(row.state)) item.state = row.state;
              if (row.claim === null) item.claim = null;
              else if (text(row.claim?.agent)) item.claim = { agent: row.claim.agent };
              msg.targets.push(item);
            }
          }
          return msg;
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
    return !!frameWindow && !!loupeOrigin && loupeOrigin !== 'null' && event.source === frameWindow && event.origin === loupeOrigin;
  }

  // Attach before or after the frame loads. Commands return false until the
  // current viewer has advertised support. Call dispose when removing the frame.
  function createLoupeEmbed(frame, options = {}) {
    const url = new URL(frame.src);
    const origin = options.origin ?? url.origin;
    if (!['http:', 'https:'].includes(url.protocol) || origin !== url.origin) throw new Error('Expected the exact Loupe origin');
    const win = frame.ownerDocument?.defaultView || window;
    const listeners = new Map();
    let nonce, capabilities, retry, timeout, captureDeadline = 0;
    let theme = options.theme;
    let disposed = false;

    function emit(name, message) {
      for (const listener of listeners.get(name) || []) listener(message);
    }
    function on(name, listener) {
      if (!listeners.has(name)) listeners.set(name, new Set());
      const set = listeners.get(name);
      set.add(listener);
      return () => set.delete(listener);
    }
    function send(type, fields) {
      if (disposed || !frame.contentWindow) return false;
      frame.contentWindow.postMessage({ type, v: 1, nonce, ...fields }, origin);
      return true;
    }
    function supports(name) {
      return !!capabilities?.has(name);
    }
    function hello() {
      send('loupe.hello', {
        ...(options.likelySource === true && { likelySource: true }),
        ...(options.hostActions === true && { hostActions: true }),
      });
    }
    function stopTimers() {
      clearInterval(retry);
      clearTimeout(timeout);
    }
    function start() {
      stopTimers();
      capabilities = null;
      captureDeadline = 0;
      nonce = options.nonce ?? win.crypto.randomUUID();
      if (typeof nonce !== 'string' || !nonce) throw new Error('Missing Loupe nonce');
      retry = setInterval(hello, 500);
      timeout = setTimeout(() => {
        stopTimers();
        if (!capabilities && !disposed) emit('timeout', { type: 'timeout', nonce });
      }, 30000);
    }
    function load() {
      start();
      emit('load');
      hello();
    }
    function follow(mode) {
      return supports('follow') && typeof mode === 'string' && /^(active|session:\S+)$/.test(mode)
        && send('loupe.follow', { mode });
    }
    function setTheme(colors) {
      theme = colors;
      return supports('theme') && send('loupe.theme', { theme });
    }
    function receive(event) {
      if (disposed || !acceptsViewEvent(event, frame.contentWindow, origin)) return;
      const data = event.data;
      if (data?.type === 'loupe.captured' && (!supports('actions') || data.nonce !== nonce)) return;
      const msg = parseViewMessage(data);
      if (!msg) return;
      if (msg.type === 'loupe.ready') {
        if (capabilities || msg.nonce !== nonce) return;
        capabilities = new Set(msg.capabilities);
        stopTimers();
        follow(options.follow ?? url.searchParams.get('follow'));
        if (theme) setTheme(theme);
      }
      if (msg.type === 'loupe.captured' && options.hostActions === true) {
        // v1 has no request ID. Accept one reply per host press.
        if (Date.now() >= captureDeadline) return;
        captureDeadline = 0;
      }
      if (capabilities) emit(msg.type.slice('loupe.'.length), msg);
    }

    start();
    frame.addEventListener('load', load);
    win.addEventListener('message', receive);
    return {
      on, supports, follow, setTheme,
      action(action) {
        const sent = supports('actions') && ['flag', 'inspect', 'capture', 'home', 'rotate', 'keyboard', 'takeover'].includes(action)
          && send('loupe.action', { action });
        if (sent && action === 'capture') captureDeadline = Date.now() + 10000;
        return sent;
      },
      selectTarget(target) {
        return supports('targets') && (target === null || (typeof target === 'string' && !!target))
          && send('loupe.selectTarget', { target });
      },
      dispose() {
        disposed = true;
        capabilities = null;
        stopTimers();
        frame.removeEventListener('load', load);
        win.removeEventListener('message', receive);
        listeners.clear();
      },
    };
  }

  return { createLoupeEmbed, parseViewMessage, acceptsViewEvent };
}

if (typeof module !== 'undefined' && module.exports) module.exports = loupeHostSDK;
