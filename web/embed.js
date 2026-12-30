// Embedded view: loupe inside another app's webview (?embed=1), such as the
// VS Code extension or a T3 Code tab.
//
// Only isEmbed is built so far. app.js does not import this module yet, and
// every other function throws, so nothing can mistake a stub for an answer.
// The signatures are what the host side and the tests are written against:
// testdata/embed/messages.json holds the bridge's cases, and
// testdata/embed/follow-cases.json the follow ones.
//
// The helpers are pure; mount() owns the window. An embedded view never sizes
// its window, never posts to an origin that has not said hello, and never puts
// a token, code or cookie in a message.

const PARAM = 'embed';

function notBuilt(name) {
  throw new Error(`embed.js: ${name} is not implemented`);
}

// isEmbed reports whether a query string asks for the embedded view.
// index.html's prepaint keeps the same rule by hand.
export function isEmbed(search) {
  return new URLSearchParams(search || '').has(PARAM);
}

// parseFollowMode returns 'active' or 'session:<id>' when value is one of
// those, and null for anything else.
export function parseFollowMode(value) { return notBuilt('parseFollowMode', value); }

// parseHostMessage returns a loupe.hello or loupe.follow with only the fields
// the bridge defines, and null for any other type, version or shape.
export function parseHostMessage(data) { return notBuilt('parseHostMessage', data); }

// acceptsHostEvent reports whether a message event may be acted on.
// ctx is {parent, self, hostOrigin}: hostOrigin is null until a hello has been
// taken. Only the parent window may speak; before a hello only a hello counts,
// and after it only the origin that sent the hello. With no parent (parent is
// self, a top-level tab) nothing is accepted.
export function acceptsHostEvent(event, ctx) { return notBuilt('acceptsHostEvent', event, ctx); }

// viewMessage builds a loupe.ready, loupe.state, loupe.openSource or
// loupe.flagRaised from fields, dropping any field the bridge does not define.
export function viewMessage(type, fields) { return notBuilt('viewMessage', type, fields); }

// parseSource turns a node's source, 'MessageList.kt:661', into {file, line}.
// It is null without a line, and for an absolute path or one with '..'.
export function parseSource(source) { return notBuilt('parseSource', source); }

// followStart is the state followStep begins from, for a mode.
export function followStart(mode) { return notBuilt('followStart', mode); }

// followStep takes one event at a time in milliseconds and returns
// {state, action}. The state is followStep's own; callers only pass it back.
//
// Events, one key each:
//   {answer: FollowResponse, running}  running: the shown target is still up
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
// A new claim on the shown target ends the hold.
// A waiting target gets its {switch} from the first answer that says it is
// ready, and only one.
// No second switch is returned until the first one's {switched}.
export function followStep(state, now, event) { return notBuilt('followStep', state, now, event); }

// mount runs the bridge and following for win's page. deps is what app.js
// already has:
//   getJSON(path)         an authenticated GET
//   currentTarget()       the shown target's id, or null
//   switchTarget(id)      resolves once the one transport is on the new target
//   capabilities()        the server's list, for loupe.ready
// It returns {active, picked(id), resume(), flagRaised(flagId, target),
// openSource(node), stop()}, which app.js calls and does nothing outside an
// embedded view.
export function mount(win, deps) {
  const idle = () => {};
  return { active: false, picked: idle, resume: idle, flagRaised: idle, openSource: idle, stop: idle };
}
