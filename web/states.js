// The full-screen states the viewer shows instead of a stream (Figma nodes
// 6:10, 6:16, 6:25, 6:36 and 6:47), and the action sheet that asks before
// something destructive.
//
// Each state is a plain object built by a pure function here, so its copy
// and its trace key are testable without a page:
//
//   { key, trace, icon, title, body, detail, actions: [{ id, label, primary }] }
//
// `trace` is what goes to /api/log as the overlay's title. It is the string
// the old showOverlay reported, kept word for word so existing
// kind:"client" records still group with new ones; `title` is what the
// screen says and is free to change. Actions are ids, and app.js binds them
// to handlers when it shows the state, so nothing here reaches into the
// session.

// retryText is the Reconnecting line's tail for a retry `ms` away.
// Rounded up, so the number never reads 0 while the wait is still running.
export function retryText(ms) {
  if (!(ms > 0)) return 'retrying now';
  return `next in ${Math.ceil(ms / 1000)} s`;
}

// shortHost names the server the way a person does: the machine, not the
// tailnet. An address is kept whole, since its first part names nothing.
export function shortHost(hostname) {
  const h = String(hostname || '');
  if (!h) return 'The server';
  if (/^[\d.]+$/.test(h) || h.includes(':')) return h;
  return h.split('.')[0];
}

export function connectingState({ label, kind, booting } = {}) {
  let body = 'Opening the stream.';
  if (booting && kind === 'emulator') body = 'Booting the emulator first.';
  else if (booting && kind === 'simulator') body = 'Booting the simulator first.';
  return {
    key: 'connecting',
    trace: 'Connecting',
    icon: 'progress',
    title: label ? `Connecting to ${label}` : 'Connecting',
    body,
    detail: '',
    actions: [],
  };
}

// reconnectingState covers both ways a session ends up retrying: a live
// connection that closed (trace "Disconnected") and a connect that threw
// (trace "Cannot connect", with the error as the detail).
export function reconnectingState({ remainingMs, error, attempt = 1 } = {}) {
  return {
    key: 'reconnecting',
    trace: error ? 'Cannot connect' : 'Disconnected',
    icon: 'progress',
    title: 'Reconnecting',
    body: `Attempt ${attempt}, ${retryText(remainingMs)}`,
    bodyAt: (ms) => `Attempt ${attempt}, ${retryText(ms)}`,
    detail: error || '',
    actions: [{ id: 'retryNow', label: 'Retry now' }],
  };
}

export function unreachableState({ hostname } = {}) {
  return {
    key: 'unreachable',
    trace: 'Cannot reach the server',
    icon: 'warning',
    title: 'Can’t reach the server',
    body: `${shortHost(hostname)} isn’t answering. If the Mac is asleep or off Tailscale, wake it and try again.`,
    detail: '',
    actions: [{ id: 'retry', label: 'Try again', primary: true }, { id: 'switchServer', label: 'Switch server' }],
  };
}

// cantStreamState is a target the server knows and cannot open. The reason
// is the server's own words, so it goes in the mono detail rather than
// being dressed up as a sentence; the retry already scheduled keeps
// running underneath.
export function cantStreamState({ label, reason } = {}) {
  return {
    key: 'cantStream',
    trace: `Cannot stream ${label}`,
    icon: 'error',
    title: `Can’t stream ${label}`,
    body: 'Loupe keeps trying in the background. Pick another device to watch in the meantime.',
    detail: reason || '',
    actions: [{ id: 'pick', label: 'Pick another device', primary: true }],
  };
}

// shutDownState is a target the server ended on purpose: shut down (it can be
// started again) or deleted (it cannot).
export function shutDownState({ label, reason } = {}) {
  // The server shares no protocol version with this page: a page cached from
  // before the server moved on. Only a reload fixes it.
  if (reason === 'unsupportedProtocol') {
    return {
      key: 'shutDown',
      trace: `${label}: page out of date`,
      icon: 'power',
      title: 'This page is out of date',
      body: 'The server speaks a newer protocol than this page. Reload to update it.',
      detail: '',
      actions: [{ id: 'reload', label: 'Reload', primary: true }],
    };
  }
  // A share guest's stream whose share was stopped or ran out. Its
  // credential is gone, so there is nothing to start and nowhere to pick.
  if (reason === 'shareEnded') {
    return {
      key: 'shutDown',
      trace: `${label}: share ended`,
      icon: 'power',
      title: 'This share has ended',
      body: 'The person who shared this device stopped sharing it, or its time ran out.',
      detail: '',
      actions: [],
    };
  }
  // A preview is installing a new build. The pane polls /api/preview and
  // rejoins on its own once the build is ready, so there is nothing to start.
  if (reason === 'preview') {
    return {
      key: 'updating',
      trace: `${label} is updating`,
      icon: 'progress',
      title: `${label} is updating`,
      body: 'A new build is being installed. It reopens when the app is ready.',
      detail: '',
      actions: [{ id: 'pick', label: 'Pick another device' }],
    };
  }
  const deleted = reason === 'deleted';
  return {
    key: 'shutDown',
    trace: deleted ? `${label} was deleted` : `${label} is shut down`,
    icon: 'power',
    title: deleted ? `${label} was deleted` : `${label} is shut down`,
    body: deleted ? 'Pick another device to watch.' : 'Start it again, or pick another device.',
    detail: '',
    actions: deleted
      ? [{ id: 'pick', label: 'Pick another device', primary: true }]
      : [{ id: 'start', label: 'Start it', primary: true }, { id: 'pick', label: 'Pick another device' }],
  };
}

// previewFailedState is a preview that ended without a ready build: the stage
// it stopped at and the server's error, as text. Start it opens whatever the
// simulator runs now.
export function previewFailedState({ label, stage, code, error } = {}) {
  const where = [stage, code].filter(Boolean).join(', ');
  return {
    key: 'shutDown',
    trace: `${label}: preview failed${where ? ` (${where})` : ''}`,
    icon: 'error',
    title: 'The new build did not start',
    body: error || `${label} did not reach a ready build.`,
    detail: where ? `Stopped at ${where}` : '',
    actions: [{ id: 'start', label: 'Start it', primary: true }, { id: 'pick', label: 'Pick another device' }],
  };
}

// afterClose is what a closed transport leads to. An end the server named
// beats everything: reconnecting would only be refused.
export function afterClose({ ended, manualClose } = {}) {
  return ended ? 'ended' : manualClose ? 'none' : 'reconnect';
}

// afterResume is what coming back to the foreground does. A target the server
// ended stays ended: reconnecting would boot a device the person shut down.
export function afterResume({ ended, open } = {}) {
  return ended ? 'stay' : open ? 'refresh' : 'connect';
}

// endedFromClose reads a WebTransport session close. Code 3 is the server
// saying the target ended (wtEnded in internal/httpapi/webtransport.go), with
// the reason as the close message; anything else is not an end.
export function endedFromClose(info) {
  if (!info || info.code !== 3) return null;
  return info.reason || 'shutDown';
}

// canCreate puts New device… first, for a server that has the android CLI.
// Without it Try again leads; with it there is none, since the targets poll
// leaves this state on its own once a device appears.
// help replaces the sentence on how to add a device; the embedded view has its
// own (embed.js).
export function noDevicesState({ canCreate = false, help: body = '' } = {}) {
  const help = { id: 'connectHelp', label: 'How to connect a phone' };
  return {
    key: 'noDevices',
    trace: 'No targets',
    icon: 'add',
    title: 'No devices yet',
    body: body || (canCreate
      ? 'Plug in an Android phone with USB debugging on, start an emulator, or create one here.'
      : 'Plug in an Android phone with USB debugging on, or start an emulator.'),
    detail: '',
    actions: canCreate
      ? [{ id: 'newDevice', label: 'New device…', primary: true }, help]
      : [{ id: 'retry', label: 'Try again', primary: true }, help],
  };
}

export function unsupportedState() {
  return {
    key: 'unsupported',
    trace: 'WebCodecs not available',
    icon: 'error',
    title: 'This browser can’t play the stream',
    body: 'Loupe decodes video with WebCodecs, which needs iOS 17 or newer. Safari in Lockdown Mode turns it off.',
    detail: '',
    actions: [],
  };
}

// Static markup only: none of these carry text from a device or a server.
const ICON_SVG = {
  progress: '<span class="ovSpinner"></span>',
  error: '<svg viewBox="0 0 24 24"><path d="M7 7l10 10M17 7L7 17"/></svg>',
  warning: '<svg viewBox="0 0 24 24"><path d="M12 6v8"/><circle cx="12" cy="18" r=".6"/></svg>',
  add: '<svg viewBox="0 0 24 24"><path d="M12 6v12M6 12h12"/></svg>',
  power: '<svg viewBox="0 0 24 24"><path d="M12 4v8"/><path d="M7.5 7.5a7 7 0 1 0 9 0"/></svg>',
};

// mountOverlay owns one overlay: the page's #overlay or a pane's. show() replaces whatever state is up,
// including its countdown, so a Reconnecting tick can never overwrite the
// Can't stream state that explainFailure puts up a moment later.
// `until` is a performance.now() deadline for a state with bodyAt.
export function mountOverlay(root, { report, now = () => performance.now() } = {}) {
  const icon = root.querySelector('.ovIcon');
  const title = root.querySelector('.ovTitle');
  const body = root.querySelector('.ovBody');
  const detail = root.querySelector('.ovDetail');
  const actions = root.querySelector('.ovActions');
  let ticker = 0;
  let shown = null;

  function stopTicker() {
    if (ticker) clearInterval(ticker);
    ticker = 0;
  }

  function show(s, handlers = {}, until) {
    stopTicker();
    // Every dead end in this client ends here, so logging here covers all
    // of them at once and keeps the reason on the server rather than on a
    // screen someone has to photograph.
    if (report) report({ event: 'overlay', title: s.trace, state: s.key });
    shown = s.key;
    root.dataset.icon = s.icon;
    icon.innerHTML = ICON_SVG[s.icon] || '';
    title.textContent = s.title;
    body.textContent = s.body;
    detail.textContent = s.detail || '';
    detail.hidden = !s.detail;
    actions.replaceChildren(...s.actions.map((a) => {
      const b = document.createElement('button');
      b.type = 'button';
      b.className = a.primary ? 'ovButton ovButton--primary' : 'ovButton';
      b.textContent = a.label;
      b.dataset.action = a.id; // style.css hides the pickers from a hosted view
      b.addEventListener('click', () => {
        if (report) report({ event: 'overlay-action', state: s.key, action: a.id });
        const fn = handlers[a.id];
        if (fn) fn();
      });
      return b;
    }));
    if (s.bodyAt && until !== undefined) {
      ticker = setInterval(() => { body.textContent = s.bodyAt(until - now()); }, 250);
    }
    root.hidden = false;
  }

  function hide() {
    stopTicker();
    shown = null;
    root.hidden = true;
  }

  return { show, hide, isShown: () => !root.hidden, state: () => (root.hidden ? null : shown) };
}

// ask shows an iOS-style action sheet and resolves to the chosen action's
// id, or null for Cancel, the scrim or Escape. It builds and removes its
// own element, so two asks never share state.
export function ask({ title, message, actions }, doc = document) {
  return new Promise((resolve) => {
    const wrap = doc.createElement('div');
    wrap.className = 'actionSheet';
    wrap.setAttribute('role', 'dialog');
    wrap.setAttribute('aria-modal', 'true');
    const panel = doc.createElement('div');
    panel.className = 'actionSheet__panel';
    const group = doc.createElement('div');
    group.className = 'actionSheet__group';
    if (title || message) {
      const head = doc.createElement('div');
      head.className = 'actionSheet__head';
      if (title) {
        const t = doc.createElement('p');
        t.className = 'actionSheet__title';
        t.textContent = title;
        head.append(t);
      }
      if (message) {
        const m = doc.createElement('p');
        m.className = 'actionSheet__message';
        m.textContent = message;
        head.append(m);
      }
      group.append(head);
    }
    let done = false;
    function finish(id) {
      if (done) return;
      done = true;
      doc.removeEventListener('keydown', onKey, true);
      wrap.remove();
      resolve(id);
    }
    function onKey(e) {
      if (e.key === 'Escape') { e.stopPropagation(); finish(null); }
    }
    for (const a of actions) {
      const b = doc.createElement('button');
      b.type = 'button';
      b.className = a.destructive ? 'actionSheet__button actionSheet__button--destructive' : 'actionSheet__button';
      b.textContent = a.label;
      b.addEventListener('click', () => finish(a.id));
      group.append(b);
    }
    const cancel = doc.createElement('button');
    cancel.type = 'button';
    cancel.className = 'actionSheet__button actionSheet__cancel';
    cancel.textContent = 'Cancel';
    cancel.addEventListener('click', () => finish(null));
    panel.append(group, cancel);
    wrap.append(panel);
    wrap.addEventListener('click', (e) => { if (e.target === wrap) finish(null); });
    doc.addEventListener('keydown', onKey, true);
    doc.body.append(wrap);
  });
}

// ---------------------------------------------------------------------------
// Shares (`loupe share`). A guest's browser holds a session scoped to one
// target, and GET /api/auth says so in `scope`. These read that scope, hold
// the page's requests to it, and word the guest's badge and the owner's
// "Shared until" pill. Here rather than in a module of their own so the page
// needs no new entry in the server's clientModules list.
// ---------------------------------------------------------------------------

// shareFromAuth reads a share's scope off GET /api/auth, or null for a page
// that is not a share guest's: the owner's, a paired device, no answer.
// Anything but an explicit 'control' is view, so a garbled scope fails closed.
// `by` is the sharer's name, shown only when the server sends one.
export function shareFromAuth(auth) {
  const s = auth && auth.scope;
  if (!s || typeof s.target !== 'string' || !s.target) return null;
  const notAfter = Date.parse(s.notAfter);
  return {
    target: s.target,
    perm: s.perm === 'control' ? 'control' : 'view',
    notAfter: Number.isFinite(notAfter) ? notAfter : 0,
    id: typeof s.share === 'string' ? s.share : '',
    by: typeof s.by === 'string' ? s.by : '',
  };
}

// shareLapsed says whether this page is a share guest's whose share is gone:
// reloaded after the owner stopped it or its time ran out. The server then
// answers {"method":"none"}, the same as for a stranger, so the page notes
// each share it is given and reads the note back. Any signed-in answer that
// is not a share clears the note.
const SHARE_SEEN = 'loupe.shareSeen';
export function shareLapsed(storage, auth) {
  try {
    if (shareFromAuth(auth)) {
      storage.setItem(SHARE_SEEN, '1');
      return false;
    }
    if (!auth || auth.method !== 'none') {
      if (auth && auth.method) storage.removeItem(SHARE_SEEN);
      return false;
    }
    return storage.getItem(SHARE_SEEN) === '1';
  } catch {
    return false;
  }
}

// authKnown says whether an /api/auth answer is complete enough to act on,
// the same rule as index.html's head script, which retries anything else:
// master or none with no scope, or session with no scope or a whole one
// (target, perm view or control, a deadline that parses, the share's id).
export function authKnown(auth) {
  if (!auth || typeof auth !== 'object') return false;
  const m = auth.method;
  if (m !== 'master' && m !== 'session' && m !== 'none') return false;
  const s = auth.scope;
  if (s == null) return true;
  if (m !== 'session' || typeof s !== 'object') return false;
  return typeof s.target === 'string' && s.target !== '' &&
    (s.perm === 'view' || s.perm === 'control') &&
    typeof s.notAfter === 'string' && Number.isFinite(Date.parse(s.notAfter)) &&
    typeof s.share === 'string' && s.share !== '';
}

// authRole decides whose page this is from the /api/auth answer, failing
// closed. The owner page needs a complete answer (authKnown): a signed-in
// method with no scope at all, or a signed-out "none" this browser has never
// had a share on (an owner whose cookie lapsed, who gets the usual
// unreachable screen).
//   'share'  : a guest held to share.target
//   'lapsed' : a guest whose share has ended
//   'unsure' : no answer, or one authKnown refuses; the page is locked
//   'owner'  : everything else
export function authRole(storage, auth) {
  if (!authKnown(auth)) return { role: 'unsure', share: null };
  if (auth.scope != null) {
    const share = shareFromAuth(auth);
    if (!share) return { role: 'unsure', share: null };
    shareLapsed(storage, auth);
    return { role: 'share', share };
  }
  if (shareLapsed(storage, auth)) return { role: 'lapsed', share: null };
  return { role: 'owner', share: null };
}

// unsureState is the locked page's screen when whose page it is could not
// be read. Try again reloads, which asks again; nothing else is offered.
export function unsureState({ hostname } = {}) {
  return {
    key: 'unsure',
    trace: 'Cannot read the session',
    icon: 'warning',
    title: 'Can’t reach the server',
    body: `${shortHost(hostname)} isn’t answering. Check your connection and try again.`,
    detail: '',
    actions: [{ id: 'reload', label: 'Try again', primary: true }],
  };
}

// shareDeadline calls onEnd once, at the share's notAfter by the page's own
// clock, connected or not. A share that runs out while its stream is down
// gets no ended message, and /api/auth may be unreachable too, so the page
// cannot wait to be told. The timer is re-armed in steps no longer than a
// browser timer holds (2^31-1 ms, about 24.8 days); a deadline already past
// fires on the next turn. Returns a function that cancels it.
const MAX_TIMER_MS = 0x7fffffff;
export function shareDeadline(share, onEnd, {
  now = () => Date.now(),
  setTimer = (fn, ms) => setTimeout(fn, ms),
  clearTimer = (t) => clearTimeout(t),
} = {}) {
  const at = share && Number(share.notAfter);
  if (!Number.isFinite(at) || at <= 0) return () => {};
  let timer = null;
  let done = false;
  const arm = () => {
    if (done) return;
    const left = at - now();
    if (left <= 0) {
      done = true;
      timer = null;
      onEnd();
      return;
    }
    timer = setTimer(arm, Math.min(left, MAX_TIMER_MS));
  };
  timer = setTimer(arm, Math.min(Math.max(0, at - now()), MAX_TIMER_MS));
  return () => {
    done = true;
    if (timer != null) clearTimer(timer);
    timer = null;
  };
}

// SHARE_ROUTES mirrors scopedRoute in internal/httpapi/share.go: each route a
// scoped session may use, the methods it may use it with, and the permission
// it needs. The server enforces it; the page holds itself to it so a guest
// never sends a request that can only be refused.
const SHARE_ROUTES = {
  '/healthz': { methods: ['GET', 'HEAD'], perm: '' },
  '/api/version': { methods: ['GET', 'HEAD'], perm: '' },
  '/api/auth': { methods: ['GET', 'HEAD'], perm: '' },
  '/api/pair': { methods: ['POST'], perm: '' },
  '/api/targets': { methods: ['GET', 'HEAD'], perm: 'view' },
  '/ws': { methods: ['GET', 'HEAD'], perm: 'view' },
  '/api/screenshot': { methods: ['GET', 'HEAD'], perm: 'view' },
  '/api/ui': { methods: ['GET', 'HEAD'], perm: 'view' },
  '/api/frame': { methods: ['GET', 'HEAD'], perm: 'view' },
  '/api/frame/asset': { methods: ['GET', 'HEAD'], perm: 'view' },
  '/api/preview': { methods: ['GET', 'HEAD'], perm: 'view' },
  '/api/input': { methods: ['POST'], perm: 'control' },
  '/api/sequence': { methods: ['POST'], perm: 'control' },
  '/api/control/release': { methods: ['POST'], perm: 'control' },
  '/api/claims': { methods: ['GET', 'HEAD', 'POST', 'DELETE'], perm: 'control' },
};

// shareAllows is whether a share guest's page may send this request. Routes
// pinned to one target (scopedTargetRoute) must name the share's own, when
// they name one. The static client is any other GET outside /api/. /wt is
// left out on purpose: a guest streams over /ws (see app.js).
export function shareAllows(share, method, url) {
  if (!share) return true;
  const m = String(method || 'GET').toUpperCase();
  let path = '/';
  let target = null;
  try {
    const u = new URL(url, 'http://share.invalid');
    path = u.pathname;
    target = u.searchParams.get('target');
  } catch (_) {
    return false;
  }
  const route = SHARE_ROUTES[path];
  if (!route) {
    return (m === 'GET' || m === 'HEAD') && !path.startsWith('/api/') && path !== '/ws' && path !== '/wt';
  }
  if (!route.methods.includes(m)) return false;
  if (route.perm === 'control' && share.perm !== 'control') return false;
  if (target !== null && route.perm && target !== share.target) return false;
  return true;
}

// clockText is a deadline as the person reads a clock: 13:42, local time.
export function clockText(ms) {
  const d = new Date(ms);
  if (!Number.isFinite(d.getTime())) return '';
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

// shareBadge is the guest's line in the pill: who shared it, whether it is
// view only, and when it ends. The server sends no sharer name today, so the
// line says "Shared with you" until it does.
export function shareBadge(share) {
  if (!share) return '';
  const parts = [share.by ? `Shared by ${share.by}` : 'Shared with you'];
  if (share.perm !== 'control') parts.push('view only');
  if (share.notAfter) parts.push(`ends ${clockText(share.notAfter)}`);
  return parts.join(' · ');
}

// shareBadgeShort is the badge for a phone's pill, where the long one would
// crowd out the device's name: who shared it goes, the deadline stays.
export function shareBadgeShort(share) {
  if (!share) return '';
  const parts = [];
  if (share.perm !== 'control') parts.push('view only');
  if (share.notAfter) parts.push(`ends ${clockText(share.notAfter)}`);
  const text = parts.join(' · ') || 'shared';
  return text[0].toUpperCase() + text.slice(1);
}

// ownerShare is the owner's pill for one target, from GET /api/shares: the
// live shares of that target, and the latest deadline among them. Stop ends
// every one of them, so `ids` is all of them. Null when none is live.
export function ownerShare(list, targetId, now = Date.now()) {
  if (!Array.isArray(list) || !targetId) return null;
  const live = list.filter((s) => s && s.live && s.target === targetId && typeof s.id === 'string' &&
    !(Date.parse(s.notAfter) <= now));
  if (live.length === 0) return null;
  const until = Math.max(...live.map((s) => Date.parse(s.notAfter) || 0));
  return {
    ids: live.map((s) => s.id),
    until,
    text: until ? `Shared until ${clockText(until)}` : 'Shared',
  };
}

// hostHasTool is whether the embedded view's dock leaves a tool to the page
// around it, which draws its own button for it and sends the command.
export function hostHasTool(name, hostActions) {
  return hostActions === true && ['flag', 'inspect', 'capture'].includes(name);
}

// dockFocus is the tool that takes the focus from a dock button that was just
// hidden: Capture, or else the first one that can hold it. `tools` maps names
// to buttons. Null when none can.
export function dockFocus(tools) {
  const can = (b) => !!b && !b.hidden && !b.disabled;
  return can(tools.capture) ? tools.capture : Object.values(tools).find(can) || null;
}
