# Writing a loupe extension

To use an extension rather than write one, run `loupe ext add <name>`, and
loupe fetches, builds and runs it. [Managed extensions](#managed-extensions)
has what loupe does with it from then on, and
[getting-started.md](getting-started.md#6-add-liveswap) walks through adding
liveswap. For React Native console logs and Expo Router files, see
[Metro (React Native) logs](#metro-react-native-logs).

**Version 0.** This contract may still change, and isn't stable yet.

An extension is a separate program that works with devices through loupe's
HTTP API. It never imports loupe's code and never talks to a device directly.
An extension can do either or both of these:

- **Call loupe** like any other client, using `/api/screenshot`, `/api/ui`,
  `/api/input`, `/api/overlays` and the rest of [agent-api.md](agent-api.md).
- **Serve its own data to clients through loupe.** It registers with loupe,
  and loupe passes `/api/ext/{name}/...` through to it. A client such as the
  web client or Handset then reads the extension's data with loupe's token
  alone, and never needs to know the extension's port or its token.
- **Serve a page people open from the web client.** An extension that
  registers a `page` gets a row in the web client's device picker. See
  [Pages](#pages).
- **Load code into an app as loupe launches it.** An extension that
  registers with `launch` can be named in a launch, and tells loupe what to
  load. See [Launch-time injection](#launch-time-injection).

## Calling loupe

Send loupe's token as `Authorization: Bearer <token>` on every request.
The extensions here read the token from `-token`, then `LOUPE_TOKEN`, then
`~/Library/Caches/loupe/token`, and take loupe's address from `-loupe`
(default `https://localhost:18456`). Loupe's certificate is often
self-signed, so the extensions here skip certificate checks for that one
connection.

When an extension drives a device for an agent, it should forward the
agent's `X-Loupe-Agent` and `X-Loupe-Session` headers unchanged. Loupe
checks the device claim against them, so the claim stays with the agent
that made it. An extension does not hold claims of its own. The claim
rules are in [agent-api.md](agent-api.md).

An action that reaches the app without going through loupe, such as a reload
sent to Metro, skips those checks. Before each one, make two calls, both with
the agent's two headers and without `X-Loupe-Viewer`:

1. `POST /api/claims?target=<id>`. Go on only when it answers 200.
2. `POST /api/arbitrate?target=<id>`. Act only when it answers 200 with
   `"allowed": true` and a `"target"` equal to the id you sent.

Pass a 409 from either back to the agent. Treat anything else, a timeout or a
404 from an older loupe included, as a refusal
([agent-api.md](agent-api.md#arbitration-for-extensions)).

`<id>` is the target's `id` from `GET /api/targets`, such as `avd:<name>`,
`sim:<udid>` or `mini/<id>`. Do not send a running emulator's serial: loupe
finds the emulator by it but answers with the `avd:` id, so step 2 never
matches, and step 1 has already claimed the emulator for the agent.

To draw an agent the way the viewer does, ask `GET /api/agents?agent=<id>` for
its display name and cursor colour rather than copying the palette
([agent-api.md](agent-api.md#get-apiagentsagentid)). A transaction carries the
same colour as `accent`, and `inAppPill`, which is true while liveswap's own
pill shows on the target, so a watcher can hide its pill. loupe reads that from
liveswap's `GET /status?target=<id>`, which answers
`{"ok":true,"attached":bool,"pill":bool}`
([agent-api.md](agent-api.md#agent-transactions)).

## Registering

```
POST /api/extensions
{"name": "appmap", "url": "http://127.0.0.1:18494", "label": "App map"}
```

| Field | Rule |
| --- | --- |
| `name` | Lowercase letters, digits and dashes, starting with a letter or digit, at most 32 characters. It becomes the path segment in `/api/ext/{name}/`. |
| `url` | Where the extension listens. `http` or `https` on `127.0.0.1`, `::1` or `localhost`, with no user info, query or fragment. A path is allowed; requests are passed to paths under it. |
| `label` | Optional. A name to show people. Defaults to `name`. |
| `page` | Optional. A path under `url` that the web client opens as the extension's page, such as `/`. It must start with `/`, be at most 200 characters, and contain no `..`, `?`, `#`, backslash or control character, percent-encoded or not. |
| `launch` | Optional. `true` makes it a launch extension: every launch that leaves out `with` carries it, and a launch can name it in `with`. See [Launch-time injection](#launch-time-injection). |
| `tunnelUrl` | Optional. `http://` on `127.0.0.1`, `::1` or `localhost` with an explicit port, and no path, user info, query or fragment. A launch extension that answers `"tunnel": true` on a Revyl iOS simulator gets a tunnel from the device to this port. See [On a Revyl iOS simulator](#on-a-revyl-ios-simulator). |
| `proxySecret` | Optional. 32 to 128 characters of `A-Z`, `a-z`, `0-9`, `_` or `-`. Loupe sends it as `X-Loupe-Proxy-Secret` on every request it passes through to the extension. See [Telling proxied requests apart](#telling-proxied-requests-apart). |

The response is the registered entry:

```json
{"name": "appmap", "label": "App map", "path": "/api/ext/appmap/"}
```

With a `page`, the entry also carries it as a path on loupe:

```
POST /api/extensions
{"name": "slipway", "url": "http://127.0.0.1:18470", "label": "Builds", "page": "/"}

{"name": "slipway", "label": "Builds", "path": "/api/ext/slipway/", "page": "/api/ext/slipway/"}
```

A body that breaks a rule gets 400 with `{"error": "..."}`. Loupe keeps at
most 32 extensions, and the body may be at most 4 KiB. Fields loupe doesn't
know are ignored, so an extension that sends `page` to an older loupe still
registers, without a page.

**Only loopback URLs are accepted.** Anyone with the token can register, so
loupe will not proxy to any other host.

**Make the proxy secret up yourself,** at random, once per process, and
keep it in memory. Loupe never answers with it: not in the registration's
response, not in `GET /api/extensions`. Each registration replaces the last
one's secret, so send the same one on every renewal; a renewal without one
stops loupe sending it.

**A registration lasts 90 seconds.** Register again on a timer well inside
that window: appmap registers every 30 seconds. Registering the same name
again replaces the old entry, so a restarted extension can register again
straight away. An extension that stops without unregistering drops out of
the list once its registration expires.

To unregister on a clean shutdown:

```
DELETE /api/extensions?name=appmap
```

It answers 404 if that name isn't registered.

## Listing

```
GET /api/extensions
{"extensions": [{"name": "appmap", "label": "App map", "path": "/api/ext/appmap/"}]}
```

Entries are sorted by name. An entry has `page` only when the extension
registered one, and `"launch": true` only when it registered that. A client should show an extension's features only while it
is listed. Handset shows its Map tab only while `appmap` is listed.

Agents reach extensions the same way: the `list_extensions` and
`call_extension` MCP tools, or `loupe ext list` and `loupe ext call`. They
list this route and call `/api/ext/{name}/...` with the agent's loupe token,
so an agent needs neither the extension's port nor its own token. See
[mcp.md](mcp.md#tools).

## Pages

The web client lists every extension that has a `page` in its device
picker, in an Extensions group, by label. With none, the group isn't shown.
The picker reads `/api/extensions` when it opens, and again on each targets
poll, about every 5 seconds, while it stays open, so a docked picker on a
wide screen also picks up a registration or an expiry.

Tapping a row opens the page in a sheet over the picker, in an iframe at
the entry's `page` path. Done, Escape, or on a phone a tap outside the
sheet, closes it and removes the frame, so the page stops running.

The page opens in a frame rather than a new tab because a web app added to
an iPhone's Home Screen keeps its own cookies, apart from Safari's. A tab
opened from it would reach loupe without loupe's cookie and get 401. In the
frame, the page is on loupe's origin and its requests carry the viewer's
cookie.

That shapes how a page is written:

- **Use relative URLs.** The page is served from `/api/ext/{name}/`. A URL
  that starts with `/`, or a redirect to one, goes to loupe rather than the
  extension. Write `builds` or `./builds`, not `/builds`.
- **Don't refuse framing.** Loupe sets no `X-Frame-Options` and no CSP
  `frame-ancestors`, and passes the extension's response headers through.
  An extension that sends `X-Frame-Options: DENY` or
  `frame-ancestors 'none'` blocks its own page. `SAMEORIGIN` and `'self'`
  work.
- **Post with `fetch`, not a plain form.** Loupe sends
  `Referrer-Policy: no-referrer` on every response. Under the Fetch
  standard, a browser sends `Origin: null` on a form POST under that policy,
  and loupe refuses a cookie-authenticated request whose `Origin` isn't its
  own. A `fetch` POST from the page sends loupe's origin.
- **Cookies don't reach the extension.** Loupe removes the `Cookie` header
  on the way through, so a cookie the extension sets is stored on loupe's
  origin and never sent back to it. Keep state in the URL or the page.

## What the proxy does

A request to `/api/ext/{name}/rest` goes to `{url}/rest` with the same
method, body and other headers, and the extension's response comes back
unchanged. Loupe never reads or changes what passes through. The client
must know what the extension returns.

On the way through, loupe removes its own credentials: the `Authorization`
header, the `Cookie` header and the `token` query parameter. The extension
never sees loupe's token from a client. Loupe also removes any
`X-Loupe-Proxy-Secret` the client sent, and sets the extension's own
`proxySecret` in its place when it registered one.

The request's `Host` is the extension's own address from `url`, not
loupe's. Loupe also drops `Forwarded` and `X-Forwarded-*`, so the extension
can't learn loupe's address from a request. `Origin` passes through as the
browser sent it, so a POST from an extension's page arrives with loupe's
origin in `Origin` and the extension's address in `Host`. An extension that
compares the two would refuse its own page.

On the response, loupe adds `Referrer-Policy: no-referrer`, as on every
response it serves. A browser that signed in by pairing may also get a
`Set-Cookie` that renews its `loupe_session`. Every other header is the
extension's.

| Case | Response |
| --- | --- |
| `name` isn't registered | 404 `{"error": "no extension <name>"}` |
| `/api/ext/{name}` with no trailing slash | 301 to `/api/ext/{name}/` |
| The extension doesn't answer | 502 `{"error": "extension <name> is not answering: ..."}`, and the entry is removed until the extension registers again |

## Settings an app's repo keeps

An extension that needs settings for each app, such as which screens to stay
out of, should read them from the app's repo, so they are reviewed and shared
with the code they describe. Keep them in one file per extension:

```
.loupe/<extension>.json
```

`<extension>` is the name it registers under. A repo can build more than one
app, so put the bundle IDs or package names inside the file rather than in
its name.

loupe never reads these files. The extension finds the repo from the request:

- **`X-Loupe-Cwd`** is the directory `loupe ext call` ran in. Look for
  `.loupe/` there and in each folder above it, and stop at the one that holds
  `.git`.
- **A field in the request body** with a full path covers everything else. The
  `call_extension` MCP tool and most plain HTTP clients send no `X-Loupe-Cwd`.

Say in the response which file was used, so a caller can tell when none was
found.

Settings that belong to a person rather than a repo go in
`~/Library/Application Support/loupe/<extension>/`. Don't keep them in the
`-data-dir` loupe passes: `loupe ext remove` deletes it
([Where it lives](#where-it-lives)).

## Launch-time injection

An extension registered with `"launch": true` can load its own code into an
app that loupe launches, with no change to the app. A launch's `with` picks the
extensions:

```
POST /api/input?target=<id>
{"action": "launch", "package": "com.example.app", "with": ["myext"]}
```

| `with` | Extensions the launch carries |
| --- | --- |
| left out or `null` | Every launch extension, sorted by name. One that can't serve this launch is skipped, and the launch goes ahead without it. |
| `[]` or `["none"]` | None. |
| names | Exactly those. Any failure fails the launch. |

The same holds for a launch step in `POST /api/sequence`, for
`/api/install?launch=1` (which never names any), and for the MCP and CLI
`launch`. With no launch extension registered, a launch makes no extra call.

When `with` is left out, loupe skips every extension, without asking any, in
the first of these cases that applies:

| Case | `skipped` |
| --- | --- |
| The target can't load extensions, such as a peer's target | `target cannot load extensions` |
| The launch has `args` or `env` | `launch has args or env` |
| The app is running and `relaunch` isn't set | `app is running; relaunch to load it` |
| A physical iPhone app from the App Store or the system, one devicectl lists only with `--include-default-apps` | `<package> is not development-signed` |
| A physical iPhone: the app is running and `relaunch` isn't set | `app is running; name the extension in with to restart the app with it` |
| Android: `run-as` refuses the app | `app is not debuggable` |
| A physical iPhone app loupe can't inject into: not development-signed, or no identity on this Mac for its team | the error a launch naming the extension answers 400 with |
| Loupe couldn't tell whether the app runs or is debuggable, or couldn't read the target's platform, ABI, SDK or team | the error |

Otherwise it asks each one, and skips one whose answer is 204 (`declined`),
fails, or fails a check (the error). Answers that collide on a phone skip
every extension. So by default an extension is only asked about a launch that
starts a new process it can load into, and a launch of a running app only
brings it to the front.

On a physical iPhone these checks cost device calls, and only while a launch
extension is registered: two devicectl calls to see whether the app runs, and
finding the team when loupe doesn't know it yet. For an App Store or system
app both calls are app lists, the second with `--include-default-apps`, and
loupe skips without listing processes or starting the app. Any other app
that isn't development-signed is found to be so by starting it, and loupe
doesn't remember it, so each launch of one starts it once before the plain
launch. A phone can also refuse an app only at the launch, when the team
loupe knew has no identity here: that launch goes ahead without the
extensions too.

Loupe asks each extension what the launch should carry by POSTing to
`<url>/launch-spec` directly, not through the proxy, with none of loupe's
credentials. It follows no redirect and waits up to 60 seconds for each
answer, so an extension can build what it hands back on its first call. An
extension that has nothing for this launch answers 204: that is a skip, even
when `with` names it. Use it on a simulator, where every app can load
libraries, to pass over apps that aren't yours.

On an iOS simulator:

```
POST <url>/launch-spec
{"target": "sim:<udid>", "platform": "ios-simulator", "package": "com.example.app",
 "udid": "<udid>", "iosVersion": "27.0"}

{"env": {"DYLD_INSERT_LIBRARIES": "/Users/me/Library/Caches/loupe/myext/loader.dylib",
         "MYEXT_SERVER": "http://127.0.0.1:18500"}}
```

`iosVersion` is the simulator's runtime. Loupe passes each variable to
`simctl launch` as `SIMCTL_CHILD_<KEY>`, and always launches with
`--terminate-running-process`, because an app that is already running would
not load the library. The launch answers `"relaunched": true` when the app was
running. While a camera image is staged, the camera shim comes first in
`DYLD_INSERT_LIBRARIES`, then each extension's libraries in `with` order.

On a physical iPhone:

```
POST <url>/launch-spec
{"target": "ios:<udid>", "platform": "ios-device", "package": "com.example.app",
 "udid": "<udid>", "iosVersion": "27.2", "team": "2X56L589EV"}

{"env": {"DYLD_INSERT_LIBRARIES": "@home/Library/myext/loader.dylib",
         "MYEXT_STATE": "@home/Library/myext"},
 "files": [{"src": "/Users/me/Library/Caches/loupe/myext/loader.dylib",
            "dst": "Library/myext/loader.dylib"}],
 "marker": "Library/myext/loaded"}
```

dyld on a phone loads nothing from this Mac, and nothing signed by a team
other than the app's. So the answer names `files` to copy into the app's data
container, and loupe re-signs each Mach-O file among them with this Mac's
Apple Development identity for `team` before it copies it. Other files are
copied as they are.

`team` is the team that signed the app, and it is always sent: an extension
that hands over a library has to sign what it later puts in the container with
it. Loupe knows it when it installed the app or an earlier launch found it.
Otherwise it finds it before asking any extension, with two launches that stop
the app if it is running: one with `DYLD_PRINT_ENV` that reads the container
off `HOME`, then a probe that inserts a copy of its camera shim signed for each
of this Mac's teams, sets `DYLD_PRINT_LIBRARIES`, and reads which copy dyld
loaded. With no identity for the app's team, the launch answers 400 with that
error, before any extension is asked when loupe had to find the team. An app without `get-task-allow` ignores the
launch's environment, so it answers 400 `<package> is not development-signed`.

`@home` in an env value stands for the app's data container, as the whole
value or followed by `/`. Each `DYLD_INSERT_LIBRARIES` part must be
`@home/<dst>` of one of the answer's `files`. Loupe passes each variable to
`devicectl device process launch` as `DEVICECTL_CHILD_<KEY>`, with
`--terminate-existing`, and the camera shim comes first in
`DYLD_INSERT_LIBRARIES` while a camera image is staged.

`marker` is how loupe learns the library loaded, since devicectl doesn't say.
Loupe empties it before the launch, and the extension's code writes the
process's pid into it. After the launch loupe reads it back, once more a
second later if it is empty. If it still doesn't hold the launched pid,
loupe finds the container and the team again, since a reinstall can move the
container or change the team, and repeats the whole launch once. `"loaded"` is whether the last launch's marker held its
pid. `false` doesn't fail the launch:

```json
{"ok": true, "pid": 1234, "relaunched": true,
 "with": [{"name": "myext", "pid": 1234, "loaded": true}]}
```

A phone launch with extensions can take up to 4 minutes over Wi-Fi: the first
one finds the container, copies loupe's shims and each file, and launches.

### On a Revyl iOS simulator

A Revyl simulator runs in Revyl's cloud, so nothing on this Mac reaches its
file system or its environment. An extension hands over launch arguments
instead, and can ask for a tunnel back to this Mac:

```
POST <url>/launch-spec
{"target": "revyl:<sessionId>", "platform": "revyl-ios", "package": "com.example.app",
 "iosVersion": "18.5"}

{"args": ["-MyExtServer", "http://127.0.0.1:18500", "-MyExtEnabled", "YES"],
 "tunnel": true}
```

`iosVersion` is the OS version the device was started with. It is empty when
the start named none, and for a session loupe adopted. `args` are key and value pairs, which the app
reads from `NSUserDefaults` or `ProcessInfo.arguments`. Loupe passes each
element as its own `--launch-arg=<element>` to `revyl device launch`, every
extension's pairs in `with` order.

`"tunnel": true` needs a `tunnelUrl` at registration. Before the launch, loupe
runs `revyl device tunnel <port> --session-id <sessionId>`, where the port is
the one in the registered `tunnelUrl`, and waits up to 60 seconds for the CLI
to print `Tunnel active`. A second `revyl device tunnel` on a session replaces
the first (revyl-cli v0.2.116 `cmd/revyl/tunnel.go`), so one process carries
every port the session's extensions asked for, and a launch that adds a port
restarts it with all of them. The tunnel stays up across launches until
the device stops or every extension whose `tunnelUrl` names the port
deregisters or expires, and one that died is started again on the next launch
that asks for it. A tunnel left running by a loupe that was killed doesn't
block the next one: the new tunnel replaces it, and the old process exits
with "another tunnel replaced this one".

A tunnel that doesn't come up stops the launch before the app starts. When
`with` names the extension, the launch fails with 502. When `with` is left
out, loupe then launches the app without any extension, and lists each one
with the error as `skipped`.

This ran against a live Revyl iOS simulator with revyl-cli v0.2.116: the app
read the arguments, fetched a page from the extension's server on this Mac
through the tunnel, and the tunnel stopped when the registration expired.
Several ports on one tunnel, and a tunnel replacing one a killed loupe left,
come from the CLI's source and the fake CLI, not a live run.

A Revyl launch never relaunches: `relaunch` answers 400, and the answer has
no `relaunched`. Loupe doesn't know whether `revyl device launch` restarts
a running app, so an extension can't count on its arguments reaching an app
that was already running.

On Android:

```
POST <url>/launch-spec
{"target": "avd:Pixel_8", "platform": "android", "package": "com.example.app",
 "abi": "arm64-v8a", "sdk": 36}

{"agent": {"so": "/Users/me/Library/Caches/loupe/myext/libagent.so",
           "dex": "/Users/me/Library/Caches/loupe/myext/runtime.dex",
           "options": {"runtime": "@dex", "server": "local:myext"}},
 "reverse": "myext"}
```

`abi` is `ro.product.cpu.abi` and `sdk` is `ro.build.version.sdk`. Before an
Android launch that carries extensions, loupe checks that `run-as` enters the
app, whether or not any extension asks for an `agent`. With `with` named, that
check comes before any extension is asked, and an app it refuses gets 400
`<package> is not debuggable`, or 404 `notInstalled` when it isn't installed,
with nothing launched. Loupe then
launches the app as it would without `with` and waits up to 10 seconds for its
process. With `relaunch`, it stops a running app first, so the agent attaches
to a new process, and answers `"relaunched": true`. Then, for each extension:

- **`reverse`** runs `adb reverse localabstract:<reverse> tcp:<port>`, where
  the port is the one in the extension's registered `url`. It runs on every
  launch, because an adb restart or a reboot drops it. A reverse belongs to
  the device, not the extension: a later launch with another extension that
  asks for the same name points the socket at that extension instead. On a
  Firebase device this loupe has reserved, loupe serves the name with its own
  relay instead, below.
- **`agent`** needs a debuggable app, checked above. Loupe pushes the files to
  `/data/local/tmp/loupe-ext/<name>.so` and `<name>.dex`, deletes the app's
  old copies, copies them into the app's `code_cache/loupe-ext/`, and makes the
  dex read-only. It then runs `am attach-agent` with the options as
  `key=value` pairs, sorted by key and joined by commas. `@dex` in a value
  stands for the device path of the copied dex.
- `am attach-agent` doesn't report an agent that fails to load, so loupe
  waits up to 3 seconds for the `.so` to show in the process's memory maps,
  and fails the launch if it doesn't. Logcat says why.
- An agent loupe already attached to the same process is not attached again.
  The launch reports `"attached": "already"` for it. Loupe checks the
  process's memory maps for the `.so` before it attaches, so this holds
  after loupe restarts too.

The launch answers with one entry per extension, sorted by name, skipped ones
included:

```json
{"ok": true, "with": [{"name": "myext", "pid": 4321, "attached": true},
                      {"name": "other", "skipped": "declined"}]}
```

### Reverse on Firebase devices

On a Firebase Device Streaming device, `adb reverse` succeeds and the app
still can't connect. Firebase's adb proxy doesn't hand reverse to adbd: it
starts its own `ReverseDaemon` on the device through `app_process` as the
shell user, so the socket belongs to SELinux domain `shell`. Android lets an
app connect to adbd's sockets but not to shell's, and every connect fails:

```
avc:  denied  { connectto } for  path=006C697665737761702D646576
  scontext=u:r:untrusted_app:s0:c71,c257,c512,c768 tcontext=u:r:shell:s0
  tclass=unix_stream_socket permissive=0 app=run.handset.porchlight
```

So when this loupe holds the device as an active `/api/remote` reservation,
it serves each `reverse` with loupe-relay (`tools/extrelay/relay.c`, built by
`make extrelay` for arm64-v8a and x86_64) in place of `adb reverse`:

- Loupe pushes the relay into the app's `code_cache/loupe-ext/` and starts it
  with `adb shell -T run-as <package> ...`. Under `run-as` it runs in domain
  `runas_app` at the app's own MLS level, and Android lets an app connect to
  that domain.
- It first removes any `adb reverse` of the same name, then the relay listens
  on `@<reverse>`. The app dials the same name as anywhere else, so the
  extension changes nothing.
- Each connection the app opens travels over the adb shell's stdin and
  stdout, and loupe opens a connection to the extension's port for each one.
- A relay runs until the next launch with that name replaces it, the device
  goes, or loupe exits. Stopping loupe ends it within a second.

The relay needs `run-as`, which the launch already checks. A relay that
isn't listening within 8 seconds fails the launch with
`extension <name>: reverse through loupe's relay: ...` and what `run-as` or
the relay said. USB and Wi-Fi devices and emulators keep `adb reverse`, which
adbd serves itself. What each device showed is in
[targets.md](targets.md#extensions-on-firebase-devices).

### What loupe checks

Loupe checks every answer before it launches anything. When `with` names the
extension, an answer that fails a check fails the launch with 502
`{"error": "extension <name>: ..."}`, and so does one that isn't a 2xx or 204,
which repeats up to 512 bytes of its body; loupe never falls back to a launch
without that extension. When `with` is left out, the same answer skips the
extension, with that error as `skipped`.

| Field | Rule |
| --- | --- |
| The answer | At most 64 KiB. A simulator takes `env`; a physical iPhone takes `env`, with `files` and `marker` optional; Android takes `agent`, `reverse` or both. A Revyl iOS simulator takes `args`, with `tunnel` optional, and nothing else. An answer with nothing for the platform is an error, and so are `files` or `marker` anywhere but a phone, and `args` or `tunnel` anywhere but Revyl. |
| `args` | Key and value pairs, so an even count, at most 16 pairs and 4096 bytes in all. Each key matches `^-[A-Za-z][A-Za-z0-9]*$` and is at most 64 bytes; each value is at most 1024 bytes with no control character. |
| `tunnel` | `true` only from an extension that registered a `tunnelUrl`. |
| `env` keys | `^[A-Z][A-Z0-9_]{0,63}$`, at most 16. `LOUPE_CAMERA_FILE` is loupe's own. Two extensions in one launch can't set the same key, except `DYLD_INSERT_LIBRARIES`. |
| `env` values | At most 1024 bytes, with no NUL or newline. |
| `DYLD_INSERT_LIBRARIES` | Each `:`-separated part is an absolute path to a regular file on this Mac. On a phone, each part is `@home/<dst>` of one of `files`. |
| `files` | At most 16, 128 MiB in all, counted across every extension in the launch. Each `src` is an absolute path to a regular file on this Mac. |
| `files[].dst`, `marker` | A path relative to the container, at most 255 bytes, each part `[A-Za-z0-9._-]+`, not starting with `-` and not `.` or `..`. Not one of the camera shim's paths (`Library/loupecam-*`, `Library/Caches/loupe-camera.png*`) or a folder that holds them (`Library`, `Library/Caches`), and no two the same, ignoring case, across every extension in the launch. No path sits inside another, so one extension's marker can't be another's file or its folder. |
| `agent.so`, `agent.dex` | Both required, each an absolute path to a regular file on this Mac. |
| `agent.options` keys | `^[a-z][a-z0-9_]{0,31}$` |
| `agent.options` values | `^[A-Za-z0-9._:/@-]{1,200}$`: no comma, `=`, quote, space or `;`. |
| `reverse` | `^[a-z][a-z0-9-]{0,31}$`. Two extensions in one launch can't ask for the same name. |

The device paths, the reverse's port and the tunnel's port come from loupe,
never from the answer, and loupe builds the options string itself.

An iOS simulator, a physical iPhone, an Android device or emulator on this
Mac, and a Revyl iOS simulator launch with extensions. A peer's target answers 501.

## Security model

Requests that come through the proxy carry none of the client's
credentials, so **an extension cannot tell who sent them.** Loupe checked
the token before passing the request on. Anything else on the machine can
also reach the extension's port directly, with no token at all.

That leads to three rules:

- Listen on loopback only (`127.0.0.1:<port>`), never on all interfaces.
- Treat every request as coming from someone who holds loupe's token.
  Don't serve anything through the proxy that such a person shouldn't have.
- For anything that touches a device, call loupe with the caller's
  `X-Loupe-Agent` and `X-Loupe-Session` headers, as above, so loupe's claim
  check still applies.

A `"launch": true` registration reaches every caller's launches that leave out
`with`, not only the ones that name it. Registering still needs loupe's token
and a loopback URL.

### Telling proxied requests apart

An extension that registered a `proxySecret` gets it back in
`X-Loupe-Proxy-Secret` on every request loupe passes through, and a client
can't forge it, since loupe drops the client's copy. Refusing a request
without it, compared in constant time, shuts out anything that reaches the
port directly. It still names no caller: every proxied request carries the
same secret.

**An extension's page runs as the person viewing it.** The page is served
on loupe's origin, so the browser attaches the viewer's loupe cookie to
every request the page makes there. Its script can call any `/api` route as
the viewer, reach into the web client around its frame, and read the
`loupe_token` cookie, which isn't HttpOnly because the web client puts the
token on the `/wt` URL itself. A paired browser's `loupe_session` cookie is
HttpOnly, so a page can't read it, but the cookie still rides on the page's
requests, and an ordinary session has the token's full authority. A share's
scoped session cannot call extension routes: they answer 403.

Registering already takes the token, so this gives an extension's page the
reach its process already has. It also means an XSS bug in an extension's
page is an XSS bug in loupe. Escape anything the page renders that came
from a device, a build or a request.

**A launch extension decides what code an app loads.** Anyone with the
token can register an extension with `launch` and answer `/launch-spec`, so a
token holder can load any file on this Mac into a simulator app, or into a
debuggable Android app as a JVMTI agent. The token already allows as much
through `/api/install`, which installs any build. The checks above keep the
answer out of the device's shell, the device paths and the reverse's port;
they don't vet the code.

Keep data an extension writes outside the repo. `~/Library/Caches/loupe/<name>/`
is a good default.

## Metro (React Native) logs

[Metrobridge](https://github.com/bmcreations/metrobridge) reads a running app's JavaScript console through Metro,
with symbolicated `file:line` sources. It can also reload the app, find the
component at a point on the screen, and list an Expo Router project's route
files. Use it when device logs show a JavaScript error without the line in
your code.

### Install and read the first log

It needs a Metro dev server on the same machine as loupe, and a development
build on Hermes connected to it. Install the revision pinned in Loupe's
extension index.

```sh
loupe ext add metro
```

Loupe v0.18.0 can install Metrobridge from the public index and read logs.
Reload and exclusive attach require a newer server with `POST /api/arbitrate`.
The inspector also needs a Metrobridge version that serves `GET /sources`.

loupe builds and runs it as a [managed extension](#managed-extensions). Its
code runs on your machine with loupe's token, and the CLI says so when you add
it.

Start Metro (`npx expo start`, or `npx react-native start`), open the app, and
run these from the project directory:

```sh
loupe ext call metro status
loupe ext call metro logs
```

`status` should show `"reachable": true` and one or more `pages`. The first
`logs` opens a debugger session in the app. The CLI prints the HTTP status and
content type before the JSON body. A replayed log can look like this.

```json
{
  "entries": [
    {
      "seq": 1,
      "ts": 1767139200000,
      "level": "log",
      "kind": "console",
      "text": "cart loaded",
      "source": "src/app/cart.tsx:23",
      "buffered": true
    }
  ],
  "next": 1,
  "dropped": 0,
  "session": {"page": "PAGE_ID", "deviceName": "iPhone 17 Pro", "appId": "com.example.app", "state": "attached", "multiDebugger": true}
}
```

To wait for what comes next, pass `next` back as `after`. Reproduce the
problem, then:

```sh
loupe ext call metro 'logs?after=1&wait=20'
```

`wait` holds the request for up to 30 s until a matching entry arrives. Without
`after`, a request that already has entries returns at once.

### Call it from an agent

Over MCP, the same requests go through `call_extension`:

```json
{"name": "metro", "path": "logs?level=error&project=/path/to/app"}
```

```json
{"name": "metro", "path": "logs?after=1&wait=20&page=PAGE_ID&project=/path/to/app"}
```

```json
{"name": "metro", "method": "POST", "path": "attach?page=PAGE_ID&project=/path/to/app"}
```

`ext call` sends the directory it runs in, so the extension refuses a dev
server that serves some other project. `call_extension` sends no directory.
Pass `project=` with the app's absolute path to get the same check.

### Routes

| Request | What it does |
|---|---|
| `GET status` | Dev server kind and project name, listed pages, open sessions |
| `GET pages` | Listed pages, with `id`, `deviceName`, `appId`, `multiDebugger` and, when available, `identity` |
| `GET logs` | Log entries; opens a session if the page has none |
| `POST attach` | Opens a session, or reopens a `displaced` or `lost` one |
| `POST reload` | Reloads the app's JavaScript |
| `GET source` | Component definition at a point |
| `GET sources` | Component definitions and bounds for a whole screen |
| `POST detach` | Closes the session and discards its entries |
| `GET routes` | Expo Router route files |

Every route takes `metro=<port>` (default 8081, from 1024 to 65535). `logs`
also takes:

| Parameter | Value |
|---|---|
| `after` | A sequence number; returns entries after it, oldest first |
| `wait` | Seconds, capped at 30 |
| `level` | Comma list of `debug`, `log`, `info`, `warn`, `error` |
| `kind` | Comma list of `console`, `exception`, `host`, `bundler` |
| `text` | Case-insensitive substring |

### Choose a page

`logs`, ordinary `attach` and `detach` pick a page by `page=<id>`, then
`target=`, and otherwise take the only page listed. `reload` and
`attach?exclusive=1` are stricter: they always need `target=`, never fall back to
the only page, and refuse a page known to belong to another target. On Android
and physical devices pass them `page=` as well.

`target=` takes a loupe target's id or serial and works only for an iOS
simulator whose name no other booted simulator has. **On Android, use
`page=`.** Metro names an Android page after the model, release and API level,
which matches neither the serial nor the AVD name, and two emulators of one
image look the same. Physical devices need `page=` too.

Before a reload or exclusive attach, check the page's app id and device
name against your target. The extension rejects an unknown target and
requires an Android page name ending in ` - API <number>` for Android targets.
It cannot tell which of two identical Android devices owns a page. If you
can't tell either, disconnect the other app from Metro before proceeding.
A reload can change the page id. Read `pages` again if the old id stops working.

Metro can reuse a page id. Before reconnecting, the extension checks the
project root, app id, device name and logical device id. Opening a session for
a different app or device under the same page id discards the previous log.
If the app exits, you can still read its buffered entries by page id while
Metro answers the page list and the session remains open.

### Sources

`source` is the first frame outside `node_modules`, as a path relative to the
project or its repository. For a console call or a throw it names that line.
A `componentStack` source points inside the component's **definition**, not at
the JSX that rendered it. Host components have none.

To go from a point on the screen to a component, pass device pixels, as
`/api/ui` reports them, and `target=`:

```sh
loupe ext call metro 'source?x=540&y=1200&target=avd:Pixel_10&page=PAGE_ID'
```

`target=` is required here because loupe's screen size for it converts pixels to
the app's layout units. On Android add `page=`, and pass the page of that same
device: nothing checks that the two match. The answer is
`{"component", "source", "owners"}`, where `component` is the nearest one outside
`node_modules` when there is one, and each `source` is a **definition**, left out
when React gives no position. It runs a fixed function through the
same debugger session as `logs`. On a single-debugger page, first use
`attach?exclusive=1` if you are willing to disconnect React Native DevTools.

In the [VS Code inspector](../editors/vscode/README.md#react-native-source),
turn on **React sources** and select the app. Wait for animations to finish,
then click a node's **source** row. Loupe asks Metrobridge for the screen's
components in one call. If two different components match the same bounds,
Loupe leaves the node unnamed. See [the UI API](agent-api.md) for
`react=1`, page selection and error handling.

To match a whole screen, pass its `width` from `/api/ui` in device pixels.
For repeated reads, take `id` and `identity` from the same entry in `pages`.
Pass them as `page` and `pageIdentity`. The extension checks the project root,
page id, app id, device name and logical device id before opening a debugger.
The opaque identity keeps the root and logical device id out of the response.
Inspect skips pages without an identity for explicit selection. This happens
with older extensions or when Metro omits any of those fields.

```sh
loupe ext call metro 'sources?target=avd:Pixel_10&page=PAGE_ID&pageIdentity=IDENTITY&width=1080'
```

Each entry in `nodes` has `component`, `source` and `bounds` (left, top,
right, bottom). A mounted view can be off screen or behind a modal.
Use HTTP at `/api/ext/metro/sources` for responses over 64 KiB, where CLI
and MCP output gets cut off. A walk that exceeds the extension's limits
returns `treeTooLarge`.

Metrobridge uses Hermes debug locations when available. React's fallback
can invoke a component with hooks disabled to find a frame. It may skip
a component without hooks and report its parent instead.

### Expo Router files

`routes` needs Metro running and `expo-router` listed in the project's
`package.json`. It reads `src/app` if that directory exists, and `app`
otherwise:

```sh
loupe ext call metro routes
```

The answer has `root`, `routes` (each with `file`, `href`, `dynamic` and
`kind`) and an optional `truncated` flag. The encoded answer stays under 60,000 bytes: the list
stops before the first route that would not fit, and `truncated: true` says so.
It also sets it when the scan stops at 2,000 files or 2,000 directories. It
reads file names, so it lists what is on disk, not what the app
has registered. A custom router root (`expo.extra.router.root`) isn't read, and
platform files such as `.ios.tsx` are skipped.

### Reload and Fast Refresh

A reload restarts the app's JavaScript and loses component state. It needs
`target=` and loupe's approval:

```sh
loupe ext call metro 'reload?target=sim:UDID&wait=20' -method POST
```

```json
{"name": "metro", "method": "POST", "path": "reload?target=avd:Pixel_10&page=PAGE_ID&wait=20&project=/path/to/app"}
```

A response can look like `{"reloaded":true,"next":12,"ready":false}`.
`reloaded` means the extension sent the command. Even if the app gives no
answer within 3 seconds, the command may have reached it. `next` is the log cursor from
before the reload, so `logs?after=<next>` shows everything since. `ready` says
whether the debugger delivered React Native's `Running "…"` line within
`wait` (default 10 s, at most 30 s). On Android, the line can appear in
logcat without reaching the debugger. Check the screen before retrying
when `ready` is false. A start line from an overlapping reload can satisfy
this check. Wait for one reload to finish before sending the next. To check for a
specific screen, read the UI.

Fast Refresh has no route and reports no success. Save the file, then read
`logs?after=<next>&wait=20`. A failed build can appear as a `bundler` entry if
the dev server sends it on `/events` while a session is open. Expo CLI 58.1.22
sent no event for a syntax error in the test app. Check the Metro terminal
when the log is empty.

### Claims, approval and release

Reading logs, routes and `source` takes no claim. Opening a session does attach
a debugger to the running app, so end it with `POST detach` when you're done.
If you drive the device to reproduce a bug, claim it and release it as usual (see
[Calling loupe](#calling-loupe)).

`reload` and `attach?exclusive=1` can disrupt the person at the device, so the
extension sends nothing to Metro until loupe allows the caller. It claims
`target` with your `X-Loupe-Agent` and `X-Loupe-Session`, then asks
[`POST /api/arbitrate`](agent-api.md#arbitration-for-extensions). Each call is approved on its own.

- Pass a canonical target id, `sim:<udid>` or `avd:<name>`. An emulator serial
  is refused.
- A caller without an agent name gets 400 `agentRequired`. `ext call` and
  `loupe mcp` send one.
- `ext call` sends a session only with `-session` or `LOUPE_SESSION`. Use the
  same identity you claimed with.
- A refusal is loupe's own: 409 `handsOff`, `claimedBy`, `interrupted` or
  `humanHeld`. Don't retry around it. For `humanHeld`, wait `retryAfterMs`.
- **If the claim succeeded, a later refusal leaves it yours.** Release it with
  `loupe release <target>` or the `release` tool.
- A loupe without `/api/arbitrate` gets you 502 `arbitrationUnavailable`.

A person can still touch the device between the approval and the reload.

A page that takes only one debugger is never attached on its own, and `logs`
answers 409 `exclusiveDebugger`. To take it, which disconnects React Native
DevTools:

```sh
loupe ext call metro 'attach?exclusive=1&target=sim:UDID' -method POST
```

Once it's attached, `reload` works on that page too, and the extension reopens
the session the reload closed for up to 30 s. If the socket drops for any other
reason, the session becomes `lost` until you ask again.

### What gets dropped or cut

Entries live in memory, up to 2 MiB per page, and the oldest go first. A
restart of the extension loses them all. `dropped` counts the entries that are
gone from between your `after` and `next`. One answer holds at most 60,000
bytes, so keep reading with `after=<next>`; `after=0` starts at the oldest
entry. Without `after` you get the newest ones.

The queue before symbolication holds up to 4,096 events or 8 MiB of event
parameters per connection. An empty queue admits one larger event. If the
queue fills, new events count toward `dropped`, even if the app disconnects
before another entry arrives. A long poll may wait until its deadline if
nothing but the drop count changes.

An entry is at most 16 KiB: text is cut at 4 KiB and stacks at 8 frames, and
`truncated: true` marks a shortened entry. `buffered: true` marks one replayed
by Hermes from before the session opened. The replay is bounded, so it isn't
the app's whole history.

### Logs can hold secrets

**Log text is not redacted.** A token or an email address your app prints is
returned as is, to anyone with loupe's token, and lands in an agent's
transcript. Share-scoped sessions get 403 on extension routes. The extension
writes no entries to disk and returns no absolute source paths, but it can't
clean the text of a message.

### Compatibility

Development builds on Hermes only: a release build has no inspector page. The
app must allow more than one debugger, which React Native 0.85 and later can,
or you take it with `attach?exclusive=1`.
The behaviour was observed on React Native 0.88.1 with Expo 58.1, on an iOS
simulator and an Android emulator. The default `expo start` allowed several
debuggers there; starting with `EXPO_UNSTABLE_HEADLESS=1` did not.

LogBox and red box state aren't reported, and entries hidden by
`LogBox.ignoreLogs` still are. A native failure to load the bundle stays in
loupe's device logs and crash reports.

### Errors

Errors are JSON with `error` and `message`, and `ambiguousPage` adds
`candidates`. `ext call` exits 1 for a status of 400 or more.
`call_extension` reports the status in its text instead of failing the tool.

| Status and `error` | What to do |
|---|---|
| 400 `badRequest` | Fix the parameter the message names |
| 400 `agentRequired` | Send `X-Loupe-Agent` |
| 401 `unauthorized` | Call through loupe, or send loupe's token |
| 404 `noComponent` | No component at that point; check the coordinates against `/api/ui` |
| 404 `noRouter` | The project has no `expo-router` dependency or router directory, or the server names no project |
| 409 `wrongProject` | Run from the app's directory, fix `project=`, or pick its `metro=` port |
| 409 `ambiguousPage` | Pass `page=` from `candidates`; with no page listed, open the app |
| 409 `pageChanged` | Choose the app again from `pages` and send its new `id` and `identity` |
| 409 `exclusiveDebugger` | `attach?exclusive=1`, or use a build that allows more than one debugger. After `displaced`, repeat the exclusive attach only if you intend to disconnect DevTools |
| 409 `handsOff`, `claimedBy`, `interrupted`, `humanHeld` | Loupe refused the reload or attach; see [Claims](#claims-approval-and-release) |
| 502 `notMetro` | Another program holds the port; pass the right `metro=` |
| 502 `reloadFailed` | The app refused the reload or its socket failed; check `status` |
| 502 `arbitrationUnavailable` | Update loupe, or check that it answers |
| 502 `uiUnavailable` | `source` couldn't read the screen size; check `target=` |
| 503 `noMetro` | Start Metro, or pass its port |
| 503 `notAttached` | No reload was sent. Wait for the debugger to attach before trying again |
| 503 `pageUnavailable` | The app didn't answer `source`; try again once it's running |

A session's `state` is `attached`, `reconnecting`, `displaced` (another
debugger took the page; `POST attach` takes a session back where the app allows
it) or `lost` (another project took the port).

If loupe itself answers 404 for `metro`, it isn't registered. A 502 from the
proxy means it isn't answering. Check `loupe ext list` and the log path it
prints. The extension accepts only a loopback loupe URL, so it won't start
under a loupe whose `-addr` names another host.

### The probe is not the extension

The extension's repository also has `probe/`, a development tool that bypasses
loupe: no token, claim or project check. `probe record` forwards **any CDP
request** you type on stdin, including `Runtime.evaluate`, which runs arbitrary
code in the app, and prints every message raw. `probe list` prints absolute
project paths. Don't expose it to an agent or a network, and treat its output
as containing secrets.

## Building one

An extension can be a Go binary with its own `main` package, but nothing
requires it. Any program that speaks HTTP on loopback works.

## Managed extensions

`loupe ext add <name>` has loupe fetch an extension, build it and run it as
its child, so nothing else has to keep it running. `loupe ext remove <name>`
stops it and deletes it. Both are in [cli.md](cli.md); the routes behind them
are in [agent-api.md](agent-api.md).

| Index name | Extension | Default API port |
| --- | --- | --- |
| `liveswap` | [liveswap](getting-started.md#6-add-liveswap) | 18492 |
| `metro` | [Metrobridge](#metro-react-native-logs) | 18493 |
| `slipway` | [Slipway](getting-started.md#7-add-slipway) | 18470 |

### The contract

loupe has no per-extension build or run settings, so every managed
extension, listed or added by URL, has to fit one shape:

- a Go main package at the repo root, which loupe builds with
  `go build -o <bin> .`;
- it takes `-loupe <url>`, `-addr <host:port>`, `-src <dir>` and
  `-data-dir <dir>`, and reads loupe's token from `LOUPE_TOKEN`;
- it registers itself with loupe at the `-addr` it was given, within 60 s.

`-loupe` is `https://localhost:<port>`, or `http://127.0.0.1:<port>` without
TLS (`[::1]` for a loupe bound there), when loupe's `-addr` binds every
interface or a loopback one, and the host `-addr` names otherwise, since loupe
answers nowhere else.

A repo that doesn't fit fails at the build or at the wait for registration,
and the error says which. When it registers under a different name, loupe
stops it and says to add it under that name. A first `ext add` that fails
leaves nothing installed and deletes what it fetched and built.

### Which code

A name on its own comes from loupe's index, `extensions/index.json`: a
repo, a pinned commit and a port for each extension loupe knows. loupe
reads the index from its own `main` branch on GitHub and falls back to the
copy built into it when that fails. `-ref` tracks a branch, tag or commit
instead of the pin.

`-url <repo>` adds a repo the index doesn't list. The name defaults to the
repo's last path element, and a name the index lists is refused with a URL
other than the index's, so `liveswap` always means the official one.
Without `-ref` it tracks the repo's default branch. The answer carries
`"official": false`, and the CLI warns that the code runs on this Mac with
loupe's token. Only `https://`, `ssh://` and scp-style `user@host:path`
URLs are accepted, plus `http://` and `git://` to a repo on this Mac, since
anyone on the network path could swap unencrypted code. `file://` is
refused, and so is a URL with a password in it: the URL is stored and
listed to every ordinary paired session (a share's session cannot list them).

A github.com repo is fetched as a tarball of the resolved commit, first
without credentials, then with `gh auth token --hostname github.com`, then
through `git` and its credential helper, so a private repo works for anyone
`gh` or `git` can already reach it as. Any other host needs `git` on the
`PATH`. A GitHub request fails when the server sends no answer within 30 s
or the download runs past 10 minutes, and a tarball that unpacks to more
than 200 MB or 100,000 files and directories is refused.

`ext add` also sends `JAVA_HOME`, `ANDROID_HOME`, `ANDROID_SDK_ROOT`,
`ANDROID_NDK_HOME` and `PATH` from the shell it runs in, the ones that are
set. loupe uses them for the build and the extension, which would otherwise
get launchd's environment and miss a Homebrew JDK. No other name is
accepted. Running `ext add` again refreshes them.

### Where it lives

Each loupe server keeps its own copies, keyed by its port, so a spare server
on another port never touches the launchd server's:

```
<cache>/loupe/ext/<loupe port>/<name>/src-<sha12>/     the source at that commit
<cache>/loupe/ext/<loupe port>/<name>/<name>-<sha12>   the binary
<cache>/loupe/ext/<loupe port>/<name>/data/            its -data-dir
<cache>/loupe/ext/<loupe port>/<name>/<name>.log       its output
<cache>/loupe/ext/<loupe port>/<name>/<name>.pid       its pid and binary
```

`<cache>` is `~/Library/Caches` on macOS. What is installed is recorded in
`managed-extensions.json`, beside the file `-config` names: the name, the
URL for an unofficial one, what it tracks and the commit that resolved to,
its port, and the environment from `ext add`. The port is the index's when
it is free at `ext add`, else any free one, and it is kept, so a restarted
extension is where running apps expect it. `ext remove` deletes the name's
whole directory, data included. Slipway keeps builds outside this
directory, so removing it leaves them in place.

### Restart and stop

- **It exits:** loupe starts it again after 1 s, doubling up to 60 s, and
  goes back to 1 s once a copy has run for 5 minutes.
- **loupe starts:** every recorded extension starts in the background. One
  that tracks the index's pin is moved to the index's commit first, so a pin
  bump reaches every machine on its next deploy. When loupe can't reach its
  main branch, it moves only an extension whose pin came from the copy built
  into loupe, so an offline start never undoes a newer pin from main. When
  the move fails to fetch or build, loupe runs the
  binary it already has, keeps the recorded commit, and the next start tries
  again. The extension's `note` in `ext list` says why. It is `failed` only
  when there is no binary to run.
- **`ext add` again fails:** the command reports the error and the
  installed copy runs on. If loupe had already stopped it to swap in the new
  one, it starts again, and its `note` says why.
- **loupe stops:** each extension gets SIGTERM, then SIGKILL after 10 s,
  before loupe's HTTP server closes, so its own DELETE still reaches loupe.
  An extension runs in a process group of its own, so when loupe is killed
  without a shutdown the extension outlives it; the next start finds it from
  the pid file and stops it if its executable is the recorded binary.

`GET /api/extensions` lists them under `managed`, with each one's state
(`building`, `starting`, `running`, `restarting` or `failed`), commit,
port, log path, last error and note.

### Who may add one

Adding an extension runs code from a repo on this Mac with loupe's token,
and the environment it sends names the programs that code will run. So
loupe takes `POST` and `DELETE /api/extensions/managed` only with the
master token in the `Authorization: Bearer` header, from a loopback
address. Each of these gets 403:

- a paired session's token, or the master token from a phone or another
  host;
- the master token as the cookie or `?token=`, which a page open in the
  browser could send;
- a request with an `Origin` header, which every browser `POST` carries;
- a request with `X-Forwarded-For`, `Forwarded`, `X-Real-IP` or
  `Tailscale-User-Login`, which a reverse proxy such as `tailscale serve`
  adds when it relays a caller from elsewhere over loopback;
- any request while loupe runs with `-no-auth`, where every caller holds
  the master token.

A `POST` body that isn't `application/json` gets 415. `loupe ext add` and
`ext remove` send what passes.
