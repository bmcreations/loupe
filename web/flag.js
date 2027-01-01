// Flag for agent: a person watching a device tells an AI agent "something is
// off on this screen" (POST /api/flags, internal/httpapi/flags.go; the Mac
// app's FlagViews.swift is the model for the interaction).
//
// Flag mode is per pane. While it is on, #flagLayer (the pane's flag layer,
// same slot as the inspect layer) sits over the picture and takes pointer
// events instead of the device, so a mouse or finger drag draws a red box
// rather than reaching Android. The box is kept as fractions of the picture
// [left, top, right, bottom], the form the server wants, so it is independent
// of zoom, letterboxing and the bezel: fractions are taken against the
// canvas's own on-screen rect (deps.pictureRect), which already includes any
// zoom transform, and the box is drawn as percentages of that same rect.
//
// A panel at the foot of the pane holds the note, the watch checkbox, the
// Send-to menu and the buttons. The menu starts on the session the server
// would pick (GET /api/flags/listeners' pick); when it has none, the person
// must choose, since the server refuses a flag nobody would get. With watch,
// a successful send leaves flag mode (touches go to the device again) and a
// pill at the top of the pane stays until Stop posts /api/flags/end.
//
// Split the way record.js is: pure functions, then mount() for the DOM half.
//
// toast.js is imported here rather than passed in (trap 45).

import { showToast } from './toast.js';

// MAX_NOTE is the server's limit, in characters (maxFlagNote).
export const MAX_NOTE = 2000;
// SLOP is how far a press may move and still be a click, which clears the box.
export const SLOP = 4;

const clamp01 = (v) => Math.min(1, Math.max(0, v));

// fractionAt(rect, x, y) -> [fx, fy], the client point as fractions of the
// picture rect {left, top, width, height}, held to 0..1 so a drag that leaves
// the picture sticks to its edge.
export function fractionAt(rect, x, y) {
  if (!rect || !(rect.width > 0) || !(rect.height > 0)) return [0, 0];
  return [clamp01((x - rect.left) / rect.width), clamp01((y - rect.top) / rect.height)];
}

// regionOf(a, b) -> [left, top, right, bottom] from two fraction points, or
// null when the box has no area (the server wants left < right, top < bottom).
export function regionOf(a, b) {
  const left = Math.min(a[0], b[0]);
  const right = Math.max(a[0], b[0]);
  const top = Math.min(a[1], b[1]);
  const bottom = Math.max(a[1], b[1]);
  if (!(left < right) || !(top < bottom)) return null;
  return [left, top, right, bottom];
}

// Use the same picture fractions as the drag preview. The dock supplies a
// private copy in display orientation, so the outline never marks the stream.
export function annotateFlag(picture, region) {
  if (!picture) return null;
  const { width, height } = picture;
  const [x, y, right, bottom] = region.map((v, i) => Math.floor(v * (i % 2 ? height : width)));
  const w = right - x, h = bottom - y;
  if (!(w > 0 && h > 0)) return null;
  // Match outlineRegion in flags.go, keeping all four edges inside the PNG.
  const ctx = picture.getContext('2d');
  const stroke = Math.min(w, h, Math.max(3, Math.floor(width / 200)));
  ctx.fillStyle = '#ff2d2d';
  ctx.fillRect(x, y, w, stroke);
  ctx.fillRect(x, bottom - stroke, w, stroke);
  ctx.fillRect(x, y, stroke, h);
  ctx.fillRect(right - stroke, y, stroke, h);
  return { dataUrl: picture.toDataURL('image/png'), width, height, box: { x, y, w, h } };
}

// requestBody({note, region, watch, to}) -> the POST /api/flags body. The
// note is trimmed and cut to the server's limit, and an empty note, no
// region, no watch and no to are left out, as the server treats absent as
// "not given".
export function requestBody({ note = '', region = null, watch = false, to = null } = {}) {
  const body = {};
  const n = String(note).trim();
  if (n) body.note = Array.from(n).slice(0, MAX_NOTE).join('');
  if (region) body.region = region.slice();
  if (watch) body.watch = true;
  if (to) body.to = { ...to };
  return body;
}

// AUTO is the menu's key for "no to: the server picks".
export const AUTO = 'auto';
// TO_KEY is where the last explicit choice is remembered.
export const TO_KEY = 'loupe.flagTo';

// sessionLabel(r) -> an {agent, session} as the menu and the toast name it.
export function sessionLabel(r) {
  if (!r) return '';
  if (!r.session) return r.agent || '';
  return `${r.agent || 'agent'} ${String(r.session).slice(0, 8)}`;
}

// sendOptions(listeners, destinations) -> [{key, label, to, sent}], the
// Send-to menu from GET /api/flags/listeners and /api/flags/destinations:
// Auto when the server has a pick, the listening sessions and the holder,
// a new thread in each T3 project, then commands and webhooks. sent is how
// the toast names the choice. Only sessions with an id are listed: loupe
// mcp always sends one, and a flag for any other reaches nobody.
export function sendOptions(listeners, destinations) {
  const out = [];
  const seen = new Set();
  const add = (key, label, to, sent) => {
    if (seen.has(key)) return;
    seen.add(key);
    out.push({ key, label, to, sent: sent || label });
  };
  const l = listeners || {};
  if (l.pick && l.pick.session) add(AUTO, `Auto (${sessionLabel(l.pick)})`, null, sessionLabel(l.pick));
  const holderKey = l.holder && l.holder.session ? `s:${l.holder.session}` : '';
  const session = (r) => {
    if (!r || !r.session) return;
    const key = `s:${r.session}`;
    const name = sessionLabel(r);
    add(key, key === holderKey ? `${name} (holds it)` : name, { agent: r.agent || '', session: r.session }, name);
  };
  for (const r of l.listeners || []) session(r);
  session(l.holder);
  const d = destinations || {};
  for (const p of (d.t3 && d.t3.projects) || []) {
    if (!p || !p.path) continue;
    const name = p.name || p.path;
    add(`p:${p.path}`, `New thread in ${name}`, { t3Project: p.path }, `a new thread in ${name}`);
  }
  for (const c of d.commands || []) if (c && c.name) add(`c:${c.name}`, c.label || c.name, { command: c.name });
  for (const w of d.webhooks || []) if (w && w.name) add(`w:${w.name}`, w.label || w.name, { webhook: w.name });
  return out;
}

// chooseKey(options, current, remembered) -> the menu's selection: what the
// person already picked, else Auto, else their last choice, else nothing.
export function chooseKey(options, current, remembered) {
  const has = (k) => k && options.some((o) => o.key === k);
  if (has(current)) return current;
  if (has(AUTO)) return AUTO;
  if (has(remembered)) return remembered;
  return '';
}

// flagShortcut(e) -> true for Alt+Meta+F (Mac) and Alt+Ctrl+F elsewhere.
// Read by key position, since Alt changes the character F types.
export function flagShortcut(e) {
  if (!e || !e.altKey || e.shiftKey) return false;
  if (!(e.metaKey || e.ctrlKey)) return false;
  return e.code === 'KeyF';
}

// errorText(res) -> the server's own `error` string, or a status line.
async function errorText(res) {
  return errorOf(await bodyOf(res), res);
}

async function bodyOf(res) {
  try { return await res.json(); } catch { return null; /* not JSON */ }
}

function errorOf(j, res) {
  if (j && typeof j.error === 'string' && j.error) return j.error;
  return `${res.status || 'failed'}`;
}

// mount(layer, deps) -> { run(), toggle(capture?), off(), on(), watching(), relayout(),
//   onTargetSwitch() }
//
// deps:
//   doc -- the document.
//   host -- the pane's root; the panel and the pill go in it.
//   targetId() -- the pane's target.
//   pictureRect() -- the canvas's on-screen rect.
//   fetch(url, init) -- window.fetch.
//   headers() -- the pane's viewer headers, so the server counts the request
//     as the person's.
//   beforeEnter() -- optional; the page leaves zoom first.
//   focusNote() -- optional; whether to focus the note on entering. A phone's
//     keyboard would cover the picture the person is about to box, so the page
//     says no on a coarse pointer.
//   onToggle(on) -- optional.
//   onFlagRaised(id, target) -- optional; a flag was filed on target.
//   toast -- the shared #toast element.
//   report(obj) -- client telemetry.
//   storage -- optional; localStorage, where the last Send-to choice is kept.
export function mount(layer, deps) {
  const doc = deps.doc;
  const report = deps.report || (() => {});
  const storage = () => {
    try { return deps.storage !== undefined ? deps.storage : globalThis.localStorage; } catch { return null; }
  };
  const remembered = () => {
    try { const st = storage(); return (st && st.getItem(TO_KEY)) || ''; } catch { return ''; }
  };
  const remember = (key) => {
    try { const st = storage(); if (st) st.setItem(TO_KEY, key); } catch { /* private window */ }
  };
  const mk = (tag, cls, text) => {
    const e = doc.createElement(tag);
    if (cls) e.className = cls;
    if (text != null) e.textContent = text;
    return e;
  };

  // Layer: the picture-sized clip, the box with its dimming shadow, the hint.
  const pic = mk('div', 'flagPic');
  const box = mk('div', 'flagBox');
  box.hidden = true;
  pic.appendChild(box);
  const hint = mk('div', 'flagHint', "Drag to box what's off");
  layer.append(pic, hint);
  layer.hidden = true;

  // Panel.
  const panel = mk('div', 'flagPanel');
  panel.setAttribute('role', 'dialog');
  panel.setAttribute('aria-label', 'Flag for agent');
  panel.hidden = true;
  const title = mk('div', 'flagTitle', 'Flag for agent');
  const note = mk('textarea', 'flagNote');
  note.rows = 2;
  note.maxLength = MAX_NOTE;
  note.setAttribute('placeholder', 'What looks off? (optional)');
  note.setAttribute('aria-label', 'Note for the agent');
  const watchRow = mk('label', 'flagWatchRow');
  const watchBox = mk('input');
  watchBox.type = 'checkbox';
  watchRow.append(watchBox, mk('span', null, 'Watch while I reproduce it'));
  const toRow = mk('label', 'flagToRow');
  const toSelect = mk('select', 'flagTo');
  toSelect.setAttribute('aria-label', 'Send to');
  toRow.append(mk('span', null, 'Send to'), toSelect);
  const errLine = mk('p', 'flagError');
  errLine.setAttribute('role', 'alert');
  errLine.hidden = true;
  const clearBtn = mk('button', 'flagBtn', 'Clear Box');
  clearBtn.type = 'button';
  clearBtn.hidden = true;
  const cancelBtn = mk('button', 'flagBtn', 'Cancel');
  cancelBtn.type = 'button';
  const sendBtn = mk('button', 'flagBtn flagSend', 'Send');
  sendBtn.type = 'button';
  const spacer = mk('span', 'flagSpacer');
  const actions = mk('div', 'flagActions');
  actions.append(clearBtn, spacer, cancelBtn, sendBtn);
  panel.append(title, note, watchRow, toRow, errLine, actions);

  // Pill while a watch runs.
  const pill = mk('div', 'flagPill');
  pill.setAttribute('role', 'status');
  pill.hidden = true;
  const stopBtn = mk('button', 'flagStop', 'Stop');
  stopBtn.type = 'button';
  pill.append(mk('span', 'flagDot'), mk('span', 'flagPillText', 'Agent is watching your input'), stopBtn);

  (deps.host || doc.body).append(panel, pill);

  let isOn = false;
  let hostFlag = null;
  let region = null;      // [l, t, r, b] fractions, or null
  let preview = null;     // the box while a drag is in progress
  let drag = null;        // {id, x, y, start}
  let sending = false;
  let watchId = null;     // the open flag's id while a watch runs
  let watchSent = '';     // who the watched flag went to, for Stop's toast
  let gen = 0;            // bumps on exit, so a send that lands late is dropped
  let listeners = null;   // GET /api/flags/listeners, null until it answers
  let destinations = null;
  let options = [];       // sendOptions of the two
  let toKey = '';         // the menu's selection

  // fillMenu rebuilds the Send-to menu, keeping the person's choice.
  function fillMenu() {
    options = sendOptions(listeners, destinations);
    toKey = chooseKey(options, toKey, remembered());
    let empty = 'Loading…';
    if (listeners) empty = options.length ? 'Pick who gets it' : 'Nobody is listening';
    const kids = [];
    if (!toKey) {
      const o = mk('option', null, empty);
      o.value = '';
      kids.push(o);
    }
    for (const opt of options) {
      const o = mk('option', null, opt.label);
      o.value = opt.key;
      kids.push(o);
    }
    toSelect.replaceChildren(...kids);
    toSelect.value = toKey;
  }

  // loadMenu asks who could get the flag. Neither answer gates Send: until
  // the listeners answer, a flag goes without to and the server picks.
  function loadMenu() {
    const mine = gen;
    const id = encodeURIComponent(deps.targetId() || '');
    const get = async (url) => {
      const res = await deps.fetch(url, { headers: deps.headers ? deps.headers() : {} });
      if (!res.ok) throw new Error(`${res.status}`);
      return res.json();
    };
    get(`/api/flags/listeners?target=${id}`).then((j) => {
      if (mine !== gen || !j) return;
      listeners = j;
      fillMenu();
    }).catch(() => {});
    get('/api/flags/destinations').then((j) => {
      if (mine !== gen || !j) return;
      destinations = j;
      fillMenu();
    }).catch(() => {});
  }

  function shown() { return preview || region; }

  // paint draws the box and the hint, and the panel's buttons. The box is
  // placed as percentages of the layer, so a zoom transform on the wrap, which
  // scales both, changes nothing here.
  function paint() {
    const lr = layer.getBoundingClientRect();
    const pr = deps.pictureRect();
    if (lr && pr && lr.width > 0 && lr.height > 0) {
      pic.style.left = `${((pr.left - lr.left) / lr.width) * 100}%`;
      pic.style.top = `${((pr.top - lr.top) / lr.height) * 100}%`;
      pic.style.width = `${(pr.width / lr.width) * 100}%`;
      pic.style.height = `${(pr.height / lr.height) * 100}%`;
    }
    const r = shown();
    box.hidden = !r;
    if (r) {
      box.style.left = `${r[0] * 100}%`;
      box.style.top = `${r[1] * 100}%`;
      box.style.width = `${(r[2] - r[0]) * 100}%`;
      box.style.height = `${(r[3] - r[1]) * 100}%`;
    }
    hint.hidden = !!r;
    clearBtn.hidden = !region;
    sendBtn.textContent = watchBox.checked ? 'Send and Watch' : 'Send';
    sendBtn.disabled = sending;
  }

  function setError(text) {
    errLine.textContent = text || '';
    errLine.hidden = !text;
  }

  // Only a host command supplies a callback in place of the panel.
  function enter(capture) {
    // A local command takes over even if the host already armed a drag.
    if (hostFlag && !capture) exit();
    if (isOn || !deps.targetId()) return;
    if (deps.beforeEnter) deps.beforeEnter();
    isOn = true;
    hostFlag = capture;
    region = null;
    preview = null;
    drag = null;
    sending = false;
    note.value = '';
    watchBox.checked = false;
    listeners = null;
    destinations = null;
    toKey = '';
    if (!hostFlag) fillMenu();
    setError('');
    layer.hidden = false;
    panel.hidden = !!hostFlag;
    paint();
    if (!hostFlag) {
      loadMenu();
      if (!deps.focusNote || deps.focusNote()) note.focus();
    }
    if (deps.onToggle) deps.onToggle(true);
    report({ event: 'flag-open' });
  }

  function exit() {
    if (!isOn) return;
    isOn = false;
    hostFlag = null;
    gen++;
    drag = null;
    preview = null;
    region = null;
    sending = false;
    layer.hidden = true;
    panel.hidden = true;
    if (deps.onToggle) deps.onToggle(false);
  }

  async function send() {
    if (!isOn || hostFlag || sending) return;
    const opt = options.find((o) => o.key === toKey) || null;
    if (listeners && !opt) {
      setError(options.length ? 'Pick who gets it.' : 'No agent is listening and no destination is set up, so nobody would get this flag.');
      return;
    }
    const watch = watchBox.checked;
    const body = requestBody({ note: note.value, region, watch, to: opt && opt.to });
    const mine = gen;
    const target = deps.targetId() || '';
    sending = true;
    setError('');
    paint();
    try {
      const res = await deps.fetch(`/api/flags?target=${encodeURIComponent(target)}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', ...(deps.headers ? deps.headers() : {}) },
        body: JSON.stringify(body),
      });
      if (mine !== gen) return;
      if (!res.ok) {
        const j = await bodyOf(res);
        if (mine !== gen) return;
        if (res.status === 409 && j && j.code === 'toRequired') {
          // Nobody fits now: the person picks from who is there.
          listeners = { listeners: j.listeners || [] };
          toKey = '';
          fillMenu();
          sending = false;
          setError(options.length ? 'Nobody to send this to yet. Pick who gets it.' : 'No agent is listening and no destination is set up, so nobody would get this flag.');
          paint();
          return;
        }
        throw new Error(errorOf(j, res));
      }
      const flag = await res.json();
      // Before the check below: a flag filed as the sheet closed is still filed.
      if (deps.onFlagRaised && flag && flag.id != null) deps.onFlagRaised(flag.id, target);
      if (mine !== gen) return;
      report({ event: 'flag-sent', watch, region: !!region, note: !!body.note, to: opt ? (opt.to ? opt.key.slice(0, 1) : AUTO) : '' });
      if (opt && opt.to) remember(opt.key);
      let sent = opt && opt.to ? opt.sent : '';
      if (!sent && flag && flag.for) sent = sessionLabel(flag.for);
      const watching = watch && flag && flag.watching !== false && flag.id != null;
      exit();
      if (watching) {
        watchId = flag.id;
        watchSent = sent;
        pill.hidden = false;
      } else {
        showToast(deps.toast, sent ? `Flag sent to ${sent}` : 'Flag sent');
      }
    } catch (err) {
      if (mine !== gen) return;
      sending = false;
      setError(`Could not send: ${err && err.message ? err.message : err}`);
      paint();
    }
  }

  async function stop() {
    if (watchId == null) return;
    const id = watchId;
    stopBtn.disabled = true;
    try {
      const res = await deps.fetch(`/api/flags/end?id=${encodeURIComponent(id)}`, {
        method: 'POST',
        headers: deps.headers ? deps.headers() : {},
      });
      if (res.status === 404) {
        // Deleted, or pushed out by newer flags: no end can reach it now.
        watchId = null;
        pill.hidden = true;
        showToast(deps.toast, 'Watch ended: the flag was deleted');
        return;
      }
      if (!res.ok) throw new Error(await errorText(res));
      watchId = null;
      pill.hidden = true;
      showToast(deps.toast, watchSent ? `Flag sent to ${watchSent}` : 'Flag sent');
      report({ event: 'flag-end' });
    } catch (err) {
      showToast(deps.toast, `Could not stop: ${err && err.message ? err.message : err}`);
    } finally {
      stopBtn.disabled = false;
    }
  }

  // Pointer drags. The layer is above the canvas, so none of this reaches the
  // device. A press that moves less than SLOP is a click and clears the box.
  layer.addEventListener('pointerdown', (ev) => {
    if (!isOn || drag) return;
    if (ev.button != null && ev.button > 0) return;
    if (ev.preventDefault) ev.preventDefault();
    try { if (layer.setPointerCapture) layer.setPointerCapture(ev.pointerId); } catch { /* not capturable */ }
    drag = {
      id: ev.pointerId,
      x: ev.clientX,
      y: ev.clientY,
      start: fractionAt(deps.pictureRect(), ev.clientX, ev.clientY),
      moved: false,
    };
  });
  layer.addEventListener('pointermove', (ev) => {
    if (!drag || ev.pointerId !== drag.id) return;
    if (!drag.moved && Math.hypot(ev.clientX - drag.x, ev.clientY - drag.y) < SLOP) return;
    drag.moved = true;
    preview = regionOf(drag.start, fractionAt(deps.pictureRect(), ev.clientX, ev.clientY));
    paint();
  });
  layer.addEventListener('pointerup', (ev) => {
    if (!drag || ev.pointerId !== drag.id) return;
    const d = drag;
    drag = null;
    preview = null;
    const selection = d.moved ? regionOf(d.start, fractionAt(deps.pictureRect(), ev.clientX, ev.clientY)) : null;
    if (hostFlag && selection) {
      const capture = hostFlag;
      exit();
      capture(selection);
      return;
    }
    region = selection;
    paint();
  });
  layer.addEventListener('pointercancel', (ev) => {
    if (!drag || ev.pointerId !== drag.id) return;
    drag = null;
    preview = null;
    paint();
  });

  clearBtn.addEventListener('click', () => { region = null; paint(); });
  cancelBtn.addEventListener('click', exit);
  sendBtn.addEventListener('click', send);
  stopBtn.addEventListener('click', stop);
  watchBox.addEventListener('change', paint);
  toSelect.addEventListener('change', () => {
    toKey = toSelect.value || '';
    setError('');
  });
  note.addEventListener('keydown', (ev) => {
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.isComposing) {
      if (ev.preventDefault) ev.preventDefault();
      send();
    }
  });
  doc.addEventListener('keydown', (ev) => {
    if (isOn && ev.key === 'Escape') exit();
  });

  return {
    on: () => isOn,
    watching: () => watchId != null,
    run: () => enter(),
    toggle: (capture) => {
      if (isOn && (!hostFlag || capture)) exit();
      else enter(capture);
    },
    off: exit,
    relayout: () => { if (isOn) paint(); },
    // A target switch ends the pane's flag mode and, best effort, its watch:
    // the watch was of the old target's input.
    onTargetSwitch() {
      exit();
      if (watchId != null) stop();
    },
  };
}
