// Embedded view: loupe inside another app's webview (?embed=1), such as the
// VS Code extension or a T3 Code tab.
//
// testdata/embed/messages.json holds the bridge's cases, which the host side is
// tested against too, and testdata/embed/follow-cases.json the follow ones.
//
// The helpers are pure; mount() owns the window. An embedded view never sizes
// its window, never posts to an origin that has not said hello, and never puts
// a token, code or cookie in a message. Screen content leaves the view on a
// likely-source search, a capture or a Flag drag started by an opted-in host.

const PARAM = 'embed';
const VERSION = 1;
const PREFIXES = ['loupe.', 't3.device.'];
const ACTIONS = ['flag', 'inspect', 'capture', 'home', 'rotate', 'keyboard', 'takeover'];

function splitType(type) {
  if (typeof type !== 'string') return null;
  for (const prefix of PREFIXES) {
    if (type.startsWith(prefix)) return { prefix, kind: type.slice(prefix.length) };
  }
  return null;
}
const THEME_KEYS = ['bg', 'surface', 'border', 'fg', 'muted', 'accent'];
const FLAG_FIELDS = ['text', 'id', 'desc', 'source'];
const FLAG_NODE_LIMIT = 12;
const PNG_PREFIX = 'data:image/png;base64,';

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
  const parsed = splitType(data.type);
  if (!parsed || data.v !== VERSION || !isText(data.nonce)) return null;
  const msg = { type: data.type, v: VERSION, nonce: data.nonce };
  if (parsed.kind === 'hello') {
    // A host that can search its project for a node says so.
    if (data.likelySource === true) msg.likelySource = true;
    if (data.hostActions === true) msg.hostActions = true;
    if (data.hostFlag === true) msg.hostFlag = true;
    return msg;
  }
  if (parsed.kind === 'follow') {
    const mode = parseFollowMode(data.mode);
    return mode && { ...msg, mode };
  }
  if (parsed.kind === 'theme' && isObject(data.theme) && Object.getPrototypeOf(data.theme) === Object.prototype) {
    const theme = {};
    for (const [key, value] of Object.entries(data.theme)) {
      if (!THEME_KEYS.includes(key) || !literalColor(value)) return null;
      theme[key] = value;
    }
    return { ...msg, theme };
  }
  if (parsed.kind === 'action' && ACTIONS.includes(data.action)) {
    return { ...msg, action: data.action };
  }
  if (parsed.kind === 'selectTarget' && (data.target === null || isText(data.target))) {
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

function hostMessage(event, { parent, self, hostOrigin, nonce, protocolPrefix }) {
  if (!parent || parent === self || event.source !== parent) return null;
  if (!event.origin || event.origin === 'null' || (hostOrigin && event.origin !== hostOrigin)) return null;
  const msg = parseHostMessage(event.data);
  if (!msg || msg.v !== VERSION) return null;
  const parsed = splitType(msg.type);
  if (!parsed) return null;
  if (parsed.kind !== 'hello') {
    if (!hostOrigin || msg.nonce !== nonce) return null;
    if (protocolPrefix && parsed.prefix !== protocolPrefix) return null;
  }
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
  const parsed = splitType(type);
  if (!parsed) return null;
  const strictEnvelope = parsed.prefix === 't3.device.';
  const envelope = strictEnvelope ? (isText(f.nonce) ? { v: VERSION, nonce: f.nonce } : null) : {};
  if (!envelope) return null;
  switch (parsed.kind) {
    case 'ready':
      if (!isText(f.nonce)) return null;
      return { type, v: VERSION, nonce: f.nonce, capabilities: (f.capabilities || []).filter(isText) };
    case 'state': {
      const msg = {
        type,
        ...envelope,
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
    case 'captured':
    case 'flagCaptured': {
      const { nonce, target, dataUrl, width, height } = f;
      if (!isText(nonce) || !isText(target) || !positiveInteger(width) || !positiveInteger(height)
        || !isText(dataUrl) || !/^data:image\/png;base64,[a-zA-Z0-9+/]+={0,2}$/.test(dataUrl)) return null;
      const msg = { type, v: VERSION, nonce, target, dataUrl, width, height };
      if (parsed.kind === 'captured') return msg;
      // The PNG signature and IHDR must precede the canvas pixels.
      if (!dataUrl.startsWith(PNG_PREFIX + 'iVBORw0KGgoAAAANSUhEUg') || (dataUrl.length - PNG_PREFIX.length) % 4
        || !isText(f.targetName) || !isObject(f.box) || !Array.isArray(f.nodes)) return null;
      const { x, y, w, h } = f.box;
      if (!Number.isInteger(x) || !Number.isInteger(y) || x < 0 || y < 0
        || !positiveInteger(w) || !positiveInteger(h) || x + w > width || y + h > height) return null;
      const nodes = [];
      for (const node of f.nodes) {
        if (!isObject(node) || node.password) continue;
        const item = {};
        for (const key of FLAG_FIELDS) if (isText(node[key])) item[key] = node[key];
        if (Object.keys(item).length) nodes.push(item);
        if (nodes.length === FLAG_NODE_LIMIT) break;
      }
      return { ...msg, targetName: f.targetName, box: { x, y, w, h }, nodes };
    }
    case 'openSource':
    case 'openFile':
      if (!isRelativeFile(f.file) || !positiveInteger(f.line)) return null;
      return { type, ...envelope, file: f.file, line: f.line };
    case 'likelySource': {
      const msg = { type, ...envelope, id: likelyField(f.id), text: likelyField(f.text), desc: likelyField(f.desc), parentId: likelyField(f.parentId) };
      return msg.id || msg.text || msg.desc ? msg : null;
    }
    case 'flagRaised':
      return { type, ...envelope, flagId: f.flagId, target: f.target };
    default:
      return null;
  }
}

// The tree is in device pixels. The stream may have been scaled down, or
// the device may have turned between the drag and the tree read.
function intersectingNodes(tree, { width, height, box }, { likelyQuery, iosTree }) {
  if (!positiveInteger(tree?.width) || !positiveInteger(tree.height)
    || (tree.height >= tree.width) !== (height >= width)) return [];
  const sx = tree.width / width, sy = tree.height / height;
  const left = box.x * sx, top = box.y * sy;
  const right = (box.x + box.w) * sx, bottom = (box.y + box.h) * sy;
  const ios = iosTree(tree, tree.target);
  const labelled = [], other = [], above = [];
  function visit(nodes) {
    if (!Array.isArray(nodes)) return;
    for (const node of nodes) {
      if (labelled.length === FLAG_NODE_LIMIT) return;
      if (!isObject(node) || node.password) continue;
      const b = node.bounds;
      if (Array.isArray(b) && b.length === 4 && b.every(Number.isFinite)
        && Math.max(b[0], left) < Math.min(b[2], right) && Math.max(b[1], top) < Math.min(b[3], bottom)) {
        const query = likelyQuery(node, '', ios, above);
        const item = { ...query, source: node.source };
        // A stack of named containers must leave room for the control inside.
        if (item.text || item.desc) labelled.push(item);
        else if (other.length < FLAG_NODE_LIMIT && (item.id || isText(item.source))) other.push(item);
      }
      above.push(node);
      visit(node.children);
      above.pop();
    }
  }
  visit(tree.nodes);
  return labelled.concat(other).slice(0, FLAG_NODE_LIMIT);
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

// mount runs the bridge and following for win's page. deps is what app.js
// already has:
//   mountFollow           embed-follow.js mount
//   getJSON(path, signal) an authenticated GET; rejects with .status set when
//                         the server answered with an error
//   currentTarget()       the shown target's id, or null
//   targetEpoch()         identity of this visit to the pane's target
//   likelyQuery, iosTree  the inspector's rules for sharing node labels
//   toast(message)        show a capture error
//   captureFlag(region)   the displayed PNG with the box drawn on it, or null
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
//   onAction(name, flagCapture) returns a PNG for capture. Only a verified
//                         host Flag action can supply a drag callback.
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

  let stopped = false;
  // ---- Bridge ----
  const parent = win.parent;
  let hostOrigin = null;
  let handshake = null;
  let lastState = '';

  function post(kind, fields) {
    if (stopped || !handshake?.ready) return;
    const prefix = handshake.prefix || 'loupe.';
    const wireKind = prefix === 't3.device.' && kind === 'openSource' ? 'openFile' : kind;
    const type = `${prefix}${wireKind}`;
    const withNonce = prefix === 't3.device.' ? { nonce: handshake.nonce, ...fields } : fields;
    const msg = viewMessage(type, withNonce);
    if (!msg) return;
    if (wireKind === 'state') {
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
    post('ready', { nonce: current.nonce, capabilities: [...new Set([...capabilities, 'theme', 'actions', 'targets', 'hostFlag'])] });
    lastState = '';
    postState();
  }

  function onMessage(event) {
    const msg = hostMessage(event, { parent, self: win, hostOrigin, nonce: handshake?.nonce, protocolPrefix: handshake?.prefix });
    if (!msg) return;
    const parsed = splitType(msg.type);
    if (!parsed) return;
    switch (parsed.kind) {
      case 'hello':
        if (!hostOrigin) hostOrigin = event.origin;
        // A retry keeps its queued captures. A nonce or protocol change invalidates them
        // even if the host later reuses the original nonce.
        if (msg.nonce !== handshake?.nonce || parsed.prefix !== handshake?.prefix) {
          handshake = { nonce: msg.nonce, prefix: parsed.prefix, ready: false };
        }
        handshake.finds = msg.likelySource === true;
        // A retry keeps the grant. Withdrawing it invalidates even a drag
        // still in progress, including if the same nonce opts in again.
        handshake.flag = msg.hostFlag ? handshake.flag || {} : null;
        handshake.pending = sayReady(handshake);
        deps.onHosted?.({ hostActions: msg.hostActions === true });
        break;
      case 'follow':
        follow.setMode(msg.mode);
        break;
      case 'theme':
        deps.onTheme?.(msg.theme);
        break;
      case 'action':
        action(msg.action, msg.action === 'flag' ? beginFlag() : null);
        break;
      case 'selectTarget':
        follow.selectTarget(msg.target);
        break;
    }
  }

  function action(name, flagCapture = null) {
    if (stopped || !ACTIONS.includes(name)) return;
    const current = handshake;
    const capture = deps.onAction?.(name, flagCapture);
    if (name === 'capture' && capture && current) {
      // A dock click can arrive while the server's capabilities are loading.
      const send = () => {
        if (current === handshake) post('captured', { ...capture, nonce: current.nonce });
      };
      if (current.ready) send();
      else current.pending.then(send);
    }
    postState();
  }

  async function flagNodes(target, capture) {
    const controller = new AbortController();
    let timer;
    try {
      const timeout = new Promise(resolve => {
        timer = win.setTimeout(() => { controller.abort(); resolve(null); }, 1500);
      });
      // Keep the plain tree read fast. Only enriched reads currently supply source.
      const tree = await Promise.race([
        deps.getJSON(`/api/ui?target=${encodeURIComponent(target)}`, controller.signal), timeout,
      ]);
      if (!tree || tree.target !== target) return [];
      return intersectingNodes(tree, capture, deps);
    } catch (_) {
      return [];
    } finally {
      win.clearTimeout(timer);
    }
  }

  // Bind the drag to the verified request. A new host or a later visit to
  // the same target must not receive a previous selection.
  function beginFlag() {
    const current = handshake;
    if (stopped || !current?.flag) return null;
    const grant = current.flag;
    const target = deps.currentTarget();
    const epoch = deps.targetEpoch();
    function valid() {
      const view = follow.view();
      return !stopped && handshake?.flag === grant && target && view.view === 'target'
        && view.target === target && target === deps.currentTarget() && epoch === deps.targetEpoch();
    }
    return async (region) => {
      if (!valid()) return;
      const targetName = follow.snapshot().label;
      let capture;
      try {
        capture = viewMessage(`${current.prefix || 'loupe.'}flagCaptured`, {
          ...deps.captureFlag(region), nonce: current.nonce, target, targetName, nodes: [],
        });
      } catch (_) {}
      if (!capture) {
        deps.toast('Could not capture the flag. Try again.');
        return;
      }
      const nodes = await flagNodes(target, capture);
      if (!current.ready) await current.pending;
      if (valid()) post('flagCaptured', { ...capture, nodes });
    };
  }

  function postState() {
    if (stopped || !handshake?.ready) return;
    const { view, target, label, mode, paused, claim, targets, booting } = follow.snapshot();
    const extra = deps.extraState?.() || {};
    post('state', {
      target, label, follow: mode, paused, claim,
      state: booting ? 'booting' : view === 'target' && target ? 'streaming' : view === 'blocked' ? 'blocked' : 'waiting',
      targets, humanHeld: !!extra.humanHeld, inspectActive: !!extra.inspectActive, flagActive: !!extra.flagActive,
    });
  }

  const follow = deps.mountFollow(win, { ...deps, parseFollowMode, notify: postState });
  win.addEventListener('message', onMessage);
  return {
    active: true,
    following: follow.following, view: follow.view,
    picked: follow.picked, resume: follow.resume, wake: follow.wake, noteRows: follow.noteRows,
    action: name => action(name), notify: postState,
    flagRaised(flagId, target) { post('flagRaised', { flagId, target }); },
    openSource(node) {
      const at = parseSource(node && node.source);
      if (at) post('openSource', at);
    },
    // Whether the host's hello offered to search for a node's source.
    offersLikelySource: () => !!handshake?.ready && handshake.finds,
    likelySource(query) { if (handshake?.finds) post('likelySource', query); },
    stop() {
      stopped = true;
      follow.stop();
      win.removeEventListener('message', onMessage);
    },
  };
}
