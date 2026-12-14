// servers.js -- the Add server sheet: the peers this server lists devices
// from (docs/remote-targets.md, "Adding a server"), a form to add one and a
// Remove button on each.
//
// The pure half (validateServerForm, serverError, postServer, fetchServers,
// deleteServer, serverRowModel) is tested in servers.test.mjs against an
// injected fetch; mount() is the DOM shell.
//
// A 401 from POST /api/servers is the PEER refusing the token, which the
// server passes through. It is not this page's own sign-in failing, so it
// reads "The server refused the token", and nothing here treats it as a
// reason to leave the page. Every other status shows the server's own
// message.
//
// A 409 with code confirmFingerprint is the server declining to send the
// token to a peer whose certificate no authority signed. The sheet shows the
// fingerprint and the Add button becomes Trust and add, which sends the same
// form again with that fingerprint; the peer is then pinned to it.

const DEFAULT_PORT = '18456';

// hasExplicitPort checks the raw URL's authority before WHATWG URL strips a
// scheme-default port (:443 for https), so explicit :443 stays :443 while an
// omitted port defaults to loupe's 18456.
function hasExplicitPort(rawURL) {
  const cleaned = rawURL.replace(/[\t\r\n]/g, '');
  const rest = cleaned.replace(/^[a-z][a-z0-9+.-]*:\/\//i, '').replace(/^[/\\]+/, '');
  const authority = rest.split(/[/?#\\]/, 1)[0];
  const at = authority.lastIndexOf('@');
  const hostPort = at >= 0 ? authority.slice(at + 1) : authority;
  if (hostPort.startsWith('[')) {
    const close = hostPort.indexOf(']');
    return close >= 0 && /^:\d+$/.test(hostPort.slice(close + 1));
  }
  return /:\d+$/.test(hostPort);
}

// validateServerForm(form) -> {ok, value} | {ok: false, field, error}.
// The URL is https only, since the code or token rides to the peer; the
// server checks the same and the page says so before the round trip. An
// omitted port defaults to 18456 (matching Mac pairing), while any explicit
// port — including :443, which URL.origin strips — is preserved. mode is
// 'code' (pairing code) or 'token' (shared/session token); when omitted,
// passing code without token selects 'code' and passing token selects 'token'.
// name is optional (the server derives one from the host) and becomes the
// prefix of every id, so it cannot hold a '/'.
export function validateServerForm({ url, mode, code, token, name, label, fingerprint } = {}) {
  const rawURL = String(url || '').trim();
  const rawCode = String(code || '').trim();
  const rawToken = String(token || '').trim();
  const rawName = String(name || '').trim();
  const rawLabel = String(label || '').trim();
  const authMode = mode === 'code' || mode === 'token'
    ? mode
    : (code !== undefined && token === undefined ? 'code' : 'token');
  if (!rawURL) return { ok: false, field: 'url', error: 'Enter the server’s address.' };
  let u;
  try { u = new URL(/^[a-z][a-z0-9+.-]*:\/\//i.test(rawURL) ? rawURL : `https://${rawURL}`); } catch (_) {
    return { ok: false, field: 'url', error: 'That isn’t an address.' };
  }
  if (u.protocol !== 'https:') return { ok: false, field: 'url', error: 'The address must start with https://.' };
  if (!u.hostname) return { ok: false, field: 'url', error: 'That isn’t an address.' };
  if (authMode === 'code') {
    if (!rawCode) return { ok: false, field: 'code', error: 'Enter the pairing code.' };
  } else if (!rawToken) {
    return { ok: false, field: 'token', error: 'Enter that server’s token.' };
  }
  if (rawName.includes('/')) return { ok: false, field: 'name', error: 'The name cannot contain a slash.' };
  const port = u.port || (hasExplicitPort(rawURL) ? '443' : DEFAULT_PORT);
  const normalizedURL = `${u.protocol}//${u.hostname}:${port}`;
  const value = authMode === 'code'
    ? { url: normalizedURL, code: rawCode }
    : { url: normalizedURL, token: rawToken };
  if (rawName) value.name = rawName;
  if (authMode === 'code' && rawLabel) value.label = rawLabel;
  if (fingerprint) value.fingerprint = String(fingerprint);
  return { ok: true, value };
}

// serverError is the message for a refused add or remove. body is the parsed
// {error, code} or null.
export function serverError(status, body, { removing = false, mode = 'token' } = {}) {
  if (status === 401 && !removing) {
    if (mode === 'code') return (body && body.error) ? String(body.error) : 'That pairing code is not valid.';
    return 'The server refused the token.';
  }
  if (body && body.error) return String(body.error);
  return `${removing ? 'Could not remove that server' : 'Could not add that server'} (${status})`;
}

async function readBody(res) {
  try { return await res.json(); } catch (_) { return null; }
}

// formatFingerprint renders a hex SHA-256 the way `openssl x509 -fingerprint
// -sha256` prints one, so it can be compared with that output by eye.
export function formatFingerprint(fp) {
  return String(fp || '').toUpperCase().match(/.{1,2}/g)?.join(':') || '';
}

// postServer(fetchImpl, value) -> {ok: true, server, warning} or
// {ok: false, status, message, fingerprint?}. status is 0 when the request
// never got an answer. fingerprint is set when the server asks for the
// peer's certificate to be confirmed.
export async function postServer(fetchImpl, value) {
  let res;
  try {
    res = await fetchImpl('/api/servers', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(value),
    });
  } catch (_) {
    return { ok: false, status: 0, message: 'Could not reach this server.' };
  }
  const body = await readBody(res);
  const mode = value && value.code && !value.token ? 'code' : 'token';
  if (res.status === 409 && body && body.code === 'confirmFingerprint' && body.fingerprint) {
    return { ok: false, status: 409, message: serverError(res.status, body, { mode }), fingerprint: String(body.fingerprint) };
  }
  if (!res.ok) return { ok: false, status: res.status, message: serverError(res.status, body, { mode }) };
  return { ok: true, server: body, warning: body && typeof body.warning === 'string' ? body.warning : '' };
}

// fetchServers(fetchImpl) -> {list, failed}.
export async function fetchServers(fetchImpl) {
  try {
    const res = await fetchImpl('/api/servers');
    if (!res.ok) return { list: null, failed: true, status: res.status };
    const body = await res.json();
    if (!Array.isArray(body)) return { list: null, failed: true, status: res.status };
    return { list: body, failed: false, status: res.status };
  } catch (_) {
    return { list: null, failed: true, status: 0 };
  }
}

// deleteServer(fetchImpl, name) -> {ok, message}.
export async function deleteServer(fetchImpl, name) {
  let res;
  try {
    res = await fetchImpl(`/api/servers?name=${encodeURIComponent(name)}`, { method: 'DELETE' });
  } catch (_) {
    return { ok: false, message: 'Could not reach this server.' };
  }
  if (res.ok) return { ok: true, message: '' };
  return { ok: false, message: serverError(res.status, await readBody(res), { removing: true }) };
}

// serverRowModel(s) -> {name, host, state, up, detail}. detail is state, the
// target count and, while up, the round trip.
export function serverRowModel(s) {
  const up = s.state === 'up';
  const n = Number.isFinite(s.targets) ? s.targets : 0;
  const statusLabel = up ? 'Up' : (s.authFailed ? 'Auth failed' : 'Unreachable');
  const parts = [statusLabel, `${n} ${n === 1 ? 'device' : 'devices'}`];
  if (up && Number.isFinite(s.rttMs) && s.rttMs > 0) parts.push(`${s.rttMs} ms`);
  let host = s.url || '';
  try { host = new URL(host).host; } catch (_) {}
  return { name: s.name, host, state: s.state, up, detail: parts.join(' · ') };
}

function escapeHTML(s) {
  return String(s).replace(/[&<>"']/g, (c) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  }[c]));
}

export function serverRowHTML(m) {
  return `
      <div class="serverRow" data-name="${escapeHTML(m.name)}">
        <span class="serverDot serverDot--${m.up ? 'up' : 'down'}" aria-hidden="true"></span>
        <span class="pickerRowMain">
          <span class="pickerRowLabel">${escapeHTML(m.name)}</span>
          <span class="pickerRowDetail${m.up ? '' : ' pickerRowDetail--warn'}">${escapeHTML(m.detail)} · ${escapeHTML(m.host)}</span>
        </span>
        <button type="button" class="serverRemove" data-remove="${escapeHTML(m.name)}"
                aria-label="Remove ${escapeHTML(m.name)}">Remove</button>
      </div>`;
}

// mount(root, {fetch, confirm, onChanged, onClose, report}) -> {open, close,
// isOpen}. confirm(name) -> Promise<boolean> asks before a Remove.
// onChanged() runs after an add or remove, so the picker can fetch its list
// again. This is the same sheet shell as helpsheets.js's, repeated because a
// module other than app.js imports nothing (trap 45).
export function mount(root, { fetch: fetchImpl = globalThis.fetch && globalThis.fetch.bind(globalThis), confirm, onChanged, onClose, report } = {}) {
  root.setAttribute('role', 'dialog');
  root.setAttribute('aria-modal', 'true');
  root.setAttribute('aria-labelledby', 'addServerTitle');
  root.setAttribute('tabindex', '-1');
  root.innerHTML = `
    <div class="pickerTop">
      <div class="sheetHandle" aria-hidden="true"><div class="sheetGrip"></div></div>
      <div class="pickerHeader">
        <span></span>
        <h2 id="addServerTitle" class="pickerTitle">Servers</h2>
        <button type="button" class="pickerDone">Done</button>
      </div>
    </div>
    <div class="pickerList">
      <div class="pickerGroup" id="serverListGroup" hidden>
        <div class="pickerGroupTitle">Added</div>
        <div class="pickerGroupRows" id="serverList"></div>
      </div>
      <p class="switchError" id="serverListError" hidden></p>
      <form class="switchForm" id="serverForm" autocomplete="off" novalidate>
        <label class="pickerGroupTitle" for="serverUrl">Add server</label>
        <div class="serverAuthMode" role="group" aria-label="Authentication method">
          <button type="button" class="serverAuthBtn" data-mode="code" aria-pressed="true">Pairing code</button>
          <button type="button" class="serverAuthBtn" data-mode="token" aria-pressed="false">Token</button>
        </div>
        <input id="serverUrl" class="switchInput" name="url" type="text" inputmode="url"
               autocapitalize="off" autocorrect="off" spellcheck="false"
               placeholder="https://mac-mini.local:18456" aria-label="Server address">
        <input id="serverCode" class="switchInput" name="code" type="text" autocomplete="one-time-code"
               autocapitalize="characters" autocorrect="off" spellcheck="false"
               placeholder="Pairing code" aria-label="Pairing code">
        <input id="serverToken" class="switchInput" name="token" type="password" hidden
               autocapitalize="off" autocorrect="off" spellcheck="false"
               placeholder="Token" aria-label="Token">
        <input id="serverName" class="switchInput" name="name" type="text"
               autocapitalize="off" autocorrect="off" spellcheck="false"
               placeholder="Name (optional)" aria-label="Name">
        <p class="switchError" id="serverError" role="alert" hidden></p>
        <p class="serverWarning" id="serverWarning" role="status" hidden></p>
        <div class="serverConfirm" id="serverConfirm" role="alert" hidden>
          <p>No trusted authority signed this server’s certificate. Add it only if this SHA-256 fingerprint matches its certificate there:</p>
          <code class="serverFingerprint" id="serverFingerprint"></code>
        </div>
        <button type="submit" class="ovButton ovButton--primary">Add</button>
      </form>
      <p class="pickerFootnote">Needs https. Use a pairing code from the other server, or switch to its token. Its devices appear in the picker under its name.</p>
    </div>`;
  const $ = (sel) => root.querySelector(sel);
  const form = $('#serverForm');
  const fields = { url: $('#serverUrl'), code: $('#serverCode'), token: $('#serverToken'), name: $('#serverName') };
  const modeBtns = Array.from(root.querySelectorAll('.serverAuthBtn'));
  const errorEl = $('#serverError');
  const warningEl = $('#serverWarning');
  const confirmEl = $('#serverConfirm');
  const fingerprintEl = $('#serverFingerprint');
  const submit = form.querySelector('button[type="submit"]');
  const group = $('#serverListGroup');
  const listEl = $('#serverList');
  const listError = $('#serverListError');

  let isOpen = false;
  let authMode = 'code';
  // pending is the fingerprint shown for confirming, sent with the next
  // submit. Editing the address, code or token drops it: it was for that server.
  let pending = '';
  function setPending(fp) {
    pending = fp;
    confirmEl.hidden = !fp;
    fingerprintEl.textContent = formatFingerprint(fp);
    submit.textContent = fp ? 'Trust and add' : 'Add';
  }
  function setAuthMode(next) {
    authMode = next === 'token' ? 'token' : 'code';
    fields.code.hidden = authMode !== 'code';
    fields.token.hidden = authMode !== 'token';
    for (const b of modeBtns) {
      b.setAttribute('aria-pressed', String(b.getAttribute('data-mode') === authMode));
    }
    errorEl.hidden = true;
    setPending('');
  }
  for (const b of modeBtns) {
    b.addEventListener('click', () => setAuthMode(b.getAttribute('data-mode')));
  }
  fields.url.addEventListener('input', () => setPending(''));
  fields.code.addEventListener('input', () => setPending(''));
  fields.token.addEventListener('input', () => setPending(''));
  function onKeydown(ev) {
    if (ev.key === 'Escape') { ev.stopPropagation(); ev.preventDefault(); close(); }
  }
  function open() {
    if (isOpen) return;
    isOpen = true;
    root.hidden = false;
    window.addEventListener('keydown', onKeydown, true);
    errorEl.hidden = true;
    warningEl.hidden = true;
    root.focus();
    refreshList();
  }
  function close() {
    if (!isOpen) return;
    isOpen = false;
    root.hidden = true;
    window.removeEventListener('keydown', onKeydown, true);
    fields.code.value = '';
    fields.token.value = '';
    setPending('');
    if (onClose) onClose();
  }
  $('.pickerDone').addEventListener('click', () => close());

  async function refreshList() {
    const r = await fetchServers(fetchImpl);
    listError.hidden = !r.failed;
    if (r.failed) {
      // 404 is a server with peers switched off, which has nothing to list.
      listError.textContent = r.status === 404 ? 'This server does not take other servers.' : 'Could not load the servers.';
      group.hidden = true;
      return;
    }
    group.hidden = r.list.length === 0;
    listEl.innerHTML = r.list.map((s) => serverRowHTML(serverRowModel(s))).join('');
  }

  listEl.addEventListener('click', async (ev) => {
    const b = ev.target.closest('[data-remove]');
    if (!b || b.disabled) return;
    const name = b.getAttribute('data-remove');
    if (confirm && !(await confirm(name))) return;
    b.disabled = true;
    const r = await deleteServer(fetchImpl, name);
    if (report) report({ event: 'server-remove', outcome: r.ok ? 'ok' : 'failed' });
    if (!r.ok) {
      b.disabled = false;
      listError.textContent = r.message;
      listError.hidden = false;
      return;
    }
    if (onChanged) onChanged();
    refreshList();
  });

  form.addEventListener('submit', async (ev) => {
    ev.preventDefault();
    if (submit.disabled) return;
    errorEl.hidden = true;
    warningEl.hidden = true;
    const v = validateServerForm({
      url: fields.url.value,
      mode: authMode,
      code: fields.code.value,
      token: fields.token.value,
      name: fields.name.value,
      fingerprint: pending,
    });
    if (!v.ok) {
      errorEl.textContent = v.error;
      errorEl.hidden = false;
      fields[v.field].focus();
      return;
    }
    submit.disabled = true;
    submit.textContent = 'Adding…';
    const r = await postServer(fetchImpl, v.value);
    submit.disabled = false;
    setPending('');
    if (report) report({ event: 'server-add', outcome: r.ok ? (r.warning ? 'warning' : 'ok') : String(r.status) });
    if (r.fingerprint) {
      // Asked again after a confirm: the certificate changed in between.
      if (v.value.fingerprint) {
        errorEl.textContent = r.message;
        errorEl.hidden = false;
      }
      setPending(r.fingerprint);
      return;
    }
    if (!r.ok) {
      errorEl.textContent = r.message;
      errorEl.hidden = false;
      return;
    }
    // The code or token is gone from the page as soon as the server has it.
    fields.code.value = '';
    fields.token.value = '';
    fields.url.value = '';
    fields.name.value = '';
    if (r.warning) {
      warningEl.textContent = r.warning;
      warningEl.hidden = false;
    }
    if (onChanged) onChanged();
    refreshList();
  });

  return { open, close, isOpen: () => isOpen };
}
