# Security

Reaching loupe's port is enough to drive every device it serves: tap, type,
install an APK, read the clipboard. Everything here follows from that. This page
says what the token and sessions guarantee and what they don't, then documents
pairing. Auth in [architecture.md](architecture.md) shows where they sit in
the server.

## What protects a server

- **Every request needs a credential.** That is the shared token, or a
  paired session. The token is read from `-token`, then `LOUPE_TOKEN`, then
  `~/Library/Caches/loupe/token`, and generated into that file on first run.
  `-no-auth` turns this off and says so at startup. Use it only on a
  loopback address.
- **Plain HTTP is loopback only.** Without `-tls-cert` and `-tls-key` the
  server refuses any `-addr` that is not `127.0.0.1`, `::1` or `localhost`,
  because the token, the cookie, the stream and clipboard text would cross
  the network readable. `-insecure-http` overrides that and prints a warning.
- **The cookie is `SameSite=Strict`**, and a request that authenticates by
  cookie alone must also pass an Origin check. That stops a page on another
  port of the same host from driving a device through the viewer's cookie.
  When a TLS-terminating reverse proxy runs on loopback (`127.0.0.1` or `::1`,
  such as `cloudflared`, `tailscale serve`, Caddy or nginx) and forwards
  `X-Forwarded-Proto: https`, loupe treats the request as HTTPS for both the
  `Secure` cookie flag and the Origin check. `X-Forwarded-Proto` from any
  non-loopback peer is ignored.
- **An embedded view has a weaker cookie and stricter checks.** A view inside
  another app's webview needs a `SameSite=None` cookie, which any site's
  request can carry. loupe accepts it only when the browser says the request
  came from loupe's own page, or is a plain navigation to a viewer page. See
  [Embedded views](#embedded-views).
- **The token stays out of logs and history.** A `?token=` link redirects to
  strip it, every response sends `Referrer-Policy: no-referrer`, and traces
  redact `token=`, `code=` and `ticket=`. Under launchd the startup banner
  leaves the token and its QR code out of `loupe-run.log`. The run log and the
  trace are created owner-only.
- **Device shell input is checked.** Anything that reaches a device shell
  goes through a pattern check and `shellQuote`.
- **Agents and people do not fight over a device.** A person's input holds
  a target against agents, and a person can mark a device hands off. See
  Claims and the human hold in [agent-api.md](agent-api.md).

## What it does not do

- **Ordinary pairing grants access to all devices.** The master token and ordinary paired
  sessions have access to every target. Some [hardware sharing](agent-api.md#get-apihardwaretargetid-and-post-apihardwaretargetid)
  actions also require a paired bearer session that is not marked as an
  agent's, including physical iPhone biometric tests, checkout confirmations
  and background alerts. That keeps agents from using them by accident. It is
  not a boundary against the master token, which can mint and redeem such a
  pairing. None of these actions can answer a system Face ID, Touch ID or
  fingerprint prompt on a physical device.
  Use a [scoped token](#scoped-agent-and-peer-tokens) for an agent or hub
  that needs only some devices. A [share](#sharing-one-device) still gives
  view or control of one device.
- **A link with no token does not grant access.** The GitHub preview action
  (`action/README.md`) posts `https://<server>/?target=<id>` without the
  token, so it opens only in a browser that already holds loupe's cookie.
  A share link is different: it carries a one-use code, not the token.
- **Extensions see no credentials.** loupe checks the token and then
  proxies `/api/ext/{name}/...` to the extension without the
  `Authorization` header, the `Cookie` header or `?token=`, so the
  extension must listen on loopback and treat every request as coming from
  a token holder.
- **An extension's page is not isolated from loupe.** The web client opens
  an extension's page in a frame on loupe's origin, so the viewer's loupe
  cookie rides on every request the page makes there. The page's script can
  call any `/api` route as the viewer and read the `loupe_token` cookie,
  which isn't HttpOnly. Registering already requires the token, so this
  gives the page the reach the extension's process already has, and an XSS
  bug in an extension's page is an XSS bug in loupe. See Security model in
  [extensions.md](extensions.md).
- **A launch extension chooses what an app loads.** A launch with `with`
  loads the files an extension names into a simulator app, into a
  development-signed app on a physical iPhone, or into a debuggable Android
  app as a JVMTI agent. On a phone loupe signs each library with this Mac's
  identity for the app's team, so dyld loads it. Registering takes only the
  token, so a token holder can load any file on the Mac that way, which the
  token already allows by installing a build. loupe checks the extension's
  answer; it does not vet the code. On a simulator and on Android loupe
  picks the device paths itself. On a phone the extension picks them: each
  file's `dst` may name any path in the app's data container except loupe's
  camera files, and the copy replaces what is there, app data included. Its
  `marker` is a path in the container too, which loupe empties before the
  launch.
  Files a launch copied stay in the container, where `GET /api/app-file` can
  read them back. See Launch-time injection in [extensions.md](extensions.md).
- **`/api/app-file` takes no claim.** A token holder can read and overwrite
  any file devicectl reaches in a phone app's data container, except
  loupe's camera files, even while another agent holds the phone. It doesn't
  drive the screen, so it isn't held to the claim rules; see
  [agent-api.md](agent-api.md).
- **A token holder can read a debuggable Android app's data.**
  `GET /api/files` (MCP `pull` and `list_files`) reads and lists anything in
  the data folder of an app built debuggable, through `run-as`: databases,
  shared preferences and tokens a signed-in test account left there. A
  release build's data answers 403, and a read through `run-as` that
  resolves outside the app's own data folder answers 403 too. Unlike
  `/api/app-file`, it is refused on a target marked hands off or claimed
  by another agent. The folder check keeps a request from reaching outside,
  and a pull holds it against the app too. A file is opened once and the
  opened file's path checked, so a symlink swapped in after the check reads
  nothing. A folder pull does the same for every entry: each file is opened
  once and read only if the kernel's name for that open file is inside the
  folder, and each subfolder is entered first and then checked by the
  kernel's name for the shell's working folder. An entry swapped, moved or
  deleted during the pull is left out, and counted in the trace's
  `skipped` unless it was gone before the walker reached it. A process running as the app can still stall a pull by
  swapping a file for a FIFO as it is opened, until the pull times out
  after 10 minutes; a single-file read stalls the same way. A folder
  outside app data is still pulled with `tar`, which checks each entry and
  then opens it by name. That crosses no boundary: the shell user it runs
  as can name any of those files itself. A listing checks the folder it
  enters with `pwd -P`, not by the kernel's name, so a process running as
  the app that swaps the folder twice at the right moments can have
  another folder's names and sizes listed. A listing holds no secret: the
  shell keeps names with a newline in them away from `stat`, so each line
  `stat` prints is one entry and a name cannot add a line. The app can still change its folder
  while the listing runs. The shell reads the folder's names once and
  gives `stat` only names it found there, so an entry created after that
  is usually left out, and one removed before the shell's count is left
  out too. An entry removed after the count usually leaves `stat` with
  fewer lines than the count and fails the check; the listing runs once
  more and answers 502 if that fails as well. Two timings get past the
  check: a name removed before the count but still in `stat`'s arguments
  can be printed while a counted entry is removed, and a file created
  with the literal name of a glob that matched nothing, in the moment
  before the shell checks that the name exists, is listed. What a
  listing promises is that no name can add or alter an entry, whether it
  forges a marker line or holds a newline. It is not a snapshot: a folder
  the app changes while it is listed can show or omit entries. Something running as the app that
  tampers with the `run-as` shell itself, through ptrace or
  `/proc/<pid>/mem`, is not defended against.
- **A paired browser cannot open `/wt` yet.** The web client still builds
  the WebTransport URL from the master token cookie, so a browser signed in
  by a code streams over WebSocket.

Run it over TLS on a network you control. A tailnet works well: the
supervisor issues its certificate with `tailscale cert`. See
[getting-started.md](getting-started.md).

## What leaves the Mac

Nothing, unless you set it up: a flag or report goes to a command, webhook
or T3 thread only when `destinations.json` names one. While `loupe share`
runs, the shared device's screen and input go through Cloudflare's quick
tunnel ([Sharing one device](#sharing-one-device)). The one route out to
loupe's maintainer is the feedback relay. It is on when you installed loupe
yourself and off when an app bundles it (`LOUPE_INSTALL_SOURCE`), and
`LOUPE_FEEDBACK=0` or the `feedbackRelay` setting turns it off
([agent-api.md](agent-api.md#post-apifeedback-get-apifeedback)). A
`feedbackRelay: false` saved by an earlier loupe keeps it off. With it on, an agent's
`submit_feedback` report goes to `loupe-feedback-relay.brandon-92b.workers.dev`
as its title, problem, repro, proposed fix, tool and loupe's version. The target,
screenshots, the agent's session and local paths stay on the Mac, but the
report's text is the agent's, and it can name anything the agent saw. The
relay files it as a public issue on `bmcreations/loupe`, so anyone can read it.

With [Handset background alerts](ios.md#confirm-a-simulator-request-from-handset)
enabled, the Mac paired with Handset sends the Live Activity token and
whether a test request is pending to Apple’s push service. If another Mac
hosts the device, that Mac receives the shared inputs and reports pending
state to the paired Mac. The Live Activity token stays off the peer.

## Pairing and sessions

A paired device holds a session instead of the master token, so one device
can be signed out without re-keying every other. The master token, the
`loupe_token` cookie and `?token=` keep working.

- `POST /api/pairings {"target": [...], "label", "canPair", "embedOnly",
  "ttlSeconds"}` mints a
  one-time code, `XXXX-XXXX-XXXX` from a 32-letter alphabet with no `0 O 1 I`,
  good for `ttlSeconds` (1 to 300, 400 outside that; 300 when absent). An
  `embedOnly` code redeems only as kind `embed`, and can't also be `canPair`
  or `agent` (400). Check `GET /api/version` for the `embedOnlyCodes`
  capability before sending either field: a loupe that predates them ignores
  both and mints an ordinary code. 201 `{"id", "code", "expiresAt"}`. Only the master
  token or a session paired with `canPair` may call it (403 otherwise), and
  the caller decides whether the redeemed session gets `canPair`. The code
  records who minted it as `parent`: a session id, or `master`.
- `GET /api/pairings` lists pending codes without the code itself;
  `DELETE /api/pairings/{id}` withdraws one. Same 403 rule.
- `POST /api/pair {"code", "kind": "browser"|"embed"|"bearer"|"peer", "label",
  "keepSession"}` is the one write route that takes no credential. `browser`
  answers 204 and sets `loupe_session`; `embed` answers 204 and sets
  `loupe_embed`. With `keepSession`, a caller that
  already has more than a share's session gets the 204 with no cookie, whatever
  the code, and the code isn't spent. An embed's session doesn't count toward
  that for a `browser` exchange. `bearer` and `peer` answer 201
  `{"id", "token", "expiresAt"}` with an `lsn_` token shown once. Dashes,
  spaces and case in the code are ignored. An unknown, expired, spent or
  orphaned code, or an `embedOnly` one redeemed as another kind, is otherwise
  the same 401. Failures are limited to 5 a minute per
  remote address, 429 past that. A `browser` or `embed` exchange runs the Origin check.
- `GET /pair?target=<id>#code=<code>` is a page that redeems a `browser`
  code and opens loupe on the targets, if any. It takes no credential and
  holds nothing secret. The code stays in the fragment, which browsers don't
  send, and the page clears it. It redeems with `keepSession`: a browser that
  is already signed in with more than a share's session keeps that session and
  the code isn't spent, so a link can't move it onto someone else's. A browser
  holding a live share's session is refused, since that session redeems only
  its own share's codes. `loupe setup` opens this page.
- `GET /api/auth` answers any caller with `{"method":
  "master"|"session"|"none", "session", "pairing", "canPair"}`, plus
  `"scope": {"target", "perm", "notAfter", "share"}` when the caller's
  session belongs to a share. Scoped pairings use `targets` and `prefixes`
  in place of `target` and can include `noInstall`. A server
  older than this answers 404, which is how a client tells them apart.
  `pairing` is false when `sessions.json` could not be read at startup;
  every pairing route then answers 404 and only the master token works.
- `GET /api/sessions` lists sessions without their hashes: every session for
  the master token, and for a session only itself and the sessions it
  paired. The caller's own row has `"current": true`. `DELETE /api/sessions/{id}` revokes one;
  `DELETE /api/sessions?others=1` revokes every session with the master
  token, and with a session only the ones it paired. A session may revoke
  only itself and the sessions it paired, down the line, and gets 403 for
  any other, so a stolen phone session cannot sign out every other device.
  Both answer `{"revoked": [ids]}`.

**Revoking cascades.** A revoke also revokes every session paired through a
code the revoked one minted, and so on down, and drops its pending codes. A
code whose minter is no longer a live `canPair` session will not redeem. For
an ordinary or embed session, a revoke ends HTTP access at once but does not
yet close a stream that is already open. For a share and its sessions it does ([Sharing one
device](#sharing-one-device)).

**Ordinary sessions slide.** One expires 30 days after its last use. Revoked rows stay
7 days so `loupe sessions` can show them, then go.

**`sessions.json`** sits beside `config.json` (by default
`~/Library/Application Support/loupe/`; a spare server with `-config` keeps its
own), mode 0600, and holds hashes of tokens and codes, never the secrets. If it
does not parse, pairing is off until it is fixed and only the master token
works; loupe does not overwrite it.

### Scoped agent and peer tokens

Use [loupe pair](cli.md#pair-an-agent-or-a-peer) to restrict an agent or a
peer hub to named local devices. A prefix includes future matches, so use
an exact ID to keep new devices out. Mint a separate token for each agent.
Two callers with the same token share a claim and can both drive the device.

`view` reads the screen. `control` adds screen input and claims. `develop`
adds boot, shutdown without saving, settings, recordings, logs and app
installation and removal. Set `noInstall` to withhold installation and
removal. Even `develop` cannot call launch or terminate, including launch
after install. A tap can still open an app or change data on screen.

A `develop` token can list, download, stop and delete recordings for any
device in its scope. This includes recordings other sessions made before
you minted the token.

**Handset sensors need an unscoped peer.** A scoped peer gets 403 on
`/api/hardware/relay`. Pairing a scoped peer leaves existing peers unchanged.

The deadline runs from minting, even with continuous use. Expiry or
revocation ends streams and releases claims. Codes and tokens are stored
as hashes in `scopes.json` (0600) beside `sessions.json`. An older binary
ignores that file and refuses the token. See the [API contract](agent-api.md#scoped-pairing)
for selectors, deadlines and the pairing exchange.

### Embedded views

An editor or agent app can show loupe in a webview. It mints an `embedOnly`
code and opens `/pair?embed=1&follow=<mode>&target=<id>#code=<code>`. That
page redeems the code as kind `embed`, clears the fragment and goes to
`/?embed=1&follow=<mode>&target=<id>`. `follow` and `target` are optional, and
only the first target is kept. The master token never enters the webview.

The session has kind `embed` and keeps the label its code was minted with, so
`loupe sessions` shows who opened it. It can reach every target, like any
paired session, but can't pair others. Its token works only in the
`loupe_embed` cookie, not as a Bearer token or as `loupe_session`.

That cookie is `Secure; HttpOnly; SameSite=None; Partitioned`. Partitioning
isn't enough to keep pages apart, because webviews in one editor share a
partition. So the cookie counts only when all of these hold:

- An `Origin` header, if there is one, names loupe. Another origin gets 403.
- The browser sent `Sec-Fetch-Site`, `-Mode` and `-Dest`. Without them the
  request gets 401.
- `Sec-Fetch-Site` is `same-origin`, or the request is a `GET` navigation of a
  window or iframe to a viewer page. `/api/` is not a viewer page: another
  site's iframe pointed at it gets 401, and so does a typed address. An iframe
  that loupe's own page points at it is `same-origin`, so it is allowed.

A `/ws` upgrade is the one exception, because editor webviews send no
`Sec-Fetch-*` headers on it. It must carry an `Origin` that names loupe and be
a complete WebSocket handshake: `GET`, `Upgrade`, `Connection`, version 13 and
a valid key. Anything less gets 401 before loupe opens the device, which could
boot it. `/wt` never accepts the cookie, so an
embedded view streams over WebSocket.

Only some pages can be framed, through `frame-ancestors`:

| Page | Who may frame it |
|---|---|
| `/?embed=1`, `/pair?embed=1` | loupe, and the `embedAncestors` setting |
| other viewer pages | loupe |
| `/pair` | nobody |

`embedAncestors` is a JSON array of schemes and full origins, by default
`["vscode-webview:", "vscode-file:"]`. The `-embed-ancestors` flag takes the
same entries separated by commas. `*` and bare `https:` are refused, because
they would let any website frame a signed-in view. A settings update with a
refused entry gets 400, and loupe exits at startup when the list it would use,
from the flag or the file, has one. If the settings file can't be read, or
`embedAncestors` in it isn't an array of strings, loupe starts with default
settings but lets only its own pages frame a view, unless the flag is given.

An embedded view needs HTTPS or a localhost address. Over plain HTTP to a LAN
address, browsers don't store a `Secure` cookie or send `Sec-Fetch-*`.

The view and its host talk over `postMessage`. The host is the parent window
that sends the first `loupe.hello`. The view pins that origin, posts only to
it, and refuses an opaque origin. A later `loupe.hello` from the same window
and origin replaces the nonce. Every command, `loupe.follow` included, must
come from that window and origin with `v: 1` and the current nonce. The nonce
ties a message to a hello. It doesn't authenticate the host: the parent
chooses it.

A host can drive parts of the view with no press inside it:

- `loupe.action` runs one of `flag`, `inspect`, `capture`, `home`, `rotate`,
  `keyboard` or `takeover`. `home` and `rotate` change the device, and
  `takeover` takes the human hold, which pauses the agent.
- `loupe.selectTarget` switches to a listed target and pauses following.
  `null` resumes it. Picking a target that boots on open (`bootsOnOpen`) may
  boot it.
- `loupe.theme` sets six colors: `bg`, `surface`, `border`, `fg`, `muted` and
  `accent`. Each must be a literal hex, `rgb`, `rgba`, `hsl`, `hsla` or `oklch`
  value, so a theme can't pass `url()` or `var()` into the page's styles.

A hello with `hostActions: true` hides Flag, Inspect and Capture in the
view's dock, because the host provides those controls. It changes who shows
the buttons, not what the host may do.

It also receives data from the view:

- **Screen pixels.** Every capture, from the view's own button or from the
  host's `capture` action, sends `loupe.captured` with a PNG of the full device
  canvas, its size and the target. Nothing is masked, so it can hold passwords
  shown in clear, messages, notifications or anything else on screen. A host
  can ask for one at any time.
- **The target list.** `loupe.state` carries each target's ID and name, its
  platform and state when known, and the name of an agent claiming it. It also
  says whether a person holds the shown device and whether inspect or flag is
  active.
- **Flags, if the host asks.** This adds to protocol `v: 1`, and `loupe.ready`
  advertises `hostFlag`. Direct delivery needs a verified `loupe.hello` with
  `hostFlag` set to the boolean `true`, followed by a verified `loupe.action`
  with `action` set to `flag`. After that Flag drag, the view skips its sheet
  and sends `loupe.flagCaptured` with `v`, `nonce`, `target`, `targetName`,
  `dataUrl`, `width`, `height`, `box` and a `nodes` array. `dataUrl` is an
  annotated PNG of the full screen, and `box` is `{x, y, w, h}` in pixels.
  `nodes` holds up to 12 UI nodes that intersect the box, each with any of
  `text`, `id`, `desc` and `source`. The view reads plain `/api/ui`, which
  doesn't request the extra source lookup, so `source` can be absent. `nodes`
  is empty if the UI tree isn't available within 1.5 seconds, or if the tree
  and PNG orientations differ, such as a landscape simulator with a portrait
  framebuffer. If the frame capture fails, the view shows an error. The PNG and
  nodes can hold sensitive device data, including content outside the box. Flag
  started from the view or its keyboard shortcut still opens the sheet.

So treat every `embedAncestors` entry as trusted with the device screens. The
default allows any `vscode-webview:` page, and webviews in one editor share the
cookie's partition. Another webview there that knows loupe's address could
frame the view while an embed session is live, send the first hello and ask for
captures. If that is too wide for your editor, narrow `embedAncestors`.

The view can also send words from the screen. A host whose hello says
`likelySource` gets a **Find likely source** button in the inspector, and
pressing it sends the node's identifier, text, description and nearest
ancestor's identifier to the host. The search sends nothing before the press.
A node's value is never sent. A password node, a node that takes typing and
every node inside either send no text or description, only identifiers. A node
takes typing if it is an `EditText`, `AutoCompleteTextView`,
`SearchAutoComplete`, `TextField`, `TextArea`, `SearchField` or `ComboBox`,
and on iOS a `TextView`. Text is also left out of a node whose text is its
value. An input that reports some other class, with no password flag or
matching value, sends its text, and so can the nodes inside it. A field over
512 characters or holding a control character is dropped. A node with no
identifier of its own, text or description left has no button. The VS Code
extension gives the four to `loupe likely-source` on stdin and does not log
them.

Codes waiting to be redeemed are saved in `sessions.json` under `embedCodes`,
apart from ordinary ones. An older loupe started on the same file doesn't see
them, so it can't redeem one as a full browser session.

### The VS Code extension

The extension is the host of an embedded view. It provides the device picker
and passes the editor's theme colors to the view. A capture reaches the
extension, which opens a save dialog and writes the PNG only to a local file
you choose.

It reads the token from
`LOUPE_TOKEN` or the `loupe.tokenFile` setting and sends it as a Bearer token to
one server: the one `loupe.url` names, or else the one that answers
`/healthz` on port 18456 of this machine. It checks `/healthz` without the token,
never follows a redirect, and accepts plain HTTP only for `localhost`,
`127.0.0.1` and `[::1]`. `loupe.url` and `loupe.tokenFile` are machine settings,
so a workspace's `.vscode/settings.json` can't change them. **Start Loupe** runs
`loupe start` for a local address only.

With no `loupe.url`, whatever local process answers `/healthz` on that port as
Loupe does is sent the token.

A likely-source search runs `loupe likely-source` on this machine in each local
workspace folder, which needs no server and no token. **Loupe: Copy flag for
agent** is separate: the limits above on what a likely-source search is sent
don't apply to it. It puts a flag's note, region, UI nodes (class, identifier,
text, description and bounds) and screenshot link on the clipboard. The node
text and descriptions come from the device's screen and may be sensitive, so
don't assume any of it is masked, and read it before you paste it somewhere
else. The screenshot link needs Loupe authentication.

### Pairing from the shell

With the master token from the token file as `loupe mcp`
reads it:

```sh
loupe pair -label "phone"                 # prints the code and its expiry
loupe pair -link -label "phone"           # also a link and a QR code, for an app not released yet
loupe pair -can-pair -label "desktop"     # the paired device may pair others
loupe pair -bearer -label "mcp on ci"     # mints and redeems for an agent; prints only the lsn_ token on stdout
loupe sessions                            # table of sessions
# To revoke one session and its descendants, set SESSION_ID from the table.
loupe sessions revoke "${SESSION_ID:?Set SESSION_ID first}"
# To revoke every session instead, run: loupe sessions revoke -all
```

Each takes `-url` (default `https://localhost:18456`) and `-token`. The
`loupe sessions` table has a SCOPE column (`all`, or `<perm> <target>` for a
share's rows), and scoped rows show `ends <date time>` in the state column.

## Sharing one device

`loupe share` lets someone outside your network use one device from a
browser, and optionally gives an agent access to the same device, without
giving either the master token. See [cli.md](cli.md#share-one-device) for
the commands and [mcp.md](mcp.md#scoped-tokens-and-the-share-tool) for the
agent side. This section is what the feature does and does not guarantee.

**What a share is.** Starting one creates a share row (`shr_…` id) with a
single target, a permission (`control` by default, or `view` with
`-view-only`) and a deadline (1 hour by default, 24 hours at most). Under it
sit a one-use browser code and, unless `-no-agent`, a bearer agent token
(`lsn_…`). The browser code and the agent token are shown once; loupe stores
only hashes. Both are scoped to the share's target and permission, and the
agent token is limited the same way as the browser session. A
view-only share is view-only for both.

**How the public link works.** `loupe share` starts `cloudflared` as a
Cloudflare quick tunnel to a small listener in the `loupe share` process,
not to loupe's own port. The link is `<public url>/share#code=<code>`. The
page reads the code from the fragment, clears it, redeems it at
`/api/pair` for a browser session whose cookie ends at the share's
deadline, then opens the device. A code works once, so a second visitor, or
the same one after the session is lost, gets "already used or has ended".
Redeeming needs the share to be live.

**What a scoped session can do.**

- Reach only its own target. A request that names another target gets 403,
  and one with no target is filled in with the share's.
- With `view`: list its target, read the UI tree and screenshots, and watch
  the stream (over `/ws`).
- With `control`: also send input, sequences and `control/release`, and
  claim and release the target. The input actions `launch`, `terminate`,
  `openURL`, `reclaim` and `answer` are refused; `start` and `force` are ignored.
  The claim is held under the share's id.
- Nothing else. Installs, files, settings, recording, extensions, logcat,
  clipboard, pairing, session listing and `/api/shares` itself answer 403
  `outside this share's scope`. The viewer stream withholds clipboard,
  event and overlay messages.
- Flags are not polled for a scoped agent.

**What the web client shows.** A share page reads `/api/auth` before it
starts anything (three tries, each cut off after 5 seconds) and trusts only
a positive answer.

- A scoped answer makes a guest page: the one device, no device picker,
  server switching or extensions, and a badge saying who shared it and when
  it ends. A `view` share has no input.
- No answer, or a scope the page can't parse, makes the locked page: "Can't
  reach the server" with a single Try again button, which reloads. The
  owner's controls, the server switcher and startup telemetry stay off
  until the page knows whose it is.
- A share that ended while the page was open, or was ended before a reload,
  shows the ended screen and sends nothing.
- On the owner's own page, a pill reads "Shared until HH:MM" with Stop.
  Stop asks for confirmation, then revokes every live share of the focused
  device.

**Revoking and ending.** `Ctrl-C` in the `loupe share` window,
`loupe share stop [id]`, the owner's "Stop" in the web client and
`DELETE /api/shares/{id}` all revoke the share and every session under it.
The deadline does the same. Streams open at that moment get the ended
reason `shareEnded` and close; the web client then shows an ended screen and
does not reconnect. Requests of the share that are still running, such as
waits for a claim and sequences, are cancelled, and its claims are
released; a release the claims lock refuses is retried. A server that was
down at the deadline releases them at its next start. A stream on a target
that is not running is refused: a share never boots a device.

**Held and unheld shares.** `loupe share` and the MCP `share` tool always
create the share with `hold: true`: the server keeps the creating request
open on a dedicated local connection and ties the share to it. When that
connection ends for any reason, the server revokes the share the way
`DELETE /api/shares/{id}` does, signing out its sessions and ending its
streams, requests and claims. The reasons include `Ctrl-C`, the owner
process dying (`kill -9` too), the server shutting down, and a failed write.
So the link, code and agent token stop working when the command does, even if
the revoke request in teardown stalls. A server restart cannot carry the
connection over: at startup the server revokes every held share, and the
only way back is to share again. If the server cannot save that revoke, the
sessions are signed out anyway and the next start revokes the record on
disk. A guest whose own connection drops can reconnect with the session it
already redeemed, until the share ends.

A share made by calling `POST /api/shares` without `hold` is a different
record. Nothing ties it to a connection, so it ends at its deadline or on a
revoke, and it survives a restart. Shares persist in `shares.json` next to
`sessions.json`; an older binary that reads `sessions.json` alone ignores
them rather than loading them unscoped.

If `loupe share` cannot reach the server to revoke, it still leaves the
public streams open for at most 1.5 seconds (a limit, not a delivery
guarantee), then shuts the listener and the tunnel, so the link stops
working from outside. The server revokes the held share when it sees the
owner connection end. If loupe could not confirm that, it prints the
recovery: `loupe sessions revoke <shr_id>` or `loupe share stop <shr_id>`
(both are checked in `TestShareCLILifecycle/revoke` and
`TestShareStopEndsTheRunningShare`). `loupe sessions` shows whether a share
is still live.

**What the tunnel listener does.** It answers only an exact list of routes
(the ones above, the viewer's static files and `/share`) and returns 404
for everything else, including `/wt`. It drops the master token from
anything it forwards (`?token=`, the `loupe_token` cookie, any
`Authorization` that is not an `lsn_` token), overwrites forwarding and
client-address headers, and tells loupe which share the request belongs to,
so the server accepts only that share's sessions on it. The master token
over the tunnel is 401. Per visitor address it allows 600 requests a minute,
10 pair attempts a minute and 8 open streams at once, and it caps request
bodies at 4 MiB. These are guards against accidents and casual abuse, not
measured capacity.

**Limits.**

- **The link is a bearer secret.** Whoever opens it first controls the
  device until the deadline, a revoke or the end of the command that holds
  the share. loupe does not ask who they are.
  Send it over a channel you trust, and use `-view-only` when control isn't
  needed.
- **The tunnel is a third party.** Traffic, including the device video,
  passes through Cloudflare's quick-tunnel service, which has no
  availability guarantee. A quick tunnel's public URL changes each run.
  `cloudflared` has to be installed.
- **The `loupe share` process must stay up.** If it exits, the tunnel closes
  and the share is revoked, and a hard kill (`kill -9`) does not change that:
  the server revokes the held share when the owner connection drops. The
  hazard that remains is `cloudflared`. It runs in its own process group and
  loupe sets no parent-death signal, so a hard kill can leave it running,
  with the public URL still pointing at the old listener's port, though the
  share's access has ended. That port is free once the process is gone, so
  another local process that takes it would be reachable through the old URL
  until `cloudflared` is stopped. Check the process list after a hard kill.
- **Only this Mac's targets.** A peer's target cannot be shared. `loupe
  share` refuses a server URL that is not loopback.
- **A shared device is a real device.** A person with `control` can open
  anything the device shows: other apps, notifications, saved logins. loupe
  scopes the API, not the screen.
- **WebSocket only.** The tunnel listener does not carry `/wt`, and a share
  page streams over `/ws`.

