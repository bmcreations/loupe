'use strict';
// Loupe's view in VS Code and its forks. Only the interface exists so far:
// package.json names the views and settings, and nothing is registered for
// them, so do not package this.
//
// The view is a webview holding an iframe of loupe's own page. The server's
// token stays in this process: the webview gets a one-use sign-in link, and no
// message to or from it carries a token, code or cookie.

// The view ids package.json contributes. One provider serves both; the second
// is for hosts with no secondary sidebar container (VS Code before 1.106).
const VIEW_IDS = Object.freeze(['loupe.device', 'loupe.deviceSidebar']);

// What the view can be showing.
const STATES = Object.freeze(['noBinary', 'stopped', 'starting', 'outdated', 'ready', 'error']);

function notBuilt(name) {
  throw new Error(`loupe extension: ${name} is not implemented`);
}

// parseViewMessage returns a view's message with only the fields the bridge
// defines, and null for any other type or shape. Cases: `viewToHost` in
// testdata/embed/messages.json.
function parseViewMessage(data) { return notBuilt('parseViewMessage', data); }

// acceptsViewEvent reports whether a message event came from the iframe itself
// at loupe's origin. Cases: `hostAccepts`. It also runs inside the webview's
// script, so it must stay self-contained.
function acceptsViewEvent(event, frameWindow, loupeOrigin) {
  return notBuilt('acceptsViewEvent', event, frameWindow, loupeOrigin);
}

function activate() {}
function deactivate() {}

module.exports = { VIEW_IDS, STATES, parseViewMessage, acceptsViewEvent, activate, deactivate };
