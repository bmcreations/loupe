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

- **There are no scopes.** The token and every paired session can do
  everything, on every target. A session can be revoked on its own, but
  while it is live it carries the master token's full authority.
- **A link with no token does not grant access.** The GitHub preview action
  (`action/README.md`) posts `https://<server>/?target=<id>` without the
  token, so it opens only in a browser that already holds loupe's cookie.
  Scoped share links don't exist yet.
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
  the WebTransport URL from the master token cookie. Pairing currently
  serves native clients, bearer tokens and peer servers.

Run it over TLS on a network you control. A tailnet works well: the
supervisor issues its certificate with `tailscale cert`. See
[getting-started.md](getting-started.md).

## What leaves the Mac

Nothing, unless you set it up: a flag or report goes to a command, webhook
or T3 thread only when `destinations.json` names one. The one route out to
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

## Pairing and sessions

A paired device holds a session instead of the master token, so one device
can be signed out without re-keying every other. The master token, the
`loupe_token` cookie and `?token=` keep working.

- `POST /api/pairings {"target": [...], "label", "canPair"}` mints a
  one-time code, `XXXX-XXXX-XXXX` from a 32-letter alphabet with no `0 O 1 I`,
  good for 5 minutes. 201 `{"id", "code", "expiresAt"}`. Only the master
  token or a session paired with `canPair` may call it (403 otherwise), and
  the caller decides whether the redeemed session gets `canPair`. The code
  records who minted it as `parent`: a session id, or `master`.
- `GET /api/pairings` lists pending codes without the code itself;
  `DELETE /api/pairings/{id}` withdraws one. Same 403 rule.
- `POST /api/pair {"code", "kind": "browser"|"bearer"|"peer", "label"}` is
  the one write route that takes no credential. `browser` answers 204 and
  sets `loupe_session`; `bearer` and `peer` answer 201
  `{"id", "token", "expiresAt"}` with an `lsn_` token shown once. Dashes,
  spaces and case in the code are ignored. An unknown, expired, spent or
  orphaned code is the same 401. Failures are limited to 5 a minute per
  remote address, 429 past that. A `browser` exchange runs the Origin check.
- `GET /api/auth` answers any caller with `{"method":
  "master"|"session"|"none", "session", "pairing", "canPair"}`. A server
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
code whose minter is no longer a live `canPair` session will not redeem. A
revoke does not yet close a stream that is already open.

**Sessions slide.** One expires 30 days after its last use. Revoked rows stay
7 days so `loupe sessions` can show them, then go.

**`sessions.json`** sits beside `config.json` (by default
`~/Library/Application Support/loupe/`; a spare server with `-config` keeps its
own), mode 0600, and holds hashes of tokens and codes, never the secrets. If it
does not parse, pairing is off until it is fixed and only the master token
works; loupe does not overwrite it.

**From the shell**, with the master token from the token file as `loupe mcp`
reads it:

```sh
loupe pair -label "phone"                 # prints the code and its expiry
loupe pair -link -label "phone"           # also a link and a QR code, for an app not released yet
loupe pair -can-pair -label "desktop"     # the paired device may pair others
loupe pair -bearer -label "mcp on ci"     # mints and redeems; prints only the lsn_ token on stdout
loupe sessions                            # table of sessions
loupe sessions revoke <id>                # one, and its descendants
loupe sessions revoke -all
```

Each takes `-url` (default `https://localhost:18456`) and `-token`.

