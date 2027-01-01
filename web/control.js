// Input arbitration, as the viewer sees it. The server holds a target
// against agents' /api/input while a person at a viewer is using it, and
// sends every viewer MsgControl (0x08) whenever that or the agent's state
// changes: a type byte, then JSON {held, holder, agent, agentName}.
//
// This module shows it as a pill at the top of the device, under the island
// or status bar: "<agent> is
// driving" while an agent's input is landing, "<agent> is waiting for you"
// while one is being refused because this phone is holding the target. While
// an agent drives it offers Take over, which sends MsgTakeOver (0x17): the
// server holds the target for this viewer and sends nothing to the device.
// Touching the screen also takes control, but acts on the device as it does.
// Only the button takes taps; the pill sits over the device and must not eat
// taps meant for it. It is shown regardless of "Show touches", which is a
// separate choice about drawing gestures.
//
// When the server has /api/transactions it also reads the target's agent
// transaction, and the pill goes editing -> updated / failed around an edit
// (see docs/superpowers/specs/2026-12-04-agent-pill-motion.md). A server
// without the route leaves it on driving and waiting.
//
// It also builds the X-Loupe-Viewer header this viewer's own /api/input
// calls carry, so the server counts an iOS button or a rotation as the
// person's rather than refusing it as an agent's.

export const MSG_CONTROL = 0x08;
export const MSG_TAKE_OVER = 0x17;

// decodeControl parses a MsgControl body (without its type byte). A body
// that does not parse reads as free and idle rather than throwing: a stale
// pill is worse than a missing one.
export function decodeControl(body) {
  try {
    const st = JSON.parse(new TextDecoder().decode(body));
    return {
      held: !!st.held,
      holder: Number(st.holder) || 0,
      agent: st.agent === 'driving' || st.agent === 'waiting' ? st.agent : 'idle',
      agentName: typeof st.agentName === 'string' ? st.agentName : '',
    };
  } catch (_) {
    return { held: false, holder: 0, agent: 'idle', agentName: '' };
  }
}

// pillText is what the pill says for a state, or '' for none. self is
// init's viewer id, 0 when the server sent none. "waiting for you" is said
// only to the viewer holding the target; another viewer is told the agent is
// waiting, without the "you".
export function pillText(st, self) {
  const who = st.agentName || 'An agent';
  if (st.agent === 'driving') return `${who} is driving`;
  if (st.agent === 'waiting') {
    return !self || !st.holder || st.holder === self
      ? `${who} is waiting for you`
      : `${who} is waiting`;
  }
  return '';
}

// heldByOther is whether a different viewer holds the device: the Tools
// sheet offers Take Over then. self is init's viewer id, 0 when none.
export function heldByOther(st, self) {
  return !!(st.held && st.holder && self && st.holder !== self);
}

// viewerHeaders is what this viewer adds to its own /api/input requests.
export function viewerHeaders(self) {
  return self ? { 'X-Loupe-Viewer': String(self) } : {};
}

// The pill's motion and haptics, in one block (the colours are style.css's
// tokens). Durations are milliseconds. The spring is the spec's CSS form of
// response 0.32, damping 0.82.
const SPRING = 'cubic-bezier(0.34, 1.3, 0.64, 1)';
// Where the pill's top edge sits in its slot, in the slot's own pixels. The
// frame API carries no safe-area field, so this is read off what it does
// carry: a cutout path's bottom edge, else a share of the display's width
// that clears the island or status bar. The shares are chosen figures, not
// measured ones: a 59 pt safe area on a 393 pt wide iPhone 15 Pro, and 36 dp
// (status bar plus punch hole) on a 411 dp wide Pixel 7a.
export const PILL_FRAMELESS_TOP = 12;
export const PILL_GAP = 8;
const SAFE_TOP_SHARE = { ios: 59 / 393, android: 36 / 411 };

// pillTop is the clearance for a framed, upright device: `scale` is the
// frame-to-screen scale, `kind` is 'ios' or 'android', `cutoutBottom` is the
// bottom of the cutout in display pixels when the frame declares one. A
// frameless view, a turned or zoomed one has no island under the pill's row,
// so it is 12 px from the slot's edge.
export function pillTop({ frame, scale, kind, cutoutBottom }) {
  if (!frame || !(scale > 0)) return PILL_FRAMELESS_TOP;
  const d = frame.display;
  if (!d || d.height < d.width || frame.rotation || frame.displayRotation || frame.contentRotation) {
    return PILL_FRAMELESS_TOP;
  }
  const clear = cutoutBottom > 0 ? cutoutBottom : d.width * (SAFE_TOP_SHARE[kind] || SAFE_TOP_SHARE.android);
  return Math.round((d.y + clear) * scale + PILL_GAP);
}

// pillBelow keeps the pill off the top banners (the clipboard offer, the
// record banner), which sit over the device under the top bar. `top` is the
// pill's top in the slot, `slotTop` the slot's top in the viewport, and
// `bannerBottoms` the viewport bottoms of the banners now shown. The pill goes
// under the lowest one and a gap, and stays put when none is in its way.
export function pillBelow(top, slotTop, bannerBottoms) {
  let out = top;
  for (const b of bannerBottoms) out = Math.max(out, Math.ceil(b - slotTop + PILL_GAP));
  return out;
}

export const TOKENS = {
  // The pill is at the top, so it comes down into place and leaves upward.
  appear: { ms: 280, easing: SPRING, y: -8, scale: 0.92 },
  disappear: { ms: 160, easing: 'ease-in', y: -4, scale: 0.96 },
  morph: { ms: 320, easing: SPRING },
  textOut: { ms: 90, easing: 'ease-in', y: -3 },
  textIn: { ms: 140, easing: 'ease-out', delay: 60, y: 3 },
  iconSwap: { ms: 180, easing: 'ease-out', from: 0.6, overshoot: 1.08 },
  check: { ms: 200, easing: 'ease-out' },
  button: { ms: 140 },
  pop: { ms: 240, peak: 1.06 },
  nudge: { ms: 260, up: -3, upAgain: -1.5 },
  // Reduced motion: every change is a cross-fade this long, and widths snap.
  reduced: { ms: 120 },
  dwellUpdated: 1500,
  dwellFailed: 3000,
  // Changes this close together collapse into the last.
  coalesce: 120,
  // Android Chrome's navigator.vibrate patterns, and the least gap between two.
  haptics: { success: [12], failure: [12, 50, 12], waiting: [8], takeOver: 10, gap: 1000 },
};

// The transactions long-poll holds for this long, under the server's 30 s cap.
const TX_WAIT = '25s';
const TX_RETRY_MAX = 15000;

const SVG_NS = 'http://www.w3.org/2000/svg';
const ICONS = {
  updated: 'M3.5 8.5l3 3 6-7',
  failed: 'M4.5 4.5l7 7M11.5 4.5l-7 7',
};

// What the mark is drawn as; a change of group swaps the icon.
function markGroup(kind) {
  if (kind === 'waiting') return 'dot';
  if (kind === 'updated') return 'check';
  if (kind === 'failed') return 'cross';
  return 'ring';
}

// viewFor is what the pill shows: {kind, text, takeOver}, or null for hidden.
// ctl is the decoded MsgControl, tx is {open, dwell} from the transaction
// reader, self is init's viewer id. Waiting outranks the rest, since it is
// the one state that needs the person; an open transaction outranks driving;
// a closed one holds the pill for its dwell.
export function viewFor(ctl, tx, self) {
  const takeOver = ctl.agent === 'driving';
  if (ctl.agent === 'waiting') return { kind: 'waiting', text: pillText(ctl, self), takeOver };
  if (tx.open) {
    const who = tx.open.agent || ctl.agentName || 'An agent';
    return { kind: 'editing', text: `${who} is editing`, takeOver };
  }
  if (tx.dwell) return { kind: tx.dwell.kind, text: tx.dwell.text, takeOver, tx: tx.dwell.id };
  if (ctl.agent === 'driving') return { kind: 'driving', text: pillText(ctl, self), takeOver };
  return null;
}

function sameView(a, b) {
  if (!a || !b) return a === b;
  return a.kind === b.kind && a.text === b.text && a.takeOver === b.takeOver;
}

// txTracker folds each transaction the reader sees into {open, closed}.
// open is the transaction while it is open. closed is set once per
// transaction that ended while this page was watching: {kind, text, id}. One
// that had already ended when the first poll came back is not news, so it is
// ignored; so is a cancelled one, which nothing sets yet.
export function txTracker() {
  let primed = false;
  let handled = '';
  return {
    feed(tx) {
      const first = !primed;
      primed = true;
      if (!tx) return { open: null, closed: null };
      if (tx.state === 'open') return { open: tx, closed: null };
      const fresh = tx.id !== handled;
      handled = tx.id;
      if (first || !fresh || tx.state === 'cancelled') return { open: null, closed: null };
      if (tx.state === 'done') {
        return { open: null, closed: { kind: 'updated', text: tx.detail || 'Updated', id: tx.id } };
      }
      return { open: null, closed: { kind: 'failed', text: 'Edit failed', id: tx.id } };
    },
  };
}

// A 404 with a body that is not JSON is the mux's own "404 page not found":
// this loupe has no such route. loupe's own 404s are JSON errors.
export function routeMissing(body) {
  try {
    JSON.parse(body);
    return false;
  } catch (_) {
    return true;
  }
}

// mount(deps) builds the pill.
//
// deps:
//   doc -- the document.
//   host -- the element whose data-agent style.css reads; doc.body by default.
//   anchor -- the element the pill goes in, a box over the device's frame
//     box; style.css seats the pill under --pill-top; host by default.
//   report(obj) -- client telemetry.
//   takeOver() -- sends MsgTakeOver on the session; throws when it cannot.
//   onHeldByOther(on) -- optional; called when whether another viewer holds
//     the device changes (the Tools sheet's Control section follows it).
//   onHeldBySelf(on) -- optional; called when whether this viewer holds the
//     device changes (the embedded view's dock says so).
//   onAgent(state, name) -- optional; called when the agent's state on the
//     session ('driving', 'waiting' or 'idle') or its name changes. Synced
//     input reads it to skip a sibling an agent is using.
//
// Optional, and each one off when absent, which is how the tests leave them:
//   setTimeout, clearTimeout, now -- with them, changes within TOKENS.coalesce
//     collapse, the pill animates, and a transaction's dwell ends. Without
//     them every change is applied at once.
//   fetch, targetId() -- with the timers, the pill reads /api/transactions.
//   matchMedia -- reads prefers-reduced-motion at each change.
//   vibrate(pattern) -- navigator.vibrate, where there is one.
export function mount(deps) {
  const host = deps.host || deps.doc.body;
  const doc = deps.doc;
  const timed = !!(deps.setTimeout && deps.clearTimeout);
  const now = deps.now || Date.now;
  const pill = doc.createElement('div');
  pill.className = 'agentPill';
  pill.setAttribute('role', 'status');
  pill.hidden = true;
  // The ring, the dot, a check or a cross: style.css picks by data-agent.
  // It says nothing a screen reader needs beyond the label.
  const mark = doc.createElement('span');
  mark.className = 'agentPillMark';
  mark.setAttribute('aria-hidden', 'true');
  pill.appendChild(mark);
  const label = doc.createElement('span');
  label.className = 'agentPillText';
  pill.appendChild(label);
  const button = doc.createElement('button');
  button.className = 'agentPillTakeOver';
  button.type = 'button';
  button.textContent = 'Take over';
  button.hidden = true;
  pill.appendChild(button);
  (deps.anchor || host).appendChild(pill);

  button.addEventListener('click', () => {
    const rec = { event: 'control-takeover', agent: last.agentName };
    buzz(TOKENS.haptics.takeOver, true);
    try {
      deps.takeOver();
    } catch (err) {
      rec.error = String((err && err.message) || err);
    }
    if (deps.report) deps.report(rec);
  });

  let self = 0;
  // MsgInit's info.control: whether this session accepts input at all.
  let allowed = false;
  let last = { held: false, holder: 0, agent: 'idle', agentName: '' };
  const tx = { open: null, dwell: null };

  let otherHolds = false;
  function setOther(on) {
    if (on === otherHolds) return;
    otherHolds = on;
    if (deps.onHeldByOther) deps.onHeldByOther(on);
  }

  let selfHolds = false;
  function setSelf(on) {
    if (on === selfHolds) return;
    selfHolds = on;
    if (deps.onHeldBySelf) deps.onHeldBySelf(on);
  }

  // The agent state last told to onAgent, so it fires on a change only.
  let agentSeen = 'idle\u0000';
  function setAgent(state, name) {
    const key = state + '\u0000' + name;
    if (key === agentSeen) return;
    agentSeen = key;
    if (deps.onAgent) deps.onAgent(state, name);
  }

  // --- haptics -------------------------------------------------------------

  let lastBuzz = -Infinity;
  // buzz vibrates once, if this page can and is on screen, and not twice
  // inside TOKENS.haptics.gap. force skips the gap: a tap is the person's own.
  function buzz(pattern, force) {
    if (!deps.vibrate || doc.hidden) return;
    const t = now();
    if (!force && t - lastBuzz < TOKENS.haptics.gap) return;
    try {
      if (deps.vibrate(pattern) !== false) lastBuzz = t;
    } catch (_) { /* a browser that refuses is the same as none */ }
  }

  // --- the content ---------------------------------------------------------

  let shownIcon = '';
  let iconPath = null;
  function setIcon(kind) {
    const want = ICONS[kind] ? kind : '';
    if (want === shownIcon) return;
    shownIcon = want;
    iconPath = null;
    mark.replaceChildren();
    if (!want) return;
    const svg = doc.createElementNS(SVG_NS, 'svg');
    svg.setAttribute('viewBox', '0 0 16 16');
    const path = doc.createElementNS(SVG_NS, 'path');
    path.setAttribute('d', ICONS[want]);
    // Normalised, so the draw-on is one 0..1 dash offset whatever the path.
    path.setAttribute('pathLength', '1');
    svg.appendChild(path);
    mark.appendChild(svg);
    iconPath = path;
  }

  // paint puts a view's content in the pill, not its size or its animation.
  function paint(v) {
    label.textContent = v.text;
    pill.dataset.agent = v.kind;
    setIcon(v.kind);
    button.hidden = !v.takeOver;
  }

  // --- motion --------------------------------------------------------------

  const animatable = timed && typeof pill.animate === 'function';
  function reduced() {
    try {
      return !!(deps.matchMedia && deps.matchMedia('(prefers-reduced-motion: reduce)').matches);
    } catch (_) {
      return false;
    }
  }
  let running = [];
  // go starts one animation and remembers it, so a change of mind can cancel it.
  function go(el, frames, opts) {
    const a = el.animate(frames, opts);
    running.push(a);
    return a;
  }
  function cancelAll() {
    for (const a of running) {
      try { a.cancel(); } catch (_) { /* already gone */ }
    }
    running = [];
  }
  let gen = 0;
  let swapTimer = null;
  let swapView = null;
  // flush finishes a swap that is waiting for its timer.
  function flush() {
    if (!swapTimer) return;
    deps.clearTimeout(swapTimer);
    swapTimer = null;
    paint(swapView);
  }
  function setMs(ms) {
    if (pill.style.setProperty) pill.style.setProperty('--agent-pill-morph', `${ms}ms`);
  }

  function appear(v, slow) {
    paint(v);
    pill.hidden = false;
    if (!animatable) return;
    if (slow) {
      go(pill, [{ opacity: 0 }, { opacity: 1 }], { duration: TOKENS.reduced.ms, easing: 'linear' });
      return;
    }
    const t = TOKENS.appear;
    go(pill, [
      { opacity: 0, transform: `translateY(${t.y}px) scale(${t.scale})` },
      { opacity: 1, transform: 'none' },
    ], { duration: t.ms, easing: t.easing });
    if (v.kind === 'updated') drawCheck(0);
  }

  function disappear(slow) {
    const my = ++gen;
    if (!animatable) {
      pill.hidden = true;
      return;
    }
    const t = TOKENS.disappear;
    const a = slow
      ? go(pill, [{ opacity: 1 }, { opacity: 0 }], { duration: TOKENS.reduced.ms, easing: 'linear', fill: 'forwards' })
      : go(pill, [
        { opacity: 1, transform: 'none' },
        { opacity: 0, transform: `translateY(${t.y}px) scale(${t.scale})` },
      ], { duration: t.ms, easing: t.easing, fill: 'forwards' });
    a.onfinish = () => {
      if (my !== gen) return;
      cancelAll();
      pill.hidden = true;
    };
  }

  function drawCheck(delay) {
    if (!iconPath || !iconPath.animate) return;
    go(iconPath, [{ strokeDashoffset: 1 }, { strokeDashoffset: 0 }],
      { duration: TOKENS.check.ms, easing: TOKENS.check.easing, delay, fill: 'backwards' });
  }

  function pop(delay) {
    go(pill, [{ transform: 'scale(1)' }, { transform: `scale(${TOKENS.pop.peak})`, offset: 0.4 }, { transform: 'scale(1)' }],
      { duration: TOKENS.pop.ms, easing: 'ease-in-out', delay });
  }

  function nudge(delay) {
    const n = TOKENS.nudge;
    go(pill, [
      { transform: 'translateY(0)' },
      { transform: `translateY(${n.up}px)`, offset: 0.25 },
      { transform: 'translateY(0)', offset: 0.5 },
      { transform: `translateY(${n.upAgain}px)`, offset: 0.75 },
      { transform: 'translateY(0)' },
    ], { duration: n.ms, easing: 'ease-out', delay });
  }

  // morph takes the pill from prev to next in place: the width moves to the
  // next content's, the old text leaves, the new one comes in, and the mark
  // swaps when its kind of mark changes.
  function morph(prev, next) {
    // Read where the width is now, and finish a swap still waiting, so a
    // change that lands mid-animation starts from the current values.
    const w0 = pill.getBoundingClientRect().width;
    flush();
    cancelAll();
    pill.style.width = '';
    if (reduced()) {
      setMs(TOKENS.reduced.ms);
      paint(next);
      for (const el of [mark, label]) go(el, [{ opacity: 0 }, { opacity: 1 }], { duration: TOKENS.reduced.ms, easing: 'linear' });
      return;
    }
    setMs(TOKENS.morph.ms);
    // Measure the next content in place, then put the previous back for the
    // first frames: nothing is painted in between.
    const was = { kind: pill.dataset.agent, text: label.textContent, takeOver: !button.hidden };
    paint(next);
    const w1 = pill.getBoundingClientRect().width;
    paint(was.kind ? { ...was } : prev);
    const swapGroup = markGroup(prev.kind) !== markGroup(next.kind);
    if (w1 !== w0 && w0 > 0) {
      pill.style.width = `${w0}px`;
      const a = go(pill, [{ width: `${w0}px` }, { width: `${w1}px` }], { duration: TOKENS.morph.ms, easing: TOKENS.morph.easing });
      const my = gen;
      a.onfinish = () => { if (my === gen) pill.style.width = ''; };
    }
    const out = TOKENS.textOut;
    // These hold their end frame until the swap, which then lets go of them.
    const leaving = [go(label, [{ opacity: 1, transform: 'translateY(0)' }, { opacity: 0, transform: `translateY(${out.y}px)` }],
      { duration: out.ms, easing: out.easing, fill: 'forwards' })];
    if (prev.takeOver && !next.takeOver) {
      leaving.push(go(button, [{ opacity: 1 }, { opacity: 0 }], { duration: TOKENS.button.ms, easing: 'linear', fill: 'forwards' }));
    }
    const my = gen;
    swapView = next;
    swapTimer = deps.setTimeout(() => {
      swapTimer = null;
      if (my !== gen) return;
      for (const a of leaving) {
        try { a.cancel(); } catch (_) { /* already gone */ }
      }
      running = running.filter((a) => !leaving.includes(a));
      paint(next);
      const t = TOKENS.textIn;
      go(label, [{ opacity: 0, transform: `translateY(${t.y}px)` }, { opacity: 1, transform: 'translateY(0)' }],
        { duration: t.ms, easing: t.easing, delay: t.delay, fill: 'backwards' });
      if (swapGroup) {
        const i = TOKENS.iconSwap;
        go(mark, [{ transform: `scale(${i.from})` }, { transform: `scale(${i.overshoot})`, offset: 0.6 }, { transform: 'scale(1)' }],
          { duration: i.ms, easing: i.easing, delay: t.delay, fill: 'backwards' });
        if (next.kind === 'updated') drawCheck(t.delay);
      }
      if (!prev.takeOver && next.takeOver) {
        go(button, [{ opacity: 0 }, { opacity: 1 }], { duration: TOKENS.button.ms, easing: 'linear', delay: t.delay, fill: 'backwards' });
      }
    }, out.ms);
    emphasis(prev, next, out.ms);
  }

  // emphasis is the one pop or nudge a change gets. It transforms the
  // capsule, never its layout.
  function emphasis(prev, next, delay) {
    if (prev.kind === next.kind) return;
    if (next.tx !== undefined && next.tx === celebrated) return;
    if (next.kind === 'editing' && prev.kind === 'driving') pop(delay);
    else if (next.kind === 'updated') pop(delay + TOKENS.textIn.delay);
    else if (next.kind === 'failed' || next.kind === 'waiting') nudge(delay);
  }

  // cheer is the haptic for a change, when it has one. Never for an appear.
  function cheer(prev, next) {
    if (next && next.tx !== undefined && !prev) celebrated = next.tx;
    if (!prev || prev.kind === next.kind) return;
    const h = TOKENS.haptics;
    // A closed transaction is cheered once. Waiting can cut into its dwell,
    // and the pill falls back to it when waiting ends.
    if (next.tx !== undefined) {
      if (next.tx === celebrated) return;
      celebrated = next.tx;
    }
    if (next.kind === 'updated') buzz(h.success);
    else if (next.kind === 'failed') buzz(h.failure);
    else if (next.kind === 'waiting' && prev.kind === 'driving') buzz(h.waiting);
  }

  // --- applying a change ---------------------------------------------------

  let cur = null; // what the pill is showing, or heading to
  let celebrated = null; // the closed transaction that already got its pop and haptic
  let want = null; // what the state says it should show
  let appliedAt = -Infinity;
  let coalesceTimer = null;

  function transition(prev, next) {
    cur = next;
    ++gen;
    if (!next) {
      flush();
      cancelAll();
      disappear(reduced());
      delete host.dataset.agent;
    } else {
      // style.css glows the device off this while an agent is at work. A
      // transaction is the agent's work too.
      host.dataset.agent = next.kind === 'waiting' ? 'waiting' : 'driving';
      if (!prev) {
        flush();
        cancelAll();
        pill.style.width = '';
        setMs(reduced() ? TOKENS.reduced.ms : TOKENS.morph.ms);
        appear(next, reduced());
      } else if (!animatable) {
        paint(next);
      } else {
        morph(prev, next);
      }
      cheer(prev, next);
    }
    if (deps.report) {
      deps.report({
        event: 'control-banner',
        state: next ? next.kind : 'idle',
        agent: last.agentName,
        held: last.held,
      });
    }
  }

  function commit() {
    if (coalesceTimer) {
      deps.clearTimeout(coalesceTimer);
      coalesceTimer = null;
    }
    if (sameView(cur, want)) return;
    // Only a change starts the window: init's look at an idle pill is not one.
    appliedAt = now();
    transition(cur, want);
  }

  // refresh asks for what the state now says. The first change in a while is
  // applied at once; ones landing inside the coalescing window wait for its
  // end and the last of them wins.
  function refresh() {
    want = viewFor(last, tx, self);
    if (!timed) {
      if (!sameView(cur, want)) transition(cur, want);
      return;
    }
    const wait = appliedAt + TOKENS.coalesce - now();
    if (wait <= 0) commit();
    else if (!coalesceTimer) coalesceTimer = deps.setTimeout(commit, wait);
  }

  function show(st) {
    last = st;
    setOther(heldByOther(st, self));
    setSelf(!!(st.held && self && st.holder === self));
    setAgent(st.agent || 'idle', st.agentName || '');
    refresh();
  }

  // --- the transaction reader ----------------------------------------------

  const readerOn = !!(timed && deps.fetch && deps.targetId);
  let run = 0;
  let noRoute = false;
  let dwellTimer = null;
  let abort = null;
  let tracker = txTracker();
  const pausers = new Set();

  function pause(ms) {
    return new Promise((resolve) => {
      const t = deps.setTimeout(() => { pausers.delete(t); resolve(); }, ms);
      pausers.add(t);
    });
  }

  function stopDwell() {
    if (dwellTimer) deps.clearTimeout(dwellTimer);
    dwellTimer = null;
    tx.dwell = null;
  }

  function feed(raw) {
    const r = tracker.feed(raw);
    tx.open = r.open;
    if (r.closed) {
      stopDwell();
      tx.dwell = r.closed;
      const ms = r.closed.kind === 'updated' ? TOKENS.dwellUpdated : TOKENS.dwellFailed;
      dwellTimer = deps.setTimeout(() => {
        dwellTimer = null;
        tx.dwell = null;
        refresh();
      }, ms);
    }
    refresh();
  }

  async function poll(id) {
    let have = false;
    let after = 0;
    let fails = 0;
    while (id === run) {
      try {
        const q = `/api/transactions?target=${encodeURIComponent(deps.targetId())}${have ? `&after=${after}&wait=${TX_WAIT}` : ''}`;
        const res = await deps.fetch(q, abort ? { signal: abort.signal } : {});
        if (id !== run) return;
        if (res.status === 404) {
          const body = await res.text();
          if (id !== run) return;
          if (routeMissing(body)) {
            // This loupe predates the route: stay on driving and waiting,
            // and do not ask again on a reconnect. A page reload does.
            noRoute = true;
            if (deps.report) deps.report({ event: 'control-transactions', state: 'unsupported' });
            return;
          }
          throw new Error('no such target');
        }
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        const env = await res.json();
        if (id !== run) return;
        fails = 0;
        have = true;
        after = Number(env.seq) || 0;
        feed(env.transaction || null);
      } catch (_) {
        if (id !== run) return;
        fails++;
        await pause(Math.min(1000 * 2 ** (fails - 1), TX_RETRY_MAX));
      }
    }
  }

  function startReader() {
    if (!readerOn || noRoute) return;
    stopReader();
    abort = typeof AbortController === 'function' ? new AbortController() : null;
    poll(run).catch(() => {});
  }

  function stopReader() {
    run++;
    if (abort) abort.abort();
    abort = null;
    for (const t of pausers) deps.clearTimeout(t);
    pausers.clear();
    stopDwell();
    tx.open = null;
    tracker = txTracker();
  }

  // --- the session ---------------------------------------------------------

  return {
    onInit(info) {
      self = (info && info.viewer) || 0;
      allowed = !!(info && info.control);
      startReader();
      show(last);
    },
    handleMessage(body) {
      show(decodeControl(body));
    },
    // A new target or a dropped connection: the state belonged to a session
    // this page is no longer in, and the next one sends its own after init.
    // Nothing animates: the pill was about another session.
    clear() {
      self = 0;
      allowed = false;
      last = { held: false, holder: 0, agent: 'idle', agentName: '' };
      stopReader();
      if (coalesceTimer) deps.clearTimeout(coalesceTimer);
      coalesceTimer = null;
      appliedAt = -Infinity;
      setOther(false);
      setSelf(false);
      setAgent('idle', '');
      want = null;
      if (cur) {
        flush();
        cancelAll();
        ++gen;
        cur = null;
        pill.style.width = '';
        pill.hidden = true;
        delete host.dataset.agent;
        if (deps.report) deps.report({ event: 'control-banner', state: 'idle', agent: '', held: false });
      }
    },
    headers: () => viewerHeaders(self),
    // Whether the current session takes input: the nav row, the keyboard
    // and the clipboard gate on it.
    hasControl: () => allowed,
  };
}
