// Synced input: with two to four panes open, input given to the focused pane
// is mirrored to every other pane (issue #218).
//
// The source pane's own input path is not touched. pane.js sends its MSG_TOUCH
// and MSG_SCROLL first and only then calls onPointer / onWheel, and app.js
// calls key / text / button after its own send; every entry point here only
// records and enqueues. Nothing the source sends ever waits on this module.
//
// Each sibling gets one FIFO queue, so "tap the field, then type" stays in
// order even though the tap takes a dump on the sibling and the text does not.
// An action is sent one of two ways:
//   - by element: POST /api/input?target=<sibling> with a match, carrying the
//     sibling's own viewer headers, so the server resolves the node on that
//     device (id, then id+text, then text), and
//   - by relative point: the sibling pane's own socket, through
//     pane.sendTouchNorm / sendScrollNorm, or the same MSG_KEY / MSG_TEXT bytes
//     through pane.send.
// A tap is aimed by what was under the finger, read from a /api/ui tree of the
// source fetched before the pointerdown (a tree fetched after it can already
// show the next screen). No valid tree means the tap goes by relative point.
//
// The skip rules (another viewer holds the sibling, an agent claims or drives
// it, it is marked hands-off) live here, not on the server: a request with a
// viewer id is never refused (internal/httpapi/arbitrate.go), and the session
// socket has no check at all. Mirrored input is the person's input; the rules
// are manners, not a security boundary.
//
// Only app.js imports this module (trap 45). Everything it touches comes in
// through mount's deps.

export const DEFAULTS = {
  // Gesture classing, the server's own numbers (internal/session/gesture.go).
  slopFrac: 0.02,
  longPressMs: 500,
  // Source tree freshness.
  settleRefetchMs: 500,
  hoverRefetchMs: 2000,
  maxTreeAgeMs: 5000,
  // A source tree read that has not answered by then is given up, so the
  // next read can start. Past the server's own 10 s device deadline
  // (agentTimeout), so only a connection that never answers hits it.
  treeTimeoutMs: 11000,
  // One /api/input call; a long press adds its hold.
  callTimeoutMs: 8000,
  // A hubHeld reclaim restarts SpringBoard; the server gives it 30 s
  // (reclaimBudget, internal/target/ios/siminput.go).
  reclaimMs: 30000,
  queueDepth: 32,
  maxGestureMs: 10000,
  maxGesturePoints: 600,
  minLongPressMs: 500,
  maxLongPressMs: 10000,
  chipMs: 4000,
};

export const ACTION_DOWN = 0;
export const ACTION_UP = 1;
export const ACTION_MOVE = 2;
export const ACTION_CANCEL = 3;
const KEY_UP = 1;

// Android keycodes the nav row sends (internal/target/android/rotate.go).
// They are mirrored once, by name, as /api/input button actions, so an iOS
// sibling gets its own button and not a keycode it may not map.
export const NAV_KEYCODES = { 3: 'home', 4: 'back', 187: 'recents', 26: 'lock' };

const has = (s) => typeof s === 'string' && s.trim() !== '';

// bareId(id) -> what follows ":id/" when present, else the whole id. Sent
// bare, "send" matches com.a:id/send, com.b:id/send and an iOS accessibility
// identifier "send" (internal/target/match.go's suffix rule).
export function bareId(id) {
  if (!id) return '';
  const i = id.indexOf(':id/');
  return i >= 0 ? id.slice(i + 4) : id;
}

function contains(b, x, y) {
  return !!b && b.length === 4 && x >= b[0] && x <= b[2] && y >= b[1] && y <= b[3];
}
function area(b) {
  return (b[2] - b[0]) * (b[3] - b[1]);
}

// sourceKey(nodes, x, y, pickTarget) -> {id, label}, device pixels in.
// t is what a finger means at the point (inspect.js pickTarget). The label
// comes from the smallest node under the point inside t with text or desc,
// else the only text node in t, else the only desc node: a tap on the blank
// part of a row still names the row by its one label, and a row with two
// labels and neither under the finger names none.
export function sourceKey(nodes, x, y, pickTarget) {
  const t = pickTarget(nodes, x, y);
  if (!t) return { id: '', label: '' };
  let leaf = null;
  let best = Infinity;
  const texts = [];
  const descs = [];
  const walk = (n) => {
    if (!n) return;
    const labelled = has(n.text) || has(n.desc);
    if (labelled && contains(n.bounds, x, y) && area(n.bounds) <= best) {
      leaf = n;
      best = area(n.bounds);
    }
    if (has(n.text)) texts.push(n);
    if (has(n.desc)) descs.push(n);
    for (const c of n.children || []) walk(c);
  };
  walk(t);
  if (!leaf && (has(t.text) || has(t.desc))) leaf = t;
  if (!leaf && texts.length === 1) leaf = texts[0];
  if (!leaf && !texts.length && descs.length === 1) leaf = descs[0];
  const id = bareId(t.id) || (leaf ? bareId(leaf.id) : '');
  const label = leaf ? (has(leaf.text) ? leaf.text : leaf.desc) : '';
  return { id, label };
}

// classify(points, w, h, opts) -> 'tap' | 'longPress' | 'swipe'. points are
// [{nx, ny, t}] from down to up in [0,1] stream coordinates; w and h are the
// stream's size. Past 2% of the short side anywhere is a swipe.
export function classify(points, w, h, opts = DEFAULTS) {
  const p0 = points[0];
  const slop = opts.slopFrac * Math.min(w, h);
  for (const p of points) {
    if (Math.hypot((p.nx - p0.nx) * w, (p.ny - p0.ny) * h) > slop) return 'swipe';
  }
  const dur = points[points.length - 1].t - p0.t;
  return dur >= opts.longPressMs ? 'longPress' : 'tap';
}

// treeValid(entry, at, treeIsStale, opts) -> '' when the tree may aim a tap
// pressed at `at`, else why not. entry is {tree, startedAt, doneAt}; at is
// {downAt, lastInputAt, target, codedW, codedH}.
export function treeValid(entry, at, treeIsStale, opts = DEFAULTS) {
  if (!entry || !entry.tree || entry.doneAt == null) return 'noTree';
  if (entry.doneAt > at.downAt) return 'noTree';
  if (at.lastInputAt != null && at.lastInputAt >= entry.startedAt) return 'noTree';
  if (entry.tree.target !== at.target) return 'noTree';
  if (treeIsStale(entry.tree, at.codedW, at.codedH)) return 'noTree';
  if (at.downAt - entry.doneAt > opts.maxTreeAgeMs) return 'noTree';
  return '';
}

// outcome(answer) -> how the ladder reads one /api/input answer.
// answer is {status, code}; status 0 is a timeout or network error.
export function outcome(a) {
  if (a.status === 200) return 'ok';
  if (a.status === 404 && a.code === 'noMatch') return 'noMatch';
  if (a.status === 409 && a.code === 'ambiguous') return 'ambiguous';
  // Nothing was touched: UI automation busy or no session (409 with no
  // code), or no inspector / no LongPress / no control (501).
  if (a.status === 409 && !a.code) return 'busy';
  if (a.status === 501) return 'noInspector';
  // hubHeld, touchRejected, runnerStarting, and anything else: the device
  // refused, or the outcome is unknown and the server may still tap.
  return 'stop';
}

// ladder(key, post) -> {via, code, reason}. post(match) resolves to an
// answer. Rungs: {id}, then {id, text} when the id was ambiguous, then
// {text}. via 'coords' means the caller sends the relative point; 'failed'
// means it must send nothing, since the server may already have tapped.
// post answers null when the caller stopped the action: via 'stopped'.
export async function ladder(key, post) {
  const stopped = { via: 'stopped', code: '', reason: '' };
  const failed = (a) => ({ via: 'failed', code: a.code || (a.status ? String(a.status) : 'network'), reason: '' });
  const coords = (reason) => ({ via: 'coords', code: '', reason });
  const label = has(key.label) ? key.label : '';
  if (key.id) {
    const a = await post({ id: key.id });
    if (!a) return stopped;
    const o = outcome(a);
    if (o === 'ok') return { via: 'id', code: '', reason: '' };
    if (o === 'stop') return failed(a);
    if (o === 'busy' || o === 'noInspector') return coords(o);
    if (o === 'ambiguous') {
      if (!label) return coords('ambiguous');
      const b = await post({ id: key.id, text: label });
      if (!b) return stopped;
      const ob = outcome(b);
      if (ob === 'ok') return { via: 'id+text', code: '', reason: '' };
      if (ob === 'stop') return failed(b);
      if (ob === 'busy' || ob === 'noInspector') return coords(ob);
      if (ob === 'ambiguous') return coords('ambiguous');
      // noMatch: the label alone, below.
    }
  }
  if (label) {
    const a = await post({ text: label });
    if (!a) return stopped;
    const o = outcome(a);
    if (o === 'ok') return { via: 'text', code: '', reason: '' };
    if (o === 'stop') return failed(a);
    if (o === 'busy' || o === 'noInspector') return coords(o);
    return coords(o === 'ambiguous' ? 'ambiguous' : 'noMatch');
  }
  return coords('noMatch');
}

// canonButton(name) -> the button's name across OSes, or '' for one sync
// does not mirror.
const CANON = { home: 'home', back: 'back', recents: 'recents', appSwitcher: 'recents', lock: 'lock' };

// mapButton(name, os) -> the /api/input button that sibling takes, or ''
// when it has none (Back on iOS). Android answers 400 to appSwitcher; iOS
// takes appSwitcher, home and lock (internal/target/ios/siminput.go).
export function mapButton(name, os) {
  if (os === 'tvos') {
    if (name === 'back') return 'menu';
    return ['up', 'down', 'left', 'right', 'select', 'menu', 'home', 'playPause'].includes(name) ? name : '';
  }
  if (os === 'watchos' && ['crown', 'crownUp', 'crownDown'].includes(name)) return name;
  const c = CANON[name];
  if (!c) return '';
  if (os === 'ios' || os === 'watchos') return c === 'recents' ? 'appSwitcher' : c === 'back' ? '' : c;
  return c;
}

// buttonLabel(name) -> how a chip names a button the sibling lacks.
const BUTTON_LABEL = { back: 'Back', home: 'Home', recents: 'Recents', lock: 'Lock' };

// gate(pane, target) -> '' to drive the sibling, else why it is skipped.
// Evaluated when an action reaches the head of the sibling's queue.
export function gate(pane, target) {
  if (!pane || !pane.open || !pane.info || !pane.info.control) return 'no control';
  if (pane.heldByOther) return 'held by another viewer';
  const ag = pane.agent;
  if (ag && (ag.state === 'driving' || ag.state === 'waiting')) return `agent: ${ag.name || 'agent'}`;
  if (target && target.claim) return `claimed by ${target.claim.agent || target.claim.session || 'an agent'}`;
  if (target && target.handsOff) return 'hands off';
  return '';
}

// Queue holds one sibling's actions, in order. run(action, alive) does one
// action; alive() turns false when the queue is cleared under it.
export function createQueue(depth, run, onDrop) {
  let items = [];
  let running = false;
  let gen = 0;
  let dropped = 0;
  const q = {
    get length() { return items.length; },
    get running() { return running; },
    get dropped() { return dropped; },
    push(action) {
      const tail = items[items.length - 1];
      if (action.kind === 'wheel' && tail && tail.kind === 'wheel') {
        tail.h += action.h;
        tail.v += action.v;
        tail.nx = action.nx;
        tail.ny = action.ny;
        return true;
      }
      if (items.length >= depth) {
        dropped++;
        if (onDrop) onDrop(dropped);
        return false;
      }
      items.push(action);
      q.pump();
      return true;
    },
    pump() {
      if (running || !items.length) return;
      const action = items.shift();
      const my = gen;
      running = true;
      let p;
      try {
        p = Promise.resolve(run(action, () => my === gen));
      } catch (e) {
        p = Promise.resolve();
      }
      p.catch(() => {}).then(() => {
        // Cleared under it: clear() already let a newer action start, and
        // that one owns running now.
        if (my !== gen) return;
        running = false;
        if (!items.length) dropped = 0;
        q.pump();
      });
    },
    clear() {
      gen++;
      items = [];
      running = false;
      dropped = 0;
    },
  };
  return q;
}

// mount(deps) -> the sync controller. deps:
//   panes          createPanes' list: list(), focused()
//   fetchImpl      fetch
//   pickTarget     inspect.js pickTarget
//   treeIsStale    inspect.js treeIsStale
//   targetFor(id)  the /api/targets entry for a target id: {os, claim, handsOff}
//   report(rec)    client telemetry
//   now()          ms clock
//   setTimeout / clearTimeout
//   onState(id)    a pane's sync state changed: repaint its header
//   opts           overrides of DEFAULTS, for tests
export function mount(deps) {
  const opts = { ...DEFAULTS, ...(deps.opts || {}) };
  const now = deps.now || (() => Date.now());
  const setT = deps.setTimeout || ((fn, ms) => setTimeout(fn, ms));
  const clearT = deps.clearTimeout || ((h) => clearTimeout(h));
  const report = (rec) => { try { deps.report && deps.report(rec); } catch (_) {} };
  const notify = (id) => { try { deps.onState && deps.onState(id); } catch (_) {} };
  const targetFor = (id) => { try { return (deps.targetFor && deps.targetFor(id)) || null; } catch (_) { return null; } };

  let on = false;
  // The focused pane and its target when sync last looked: a pane that
  // changes target is a new source too.
  let sourceId = null;
  let sourceTarget = null;
  // The warm source tree: {tree, target, startedAt, doneAt}.
  let entry = null;
  // The source generation: bumped when the source changes, so a read for an
  // old source neither blocks nor lands for the new one.
  let treeGen = 0;
  let inflight = -1; // the generation whose read is out, or -1
  let again = false;
  let lastFetchAt = -Infinity;
  let lastInputAt = null;
  let settleTimer = null;
  // The source gesture under way.
  let depth = 0;
  let gesture = null;
  // Per sibling: {q, targetId, result}. result is the last chip-worthy
  // outcome: {kind, text, tone, title, at, sticky}.
  const sibs = new Map();
  // The settle functions of source button presses whose clock is stopped
  // while the page asks the person something (see sourcePressed). A new
  // source settles them false.
  const paused = new Set();

  const list = () => deps.panes.list();
  const focused = () => deps.panes.focused();
  const siblings = (src) => list().filter((p) => p !== src && p.id !== (src && src.id));

  // ---- source tree ----------------------------------------------------------

  function newSource() {
    treeGen++;
    again = false;
    entry = null;
    // A button whose press waits on a prompt (hubHeld can stay open for
    // minutes) is dropped for every sibling, so the new source's input does
    // not queue behind it.
    for (const settle of [...paused]) settle(false);
  }

  // checkSource() -> true when the focused pane, or its target, changed
  // since sync last looked. A drawer pick fires panes.onChange, but the
  // target list's fallback (pollTargets in app.js) switches a pane without
  // one, so fetchTree checks too.
  function checkSource() {
    const f = focused();
    const fid = f ? f.id : null;
    const ftarget = f ? f.targetId : null;
    if (fid === sourceId && ftarget === sourceTarget) return false;
    sourceId = fid;
    sourceTarget = ftarget;
    const s = fid != null ? sibs.get(fid) : null;
    if (s) { s.q.clear(); sibs.delete(fid); }
    gesture = null;
    depth = 0;
    newSource();
    return true;
  }

  function fetchTree() {
    if (!on) return;
    checkSource();
    if (inflight === treeGen) { again = true; return; }
    const p = focused();
    if (!p || !p.targetId) return;
    const target = p.targetId;
    const startedAt = now();
    const my = treeGen;
    lastFetchAt = startedAt;
    inflight = my;
    const ctl = typeof AbortController === 'function' ? new AbortController() : null;
    let settled = false;
    const finish = (tree) => {
      if (settled) return;
      settled = true;
      clearT(timer);
      if (my !== treeGen) return; // the source changed: this read is not its tree
      // 501 no inspector, 409 busy (trap 46), a timeout: taps go by coords.
      entry = tree && tree.nodes ? { tree, target, startedAt, doneAt: now() } : null;
      inflight = -1;
      if (again) { again = false; fetchTree(); }
    };
    const timer = setT(() => { if (ctl) ctl.abort(); finish(null); }, opts.treeTimeoutMs);
    Promise.resolve()
      .then(() => deps.fetchImpl(`/api/ui?target=${encodeURIComponent(target)}`, ctl ? { signal: ctl.signal } : undefined))
      .then((r) => (r.ok ? r.json() : null))
      .then(finish, () => finish(null));
  }

  function sourceInput(t) {
    lastInputAt = t == null ? now() : t;
    if (settleTimer != null) clearT(settleTimer);
    settleTimer = setT(() => { settleTimer = null; fetchTree(); }, opts.settleRefetchMs);
  }

  // ---- chips ------------------------------------------------------------------

  function sib(p) {
    let s = sibs.get(p.id);
    if (!s || s.targetId !== p.targetId) {
      if (s) s.q.clear();
      s = { targetId: p.targetId, result: null, q: null };
      s.q = createQueue(opts.queueDepth, (a, alive) => runAction(p, s, a, alive), (n) => {
        s.result = { text: `behind, dropped ${n}`, tone: 'warn', title: 'Sync input fell behind', at: now(), sticky: 'queue' };
        notify(p.id);
      });
      sibs.set(p.id, s);
    }
    return s;
  }

  function setResult(p, s, r) {
    s.result = r ? { ...r, at: now() } : null;
    notify(p.id);
  }

  const REASON_TITLE = {
    noMatch: 'no match',
    ambiguous: 'ambiguous',
    noTree: 'no tree',
    noInspector: 'no inspector',
    busy: 'inspector busy',
  };
  const CODE_TEXT = {
    hubHeld: 'Xcode holds buttons',
    touchRejected: 'touch rejected',
    runnerStarting: 'starting',
    timeout: 'timed out',
    network: 'no answer',
  };

  // The action is `input`, not `kind`: /api/log stamps every client
  // record kind:"client" and would overwrite it.
  function record(p, a, via, extra = {}) {
    report({
      event: 'sync-mirror',
      pane: p.id,
      target: p.targetId,
      input: a.kind,
      via,
      code: extra.code || '',
      reason: extra.reason || '',
      ms: Math.round(now() - a.at),
      treeAgeMs: a.treeAgeMs == null ? null : Math.round(a.treeAgeMs),
    });
  }

  function skip(p, s, a, why) {
    record(p, a, 'skipped', { reason: why });
    setResult(p, s, { text: why, tone: 'warn', title: `Not mirrored: ${why}`, sticky: 'gate' });
  }

  function fail(p, s, a, code) {
    record(p, a, 'failed', { code });
    const text = CODE_TEXT[code] || `failed ${code}`;
    setResult(p, s, { text, tone: 'warn', title: `Mirrored input failed: ${code}`, sticky: 'fail' });
  }

  function done(p, s, a, via, reason) {
    record(p, a, via, { reason });
    if (via === 'coords' && (a.kind === 'tap' || a.kind === 'longPress')) {
      setResult(p, s, {
        text: reason === 'ambiguous' ? 'coords (ambiguous)' : 'coords',
        coords: true,
        tone: 'warn',
        title: `By position: ${REASON_TITLE[reason] || reason}`,
      });
    } else {
      setResult(p, s, { text: 'synced', tone: 'ok', title: `Mirrored ${a.kind}${via === 'id' || via === 'id+text' || via === 'text' ? ` by ${via}` : ''}` });
    }
  }

  // ---- sending ----------------------------------------------------------------

  const wait = (ms, alive) => new Promise((resolve) => {
    if (!alive()) { resolve(); return; }
    setT(resolve, ms);
  });

  // post(targetId, headers, body, timeout) -> {status, code}; status 0 for a
  // timeout or a network error. headers are the sibling's own viewer headers,
  // read when its action started.
  function post(targetId, headers, body, timeout) {
    return new Promise((resolve) => {
      let settled = false;
      const end = (a) => { if (!settled) { settled = true; resolve(a); } };
      const timer = setT(() => end({ status: 0, code: 'timeout' }), timeout);
      Promise.resolve()
        .then(() => deps.fetchImpl(`/api/input?target=${encodeURIComponent(targetId || '')}`, {
          method: 'POST',
          headers: { 'Content-Type': 'application/json', ...headers },
          body: JSON.stringify(body),
        }))
        .then(async (r) => {
          let code = '';
          if (!r.ok) {
            try { const j = await r.json(); code = (j && j.code) || ''; } catch (_) {}
          }
          return { status: r.status, code };
        })
        .then((a) => { clearT(timer); end(a); }, () => { clearT(timer); end({ status: 0, code: 'network' }); });
    });
  }

  // Both lift the finger even when the queue was cleared mid-gesture (a
  // stuck finger on the sibling is worse than a short press), but only on the
  // target the gesture started on: after a retarget the pane's connection is
  // another device's, which never saw the down.
  async function tapByPoint(p, a, alive, sameTarget) {
    if (!p.sendTouchNorm(ACTION_DOWN, a.nx, a.ny)) return false;
    if (a.kind === 'longPress') await wait(a.ms, alive);
    if (sameTarget()) p.sendTouchNorm(ACTION_UP, a.nx, a.ny);
    return true;
  }

  async function replay(p, a, alive, sameTarget) {
    const pts = a.points;
    if (!p.sendTouchNorm(ACTION_DOWN, pts[0].nx, pts[0].ny)) return false;
    let last = pts[0];
    for (let i = 1; i < pts.length - 1; i++) {
      await wait(pts[i].t - pts[i - 1].t, alive);
      if (!alive()) break;
      p.sendTouchNorm(ACTION_MOVE, pts[i].nx, pts[i].ny);
      last = pts[i];
    }
    const end = alive() ? pts[pts.length - 1] : last;
    if (alive() && pts.length > 1) await wait(end.t - last.t, alive);
    if (sameTarget()) p.sendTouchNorm(ACTION_UP, end.nx, end.ny);
    return true;
  }

  // sourcePressed(pressed) -> {done, asking, answered}. done resolves true
  // once the source's own press went through, and false when it failed, was
  // declined, or did not answer within one call of the press. asking() stops
  // that clock while the page asks the person something (hubHeld), since
  // their time is not a call's; answered() starts it again with room for the
  // server's reclaim and one more press. With the clock stopped, the source
  // changing settles it false (newSource), and so does asking() after the
  // source already changed; answered() then does nothing.
  function sourcePressed(pressed) {
    const gen = treeGen;
    let timer = null;
    let settled = false;
    let resolveDone;
    const done = new Promise((r) => { resolveDone = r; });
    const stopClock = () => { if (timer != null) clearT(timer); timer = null; };
    const settle = (v) => {
      if (settled) return;
      settled = true;
      paused.delete(settle);
      stopClock();
      resolveDone(v);
    };
    const arm = (ms) => {
      stopClock();
      if (!settled) timer = setT(() => settle(false), ms);
    };
    const asking = () => {
      if (settled) return;
      if (gen !== treeGen) { settle(false); return; }
      stopClock();
      paused.add(settle);
    };
    const answered = () => {
      paused.delete(settle);
      arm(opts.reclaimMs + opts.callTimeoutMs);
    };
    arm(opts.callTimeoutMs);
    Promise.resolve(pressed).then((v) => settle(!!v), () => settle(false));
    return { done, asking, answered };
  }

  async function runAction(p, s, a, alive) {
    // A button waits for the source's own press, in its place in the queue;
    // one the source never pressed is dropped. a.pressed is already bounded
    // from the press (see button).
    if (a.pressed && !(await a.pressed)) return;
    // Bound to the target this queue was built for: a pane that changes
    // target gets nothing more from it, under either target or viewer id.
    const targetId = s.targetId;
    const sameTarget = () => p.targetId === targetId;
    const live = () => on && alive() && sameTarget();
    if (!live()) return;
    const why = gate(p, targetFor(targetId));
    if (why) { skip(p, s, a, why); return; }
    let headers = {};
    try { headers = p.viewerHeaders(); } catch (_) {}
    // call(body, timeout) -> the answer, or null when the action was stopped
    // or the sibling's gate closed before this call; stop holds the gate.
    let stop = '';
    const call = (body, timeout) => {
      if (!live()) return Promise.resolve(null);
      const g = gate(p, targetFor(targetId));
      if (g) { stop = g; return Promise.resolve(null); }
      return post(targetId, headers, body, timeout);
    };
    const noControl = () => skip(p, s, a, 'no control');
    switch (a.kind) {
      case 'tap':
      case 'longPress': {
        let r = { via: 'coords', code: '', reason: a.reason || 'noTree' };
        if (!a.reason) {
          const timeout = opts.callTimeoutMs + (a.kind === 'longPress' ? a.ms : 0);
          r = await ladder(a.key, (match) => call(a.kind === 'longPress'
            ? { action: 'longPress', match, ms: a.ms }
            : { action: 'tap', match }, timeout));
          if (!live()) return;
          if (r.via === 'stopped') { if (stop) skip(p, s, a, stop); return; }
        }
        if (r.via === 'failed') { fail(p, s, a, r.code); return; }
        if (r.via === 'coords') {
          // The gate is read again: the ladder may have taken seconds.
          const again = gate(p, targetFor(targetId));
          if (again) { skip(p, s, a, again); return; }
          if (!(await tapByPoint(p, a, live, sameTarget))) { noControl(); return; }
        }
        done(p, s, a, r.via, r.reason);
        return;
      }
      case 'swipe':
        if (!(await replay(p, a, live, sameTarget))) { noControl(); return; }
        done(p, s, a, 'coords', '');
        return;
      case 'wheel':
        if (!p.sendScrollNorm(a.nx, a.ny, a.h, a.v)) { noControl(); return; }
        done(p, s, a, 'coords', '');
        return;
      case 'key':
      case 'text':
        if (!p.send(a.bytes)) { noControl(); return; }
        done(p, s, a, 'socket', '');
        return;
      case 'button': {
        const tgt = targetFor(targetId);
        const os = (tgt && tgt.os) || '';
        const name = mapButton(a.button, os);
        if (!name) {
          const label = BUTTON_LABEL[CANON[a.button]] || a.button;
          record(p, a, 'skipped', { reason: 'noButton' });
          setResult(p, s, { text: `no ${label} on ${os === 'ios' ? 'iOS' : os || 'this device'}`, tone: 'warn', title: `This device has no ${label} button` });
          return;
        }
        const ans = await call({ action: 'button', button: name }, opts.callTimeoutMs);
        if (!live()) return;
        if (!ans) { if (stop) skip(p, s, a, stop); return; }
        if (ans.status !== 200) { fail(p, s, a, ans.code || (ans.status ? String(ans.status) : 'network')); return; }
        done(p, s, a, 'button', '');
        return;
      }
      default:
    }
  }

  function enqueue(src, action) {
    if (!on) return;
    for (const p of siblings(src)) sib(p).q.push({ ...action });
  }

  // ---- capture ------------------------------------------------------------------

  // A hook must never throw into the caller's event handler.
  const guard = (fn) => (...args) => { try { return fn(...args); } catch (e) { return undefined; } };
  // What button answers when there is no source press to wait on.
  const NO_PRESS = { asking() {}, answered() {} };

  const pointer = guard((src, action, nx, ny, t) => {
    if (!on || !src) return;
    const at = t == null ? now() : t;
    if (action === ACTION_DOWN) {
      depth++;
      if (depth === 1) {
        const info = src.info || {};
        const codedW = info.codedWidth;
        const codedH = info.codedHeight;
        const reason = src.id === (focused() && focused().id)
          ? treeValid(entry, { downAt: at, lastInputAt, target: src.targetId, codedW, codedH }, deps.treeIsStale, opts)
          : 'noTree';
        let key = { id: '', label: '' };
        if (!reason) {
          const tree = entry.tree;
          key = sourceKey(tree.nodes, nx * tree.width, ny * tree.height, deps.pickTarget);
        }
        gesture = {
          src, codedW, codedH, void: false, reason, key,
          treeAgeMs: entry && entry.doneAt != null ? at - entry.doneAt : null,
          points: [{ nx, ny, t: at }],
        };
      } else if (gesture) {
        gesture.void = true; // a second finger: pinch and friends are not mirrored
      }
      sourceInput(at);
      return;
    }
    sourceInput(at);
    if (action === ACTION_MOVE) {
      if (gesture && !gesture.void) {
        gesture.points.push({ nx, ny, t: at });
        if (gesture.points.length > opts.maxGesturePoints) gesture.void = true;
      }
      return;
    }
    // UP or CANCEL.
    depth = Math.max(0, depth - 1);
    if (action === ACTION_CANCEL && gesture) gesture.void = true;
    if (depth > 0) return;
    const g = gesture;
    gesture = null;
    if (!g || g.void || action !== ACTION_UP) return;
    g.points.push({ nx, ny, t: at });
    const dur = at - g.points[0].t;
    if (dur > opts.maxGestureMs) return;
    const kind = classify(g.points, g.codedW || 1, g.codedH || 1, opts);
    const p0 = g.points[0];
    const base = { kind, at, treeAgeMs: g.treeAgeMs };
    if (kind === 'swipe') {
      enqueue(g.src, { ...base, points: g.points.map((p) => ({ ...p })) });
    } else {
      const ms = Math.min(opts.maxLongPressMs, Math.max(opts.minLongPressMs, Math.round(dur)));
      const key = g.key;
      // An empty key is no tree to aim with: the ladder has nothing to send.
      const reason = g.reason || (!key.id && !has(key.label) ? 'noMatch' : '');
      enqueue(g.src, { ...base, nx: p0.nx, ny: p0.ny, key, reason, ms: kind === 'longPress' ? ms : 0 });
    }
  });

  const wheel = guard((src, nx, ny, h, v) => {
    if (!on || !src) return;
    sourceInput();
    enqueue(src, { kind: 'wheel', at: now(), nx, ny, h, v });
  });

  // key(src, action, keycode, bytes): bytes is the MSG_KEY the source sent.
  // The nav keycodes go once, by name, on key-up.
  const key = guard((src, action, keycode, bytes) => {
    if (!on || !src) return;
    sourceInput();
    const nav = NAV_KEYCODES[keycode];
    if (nav) {
      if (action === KEY_UP) enqueue(src, { kind: 'button', at: now(), button: nav });
      return;
    }
    enqueue(src, { kind: 'key', at: now(), bytes: copy(bytes) });
  });

  const text = guard((src, bytes) => {
    if (!on || !src) return;
    sourceInput();
    enqueue(src, { kind: 'text', at: now(), bytes: copy(bytes) });
  });

  // button(src, name, pressed) -> {asking, answered}: called at the press, so
  // the button keeps its place among the source's input. pressed, when given,
  // resolves true once the source's own press went through; siblings send
  // nothing before, and nothing at all when it resolves false. The
  // one-call-timeout cutoff runs from the press and is shared by every
  // sibling, so a queue held by an earlier action cannot extend it. The
  // caller calls asking() before a prompt (hubHeld) and answered() after it,
  // so the time the person takes does not count against that cutoff.
  const button = guard((src, name, pressed) => {
    if (!on || !src) return NO_PRESS;
    sourceInput();
    const wait = pressed ? sourcePressed(pressed) : null;
    enqueue(src, { kind: 'button', at: now(), button: name, pressed: wait ? wait.done : undefined });
    return wait ? { asking: wait.asking, answered: wait.answered } : NO_PRESS;
  });

  function copy(bytes) {
    if (bytes instanceof ArrayBuffer) return bytes.slice(0);
    if (ArrayBuffer.isView(bytes)) return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
    return bytes;
  }

  // hover(pane, enter) refetches the source tree as the pointer comes over the
  // focused pane, so a click has a tree read before it. Not while a gesture
  // is under way: that fetch would start after input and never be valid.
  const hover = guard((p, enter) => {
    if (!on || gesture || !p || p !== focused()) return;
    if (enter || now() - lastFetchAt > opts.hoverRefetchMs) fetchTree();
  });

  // shape(pane): the stream changed shape (rotation); the tree is stale.
  const shape = guard((p) => {
    if (on && p && p === focused()) fetchTree();
  });

  // ---- state ----------------------------------------------------------------------

  function clearAll() {
    for (const s of sibs.values()) s.q.clear();
    sibs.clear();
    gesture = null;
    depth = 0;
    newSource();
    if (settleTimer != null) { clearT(settleTimer); settleTimer = null; }
  }

  function setOn(v) {
    v = !!v;
    if (v && list().length < 2) v = false;
    if (v === on) return on;
    on = v;
    const count = list().length;
    if (on) {
      sourceId = focused() ? focused().id : null;
      sourceTarget = focused() ? focused().targetId : null;
      newSource();
      report({ event: 'sync-on', count });
      fetchTree();
    } else {
      clearAll();
      report({ event: 'sync-off', count });
    }
    for (const p of list()) notify(p.id);
    return on;
  }

  // panesChanged: a pane opened, closed, was replaced or took focus.
  function panesChanged() {
    const ps = list();
    if (on && ps.length < 2) { setOn(false); return; }
    if (!on) return;
    for (const [id, s] of sibs) {
      const p = ps.find((x) => x.id === id);
      if (!p || p.targetId !== s.targetId) {
        s.q.clear();
        sibs.delete(id);
      }
    }
    if (checkSource()) fetchTree();
  }

  // stateFor(paneId) -> {state, text, tone, title} for the header, or null
  // when sync is off.
  function stateFor(id) {
    if (!on) return null;
    const f = focused();
    if (f && f.id === id) return { state: 'source', text: 'sync', tone: 'neutral', title: 'Sync input: input here is mirrored to the other panes' };
    const plain = { state: 'synced', text: 'synced', tone: 'neutral', title: 'Sync input: mirrors the focused pane' };
    const s = sibs.get(id);
    const r = s && s.result;
    if (!r) return plain;
    if (r.sticky === 'gate') {
      // Lasts as long as the state does.
      const p = list().find((x) => x.id === id);
      const why = p ? gate(p, targetFor(p.targetId)) : '';
      if (!why) return plain;
      return { state: 'skipped', text: why, tone: 'warn', title: `Not mirrored: ${why}` };
    }
    if (r.sticky === 'queue') {
      if (s.q.length === 0 && !s.q.running) return plain;
      return { state: 'behind', text: r.text, tone: 'warn', title: r.title };
    }
    if (r.sticky === 'fail') return { state: 'failed', text: r.text, tone: 'warn', title: r.title };
    if (now() - r.at > opts.chipMs) return plain;
    return { state: r.tone === 'warn' ? (r.coords ? 'coords' : 'skipped') : 'ok', text: r.text, tone: r.tone, title: r.title };
  }

  return {
    on: () => on,
    setOn,
    pointer,
    wheel,
    key,
    text,
    button,
    hover,
    shape,
    panesChanged,
    stateFor,
    // For tests and the layout check.
    _tree: () => entry,
  };
}
