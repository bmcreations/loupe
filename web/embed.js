// Embedded view: loupe inside another app's webview (?embed=1), such as the
// VS Code extension or a T3 Code tab.
//
// testdata/embed/messages.json holds the bridge's cases, which the host side is
// tested against too, and testdata/embed/follow-cases.json the follow ones.
//
// The helpers are pure; mount() owns the window. An embedded view never sizes
// its window, never posts to an origin that has not said hello, and never puts
// a token, code or cookie in a message. Screen content leaves the view on a
// likely-source search or a capture requested from the dock or host.

const PARAM = 'embed';
const VERSION = 1;
const ACTIONS = ['flag', 'inspect', 'capture', 'home', 'rotate', 'keyboard', 'takeover'];
const THEME_KEYS = ['bg', 'surface', 'border', 'fg', 'muted', 'accent'];

// After a switch, the least time before another automatic one.
const DWELL_MS = 3000;
// How long the view stays on a device whose followed claim has ended.
const ENDED_HOLD_MS = 10000;

const WAIT_MS = 25000;
const RETRY_MIN_MS = 1000;
const RETRY_MAX_MS = 30000;
// The longest one switch may keep the next one waiting.
const SWITCH_MAX_MS = 10000;

// Below this many CSS px there is no stream, only a request to widen the panel.
const MIN_WIDTH = 240;

// The longest id, text or desc a loupe.likelySource carries.
const LIKELY_MAX = 512;

const isObject = (v) => !!v && typeof v === 'object' && !Array.isArray(v);
const isText = (v) => typeof v === 'string' && v !== '';
const positiveInteger = (v) => Number.isInteger(v) && v > 0;
// A field too long or with a control character is left empty: a source file
// has no such literal.
const likelyField = (v) => (typeof v === 'string' && v.length <= LIKELY_MAX && !/[\x00-\x1f]/.test(v) ? v : '');

// isEmbed reports whether a query string asks for the embedded view.
// index.html's prepaint keeps the same rule by hand.
export function isEmbed(search) {
  return new URLSearchParams(search || '').has(PARAM);
}

// parseFollowMode returns 'active' or 'session:<id>' when value is one of
// those, and null for anything else.
export function parseFollowMode(value) {
  if (value === 'active') return value;
  return typeof value === 'string' && /^session:\S+$/.test(value) ? value : null;
}

// Only numeric color components may enter a theme. In particular a CSS
// variable or nested function must never resolve against the viewer's page.
const number = /[+-]?(?:\d*\.)?\d+(?:e[+-]?\d+)?/i;
const channel = new RegExp('^' + number.source + '%?$', 'i');
const hue = new RegExp('^' + number.source + '(?:deg|grad|rad|turn)?$', 'i');
function literalColor(value) {
  if (!isText(value)) return false;
  if (/^#(?:[\da-f]{3,4}|[\da-f]{6}|[\da-f]{8})$/i.test(value)) return true;
  const match = /^(rgba?|hsla?|oklch)\(([^()]+)\)$/i.exec(value);
  if (!match) return false;
  const fn = match[1].toLowerCase(), body = match[2];
  const legacy = body.includes(',');
  let parts, alpha;
  if (legacy) {
    if (fn === 'oklch') return false;
    parts = body.split(',').map((part) => part.trim());
    if (parts.length === 4) alpha = parts.pop();
  } else {
    const split = body.split('/');
    if (split.length > 2) return false;
    parts = split[0].trim().split(/\s+/);
    alpha = split[1]?.trim();
  }
  if (parts.length !== 3 || (alpha !== undefined && !channel.test(alpha))) return false;
  const [a, b, c] = parts;
  if (fn === 'oklch') return channel.test(a) && channel.test(b) && hue.test(c);
  if (fn.startsWith('hsl')) return hue.test(a) && channel.test(b) && channel.test(c)
    && (!legacy || (b.endsWith('%') && c.endsWith('%')));
  return parts.every((v) => channel.test(v) && (!legacy || v.endsWith('%') === a.endsWith('%')));
}

// parseHostMessage returns only the fields the bridge defines.
export function parseHostMessage(data) {
  if (!isObject(data)) return null;
  // Keep parsing legacy follow messages, but hostMessage requires the envelope.
  if (data.type === 'loupe.follow' && !('v' in data) && !('nonce' in data)) {
    const mode = parseFollowMode(data.mode);
    return mode && { type: data.type, mode };
  }
  if (data.v !== VERSION || !isText(data.nonce)) return null;
  const msg = { type: data.type, v: VERSION, nonce: data.nonce };
  if (data.type === 'loupe.hello') {
    // A host that can search its project for a node says so.
    if (data.likelySource === true) msg.likelySource = true;
    if (data.hostActions === true) msg.hostActions = true;
    return msg;
  }
  if (data.type === 'loupe.follow') {
    const mode = parseFollowMode(data.mode);
    return mode && { ...msg, mode };
  }
  if (data.type === 'loupe.theme' && isObject(data.theme) && Object.getPrototypeOf(data.theme) === Object.prototype) {
    const theme = {};
    for (const [key, value] of Object.entries(data.theme)) {
      if (!THEME_KEYS.includes(key) || !literalColor(value)) return null;
      theme[key] = value;
    }
    return { ...msg, theme };
  }
  if (data.type === 'loupe.action' && ACTIONS.includes(data.action)) {
    return { ...msg, action: data.action };
  }
  if (data.type === 'loupe.selectTarget' && (data.target === null || isText(data.target))) {
    return { ...msg, target: data.target };
  }
  return null;
}

// acceptsHostEvent reports whether a message event may be acted on.
// Only the parent can establish the origin and nonce. An opaque origin
// cannot receive a reply addressed to that window alone.
export function acceptsHostEvent(event, ctx) {
  return hostMessage(event, ctx) !== null;
}

function hostMessage(event, { parent, self, hostOrigin, nonce }) {
  if (!parent || parent === self || event.source !== parent) return null;
  if (!event.origin || event.origin === 'null' || (hostOrigin && event.origin !== hostOrigin)) return null;
  const msg = parseHostMessage(event.data);
  if (!msg || msg.v !== VERSION) return null;
  if (msg.type !== 'loupe.hello' && (!hostOrigin || msg.nonce !== nonce)) return null;
  return msg;
}

// The host's picker needs the agent's name, never the other claims' sessions.
function targetSummary(row) {
  const target = { id: row.id, name: row.label || row.name || row.id, claim: null };
  const platform = row.os || row.platform;
  if (isText(platform)) target.platform = platform;
  if (isText(row.state)) target.state = row.state;
  if (row.claim) target.claim = isText(row.claim.agent) ? { agent: row.claim.agent } : {};
  return target;
}

// viewMessage drops any field the bridge does not define.
export function viewMessage(type, fields) {
  const f = fields || {};
  switch (type) {
    case 'loupe.ready':
      return { type, v: VERSION, nonce: f.nonce, capabilities: (f.capabilities || []).filter(isText) };
    case 'loupe.state': {
      const msg = {
        type,
        target: f.target || null,
        label: f.label || '',
        follow: f.follow || null,
        paused: !!f.paused,
        claim: f.claim ? { agent: f.claim.agent || '', session: f.claim.session || '' } : null,
        state: f.state,
      };
      if (Array.isArray(f.targets)) msg.targets = f.targets.map(targetSummary);
      for (const key of ['humanHeld', 'inspectActive', 'flagActive']) {
        if (typeof f[key] === 'boolean') msg[key] = f[key];
      }
      return msg;
    }
    case 'loupe.captured': {
      const { nonce, target, dataUrl, width, height } = f;
      if (!isText(nonce) || !isText(target) || !positiveInteger(width) || !positiveInteger(height)
        || !isText(dataUrl) || !/^data:image\/png;base64,[a-zA-Z0-9+/]+={0,2}$/.test(dataUrl)) return null;
      return { type, v: VERSION, nonce, target, dataUrl, width, height };
    }
    case 'loupe.openSource':
      if (!isRelativeFile(f.file) || !positiveInteger(f.line)) return null;
      return { type, file: f.file, line: f.line };
    case 'loupe.likelySource': {
      const msg = { type, id: likelyField(f.id), text: likelyField(f.text), desc: likelyField(f.desc), parentId: likelyField(f.parentId) };
      return msg.id || msg.text || msg.desc ? msg : null;
    }
    case 'loupe.flagRaised':
      return { type, flagId: f.flagId, target: f.target };
    default:
      return null;
  }
}

// isRelativeFile is false for an absolute path, on any system, and for one
// that climbs out of the workspace.
function isRelativeFile(file) {
  return isText(file) && !/^[\\/]|^[A-Za-z][A-Za-z0-9+.-]*:/.test(file) && !file.split(/[\\/]/).includes('..');
}

// parseSource turns a node's source, 'MessageList.kt:661', into {file, line}.
// It is null without a line, and for an absolute path or one with '..'.
export function parseSource(source) {
  const m = typeof source === 'string' && /^(.+):(\d+)$/.exec(source);
  if (!m || !isRelativeFile(m[1]) || !positiveInteger(Number(m[2]))) return null;
  return { file: m[1], line: Number(m[2]) };
}

// followStart is the state followStep begins from, for a mode.
export function followStart(mode) {
  return {
    mode,
    // What the view shows: null before the first answer, then 'target',
    // 'waiting' or 'blocked'. shown is the device for 'target' and 'blocked'.
    view: null,
    shown: null,
    paused: false,
    // The switch that has not finished, and a pick made while it runs.
    inFlight: null,
    next: null,
    // The latest answer, and whether the shown device is still up. A switch
    // starts it as up, and only an answer changes that.
    answer: null,
    running: false,
    // The claim the shown device was followed for. Null once it has ended.
    followed: null,
    switchedAt: -Infinity,
    holdUntil: -Infinity,
    // Resume was pressed: the next automatic switch waits for nothing.
    hurry: false,
    // When a switch being held back falls due, for the caller's timer.
    due: null,
  };
}

// followStep takes one event at a time in milliseconds and returns
// {state, action}. The state is followStep's own; callers only pass it back.
//
// Events, one key each:
//   {answer: FollowResponse, running, claim}
//                   running: the shown target is still up. claim: the claim
//                   GET /api/targets has on it, null for none, and left out
//                   when that is not known
//   {picked: id}    the person chose a target: go there and pause following
//   {resumed: true} the person pressed Resume
//   {switched: id}  the switch asked for has finished
//   {tick: true}    time passed
//
// Actions, or null to leave the view alone:
//   {switch: id}    switch, on the path a person's own switch takes
//   {blocked: id}   show why this target cannot be streamed
//   {waiting: true} show the waiting text and the target list, with no
//                   transport open: there is nothing to follow, or the target
//                   is not ready yet (readiness 'waiting')
//
// A newer claim switches once 3 s have passed since the last {switched}. When the
// followed claim is seen to end, the view stays 10 s from that answer, even if
// a newer claim arrives meanwhile, then switches to the latest answer's target.
// That includes a claim that ends after a newer one has passed it, which only
// the event's claim shows: the answer names the newer one either way.
// A new claim on the shown target ends the hold.
// A waiting target gets its {switch} from the first answer that says it is
// ready, and only one.
// No second switch is returned until the first one's {switched}.
// Neither wait applies once the shown device is gone: there is nothing to stay on.
export function followStep(state, now, event) {
  const s = { ...state };
  if ('answer' in event) {
    s.answer = event.answer;
    s.running = !!event.running;
    noteClaim(s, now, event.claim);
  } else if ('picked' in event) {
    s.paused = true;
    s.hurry = false;
    s.due = null;
    if (s.inFlight) {
      s.next = event.picked === s.inFlight ? null : event.picked;
      return { state: s, action: null };
    }
    if (s.view === 'target' && s.shown === event.picked) return { state: s, action: null };
    return { state: s, action: goTo(s, event.picked) };
  } else if ('resumed' in event) {
    s.paused = false;
    s.next = null;
    s.hurry = true;
    s.followed = null;
    s.holdUntil = -Infinity;
    noteClaim(s, now);
  } else if ('switched' in event) {
    if (event.switched !== s.inFlight) return { state: s, action: null };
    s.inFlight = null;
    s.switchedAt = now;
    if (s.next) {
      const id = s.next;
      s.next = null;
      return { state: s, action: goTo(s, id) };
    }
  }
  return { state: s, action: decide(s, now) };
}

function goTo(s, id) {
  s.inFlight = id;
  s.view = 'target';
  s.shown = id;
  s.running = true;
  s.followed = null;
  s.holdUntil = -Infinity;
  s.due = null;
  return { switch: id };
}

// noteClaim keeps the followed claim in step with the latest answer, and
// starts the hold when that claim has ended. claim is the event's.
function noteClaim(s, now, claim) {
  const a = s.answer;
  if (!a || s.view !== 'target') return;
  if (a.target === s.shown) {
    s.followed = a;
    s.holdUntil = -Infinity;
    return;
  }
  if (!s.followed || !(claimEnded(s.followed, a) || claimGone(s.followed, claim))) return;
  s.followed = null;
  s.holdUntil = now + ENDED_HOLD_MS;
}

// claimEnded tells a followed claim that ended from one a newer claim passed.
// The server picks the newest claim, then the newest agent input, then a boot,
// so anything older or lower than what was followed means that is gone.
const RANK = { claim: 3, driven: 2, boot: 1 };
function claimEnded(followed, a) {
  const was = RANK[followed.reason] || 0, is = RANK[a.reason] || 0;
  if (!a.target || is < was) return true;
  if (is > was) return false;
  return !(Date.parse(a.since) > Date.parse(followed.since));
}

// claimGone reports whether the shown device no longer has the claim it was
// followed for: it has none, or one taken since.
function claimGone(followed, claim) {
  if (followed.reason !== 'claim' || claim === undefined) return false;
  return !claim
    || (claim.agent || '') !== (followed.agent || '')
    || (claim.session || '') !== (followed.session || '')
    || Date.parse(claim.since) !== Date.parse(followed.since);
}

function decide(s, now) {
  s.due = null;
  const a = s.answer;
  if (s.paused || s.inFlight || !a) return null;
  const showing = s.view === 'target' && s.running;
  if (!a.target) {
    s.hurry = false;
    return showing ? null : wait(s);
  }
  const here = s.view === 'target' && s.shown === a.target;
  if (here && a.readiness === 'ready') {
    s.hurry = false;
    return null;
  }
  if (!here && showing && !s.hurry) {
    const due = Math.max(s.switchedAt + DWELL_MS, s.holdUntil);
    if (now < due) {
      s.due = due;
      return null;
    }
  }
  s.hurry = false;
  if (a.readiness === 'ready') {
    const action = goTo(s, a.target);
    s.followed = a;
    return action;
  }
  if (a.readiness !== 'blocked') return wait(s);
  if (s.view === 'blocked' && s.shown === a.target) return null;
  s.view = 'blocked';
  s.shown = a.target;
  s.followed = null;
  return { blocked: a.target };
}

function wait(s) {
  if (s.view === 'waiting') return null;
  s.view = 'waiting';
  s.shown = null;
  s.followed = null;
  return { waiting: true };
}

// createSwitcher turns the pane's own switch, which reports back through its
// hooks, into the promise mount waits for. go(id) starts the switch, and
// returns true when the view was already there. settled(id) is called when a
// connection to id opened, failed or closed. A handshake that never answers
// stops holding up the next switch after SWITCH_MAX_MS; the pane's connection
// generation drops it if it lands later (trap 41).
export function createSwitcher({ go, setTimeout, clearTimeout }) {
  let pending = null;
  function finish() {
    const p = pending;
    pending = null;
    clearTimeout(p.timer);
    p.resolve();
  }
  return {
    to(id) {
      if (pending) finish();
      return new Promise((resolve) => {
        if (go(id) === true) { resolve(); return; }
        pending = { id, resolve, timer: setTimeout(finish, SWITCH_MAX_MS) };
      });
    },
    settled(id) { if (pending && pending.id === id) finish(); },
  };
}

// tooNarrow reports whether a stage this wide shows a stream at all.
export function tooNarrow(width) { return width < MIN_WIDTH; }

// What to do about an empty device list, on either platform.
export const START_HELP = 'Start an iOS simulator or an Android emulator, or plug in a phone.';

// viewState is the overlay for a view (onView's argument), in states.js's
// shape, or null when the stream shows. rows is GET /api/targets' list, and
// listed is false until it has been read once, so an unread list is not called
// empty. pick is false for a page that may not choose a device. An action with
// a target picks that device; 'pick' opens the picker.
export function viewState(v, { rows, listed = true, narrow = false, pick = true }) {
  if (narrow) {
    return {
      key: 'embedNarrow', trace: 'Widen the panel', icon: 'warning',
      title: 'Widen the panel', body: 'There is not enough room here to show a device.', actions: [],
    };
  }
  if (v.view === 'target') return null;
  if (v.view === 'blocked') {
    const row = rows.find((t) => t.id === v.target);
    const body = (row && row.reason)
      || (row && row.handsOff ? 'This device is marked hands off.' : 'This device is not available.');
    return {
      key: 'embedBlocked', trace: 'Follow blocked', icon: 'warning',
      title: `Can\u2019t show ${(row && row.label) || v.target}`, body,
      actions: pick ? [{ id: 'pick', label: 'Pick another device' }] : [],
    };
  }
  if (!v.booting && listed && !rows.length) {
    return {
      key: 'embedEmpty', trace: 'No targets', icon: 'add', title: 'No devices yet',
      body: `${START_HELP} ${v.unsupported
        ? 'This version of loupe can\u2019t follow an agent.'
        : 'When an agent claims a device, it opens here by itself.'}`,
      actions: [],
    };
  }
  const booting = v.booting && ((rows.find((t) => t.id === v.booting) || {}).label || v.booting);
  let title = 'Waiting for an agent to claim or boot a device';
  let body = 'It opens here when one does.';
  if (booting) {
    title = `${booting} is starting`;
    body = 'It opens here when it is ready.';
  } else if (v.unsupported) body = 'This version of loupe can\u2019t follow an agent. Pick a device, or update loupe.';
  // The device already on its way is not offered as a choice.
  const open = pick ? rows.filter((t) => t.id !== v.booting && t.available !== false && t.state !== 'creating') : [];
  return {
    key: 'embedWaiting', trace: 'Waiting to follow', icon: 'progress', title, body,
    actions: open.map((t) => ({ id: `target:${t.id}`, target: t.id, label: t.label || t.id })),
  };
}

// mount runs the bridge and following for win's page. deps is what app.js
// already has:
//   getJSON(path)         an authenticated GET; rejects with .status set when
//                         the server answered with an error
//   currentTarget()       the shown target's id, or null
//   switchTarget(id)      resolves once the one transport is on the new target
//   capabilities()        the server's list, for loupe.ready; may be a promise
//   targets()             GET /api/targets' rows, or null when that failed
//   hidden()              true while the page can draw nothing: answers wait
//                         until wake() (optional)
//   startTarget           the URL's target, opened when the server cannot
//                         follow (optional)
//   follow                false for a page that may not follow (optional)
//   onView(view)          {view, target, booting, paused, unsupported, mode}
//                         whenever one changes (optional)
//   onHosted({hostActions}) whether the host provides Flag, Inspect and Capture,
//                         on each valid hello (optional)
//   onTheme(theme)        host palette (optional)
//   onAction(name)        dock or host action, returns a PNG for capture (optional)
//   extraState()          {humanHeld, inspectActive, flagActive} (optional)
//   now()                 milliseconds (optional)
// It returns {active, following(), view(), picked(id), resume(), wake(),
// noteRows(rows), action(name), notify(), flagRaised(flagId, target), openSource(node),
// offersLikelySource(), likelySource(query), stop()}, which app.js calls and
// does nothing outside an embedded view.
export function mount(win, deps) {
  const search = win.location.search;
  if (!isEmbed(search)) {
    const idle = () => {};
    return {
      active: false, following: () => false, view: () => null,
      picked: idle, resume: idle, wake: idle, noteRows: idle, flagRaised: idle, openSource: idle, stop: idle,
      offersLikelySource: () => false, likelySource: idle, action: idle, notify: idle,
    };
  }

  const now = deps.now || (() => performance.now());
  const hidden = deps.hidden || (() => false);
  const mayFollow = deps.follow !== false;

  let stopped = false;
  let mode = mayFollow ? parseFollowMode(new URLSearchParams(search).get('follow')) : null;
  let state = followStart(mode);
  let rows = [];
  // {answer, listed} from while the page could not draw.
  let held = null;
  // The server has no follow route.
  let unsupported = false;
  let tickTimer = null;

  // ---- Bridge ----
  const parent = win.parent;
  let hostOrigin = null;
  let handshake = null;
  let lastState = '';

  function post(type, fields) {
    if (stopped || !handshake?.ready) return;
    const msg = viewMessage(type, fields);
    if (!msg) return;
    if (type === 'loupe.state') {
      const key = JSON.stringify(msg);
      if (key === lastState) return;
      lastState = key;
    }
    parent.postMessage(msg, hostOrigin);
  }

  async function sayReady(current) {
    let capabilities = [];
    try { capabilities = (await deps.capabilities()) || []; } catch (_) {}
    if (stopped || current !== handshake) return;
    current.ready = true;
    post('loupe.ready', { nonce: current.nonce, capabilities: [...new Set([...capabilities, 'theme', 'actions', 'targets'])] });
    lastState = '';
    postState();
  }

  function onMessage(event) {
    const msg = hostMessage(event, { parent, self: win, hostOrigin, nonce: handshake?.nonce });
    if (!msg) return;
    switch (msg.type) {
      case 'loupe.hello':
        if (!hostOrigin) hostOrigin = event.origin;
        // A retry keeps its queued captures. A nonce change invalidates them
        // even if the host later reuses the original nonce.
        if (msg.nonce !== handshake?.nonce) handshake = { nonce: msg.nonce, ready: false };
        handshake.finds = msg.likelySource === true;
        handshake.pending = sayReady(handshake);
        deps.onHosted?.({ hostActions: msg.hostActions === true });
        break;
      case 'loupe.follow':
        if (mayFollow) setMode(msg.mode);
        break;
      case 'loupe.theme':
        deps.onTheme?.(msg.theme);
        break;
      case 'loupe.action':
        action(msg.action);
        break;
      case 'loupe.selectTarget':
        if (msg.target === null) resume();
        else if (rows.some((row) => row.id === msg.target)) picked(msg.target);
        break;
    }
  }

  function action(name) {
    if (stopped || !ACTIONS.includes(name)) return;
    const current = handshake;
    const capture = deps.onAction?.(name);
    if (name === 'capture' && capture && current) {
      // A dock click can arrive while the server's capabilities are loading.
      const send = () => {
        if (current === handshake) post('loupe.captured', { ...capture, nonce: current.nonce });
      };
      if (current.ready) send();
      else current.pending.then(send);
    }
    postState();
  }

  // ---- What is shown ----
  function view() {
    // Without a mode the page is an ordinary viewer that never waits.
    const v = mode ? state.view || 'waiting' : 'target';
    const a = state.answer;
    return {
      view: v,
      target: v === 'target' ? state.shown || deps.currentTarget() : v === 'blocked' ? state.shown : null,
      booting: v === 'waiting' && a && a.target ? a.target : null,
      paused: !!mode && state.paused,
      unsupported,
      mode,
    };
  }

  function postState() {
    if (stopped || !handshake?.ready) return;
    const v = view();
    const target = v.target || v.booting;
    const row = rows.find((t) => t.id === target) || {};
    const a = state.answer;
    const claim = a && a.target === target && a.session ? a : row.claim;
    const extra = deps.extraState?.() || {};
    post('loupe.state', {
      target, label: target ? row.label || target : '', follow: mode, paused: v.paused, claim: target ? claim : null,
      state: v.booting ? 'booting' : v.view === 'target' && target ? 'streaming' : v.view === 'blocked' ? 'blocked' : 'waiting',
      targets: rows, humanHeld: !!extra.humanHeld, inspectActive: !!extra.inspectActive, flagActive: !!extra.flagActive,
    });
  }

  let lastView = '';
  function changed() {
    const v = view();
    const key = JSON.stringify(v);
    if (key !== lastView) {
      lastView = key;
      if (deps.onView) deps.onView(v);
    }
    postState();
  }

  // ---- Following ----
  function step(event) {
    if (stopped) return;
    const r = followStep(state, now(), event);
    state = r.state;
    clearTimer();
    if (state.due !== null) {
      tickTimer = win.setTimeout(() => { tickTimer = null; if (!hidden()) step({ tick: true }); }, Math.max(0, state.due - now()));
    }
    // The view changes before the switch starts, so the page is no longer
    // holding its transport closed when the pane connects.
    changed();
    if (r.action && r.action.switch) go(r.action.switch);
  }

  function clearTimer() {
    if (tickTimer !== null) win.clearTimeout(tickTimer);
    tickTimer = null;
  }

  function go(id) {
    Promise.resolve(deps.switchTarget(id)).catch(() => {}).then(() => step({ switched: id }));
  }

  async function refreshRows() {
    let list = null;
    try { list = await deps.targets(); } catch (_) {}
    if (list) rows = list;
    return !!list;
  }

  const isUp = (id) => {
    const t = rows.find((x) => x.id === id);
    return !!t && t.available !== false && !t.bootsOnOpen;
  };

  function take(answer, listed) {
    if (hidden()) { held = { answer, listed }; return; }
    held = null;
    const event = { answer, running: state.view === 'target' && state.running };
    // A list that could not be read says nothing about the shown device.
    if (listed && state.view === 'target') {
      event.running = isUp(state.shown);
      event.claim = (rows.find((t) => t.id === state.shown) || {}).claim || null;
    }
    step(event);
  }

  // pollGen ends a poll loop: a new mode starts another, and stop() none.
  let pollGen = 0;
  let sleeping = null;
  function sleep(ms) {
    return new Promise((resolve) => { sleeping = win.setTimeout(() => { sleeping = null; resolve(); }, ms); });
  }

  async function poll() {
    const gen = ++pollGen;
    if (sleeping !== null) { win.clearTimeout(sleeping); sleeping = null; }
    const live = () => !stopped && gen === pollGen;
    let after = null;
    let retry = RETRY_MIN_MS;
    while (live() && mode) {
      const params = new URLSearchParams({ mode, waitMs: String(WAIT_MS) });
      if (after !== null) params.set('after', String(after));
      const asked = now();
      let answer = null, status = 0;
      try { answer = await deps.getJSON(`/api/follow?${params}`); } catch (err) { status = (err && err.status) || 0; }
      if (!live()) return;
      if (!isObject(answer)) {
        // 404 and 501 are a server without the route. The view works as one
        // that only the person drives, and asks again now and then in case
        // the server is updated under it.
        const missing = status === 404 || status === 501;
        if (missing && !unsupported) {
          unsupported = true;
          const listed = await refreshRows();
          if (!live()) return;
          const start = !state.view && isUp(deps.startTarget) ? deps.startTarget : null;
          take({ target: start, reason: 'none', since: null, readiness: start ? 'ready' : 'none' }, listed);
          changed();
        }
        await sleep(missing ? RETRY_MAX_MS : retry);
        retry = Math.min(retry * 2, RETRY_MAX_MS);
        continue;
      }
      retry = RETRY_MIN_MS;
      unsupported = false;
      const listed = await refreshRows();
      if (!live()) return;
      const repeated = answer.rev === after;
      after = answer.rev;
      take(answer, listed);
      // The same rev is the long-poll running out. One that came back at once
      // did not wait, so the next one must.
      if (repeated && now() - asked < RETRY_MIN_MS) await sleep(RETRY_MIN_MS);
    }
  }

  // setMode is the host asking to follow. A new mode ends a pause, and the
  // shown device stays until the first answer. The mode already followed
  // changes nothing: a host sends it whenever the view says it is ready, which
  // can be after the person picked a device. Only Resume ends that pause.
  function setMode(next) {
    if (next === mode) return;
    const shown = mode ? state.shown : deps.currentTarget();
    state = {
      ...followStart(next),
      view: mode ? state.view : shown ? 'target' : null,
      shown,
      running: mode ? state.running : !!shown,
      inFlight: state.inFlight,
      switchedAt: state.switchedAt,
    };
    mode = next;
    held = null;
    clearTimer();
    changed();
    poll();
  }

  function picked(id) {
    if (stopped) return;
    if (mode) { step({ picked: id }); return; }
    Promise.resolve(deps.switchTarget(id)).catch(() => {}).then(changed);
    changed();
  }

  function resume() { if (mode && !stopped) step({ resumed: true }); }

  win.addEventListener('message', onMessage);
  if (mode) poll();

  return {
    active: true,
    following: () => !!mode,
    view,
    picked, resume, action, notify: postState,
    // The page can draw again.
    wake() {
      if (stopped || !mode || hidden()) return;
      if (held) take(held.answer, held.listed);
      else step({ tick: true });
    },
    // The rows or the shown device changed outside a follow answer.
    noteRows(list) { rows = list; if (!stopped) postState(); },
    flagRaised(flagId, target) { post('loupe.flagRaised', { flagId, target }); },
    openSource(node) {
      const at = parseSource(node && node.source);
      if (at) post('loupe.openSource', at);
    },
    // Whether the host's hello offered to search for a node's source.
    offersLikelySource: () => !!handshake?.ready && handshake.finds,
    likelySource(query) { if (handshake?.finds) post('loupe.likelySource', query); },
    stop() {
      stopped = true;
      pollGen++;
      clearTimer();
      if (sleeping !== null) win.clearTimeout(sleeping);
      sleeping = null;
      win.removeEventListener('message', onMessage);
    },
  };
}
