# Architecture

How the pieces fit: package layout, transports, deployment, sleep, auth,
configuration, adaptive bitrate, client telemetry and known gaps. Flags and
the stats overlay are in [running.md](running.md); a first run is in
[getting-started.md](getting-started.md).

## Shape

```
Android device ──scrcpy──> Go server ──WebSocket or WebTransport──> Safari
                              │                                       │
                         H.264 Annex B                          WebCodecs
                         access units                        VideoDecoder → canvas
```

The server speaks the scrcpy wire protocol (v2.x/3.x) to a device over adb, or
generates a synthetic 60fps test pattern. iOS simulators and iPhones come
through the simcap helper in the same wire format. The server reframes the
stream into access units and ships them to the browser, which decodes with
WebCodecs and paints to a canvas. Pointer and key events go back over the same
connection.

### Layout

| Path | What it is |
| --- | --- |
| `cmd/loupe/` | Flags, target registration, HTTP/3 + TLS startup; `mcp.go` is `loupe mcp` |
| `cmd/` (others) | Probes (`wtprobe`, `wsprobe`, `simprobe`, `overlaptest`, ...) and `linkshaper`; see the `loupe-probes` skill |
| `internal/scrcpy/` | scrcpy wire protocol: control messages, stream header, framing. `server/` embeds the pinned scrcpy-server jar |
| `internal/h264/` | Annex B parsing, SPS/PPS, access unit boundaries |
| `internal/session/` | Session lifecycle, protocol constants, the pacer (congestion control), adaptive bitrate policy (`bitrate.go`) and encoder swap (`relaunch.go`), input arbitration (`arbiter.go`), `Tap` for recorders |
| `internal/httpapi/` | Routes, auth, the transport-agnostic `Conn`, the shared viewer loop, WebTransport; one file per `/api/*` area |
| `internal/wsx/` | Dependency-free RFC 6455 WebSocket |
| `internal/target/` | The target contract and the interfaces for what you do to one (input, app launch, UI tree, settings, device frames, clipboard, crashes, media), and the `Synthetic` target |
| `internal/target/ios/` | iOS targets: `Simulator` over simcap and simctl, `Device` for a physical iPhone over devicectl and the XCUITest runner, and the simulator's camera (`loupecam/`) and open-URL helper (`simopen/`) |
| `internal/target/android/` | Android targets: `Device` for a phone or emulator over adb, `Emulator`, AVD lifecycle and snapshots, and the adb side of every interface in `target` |
| `internal/target/android/apksim/` | apksim simulators: `Target`, the `Runtime` that owns each simulator's engine `Process`, the `Store` of simulator files, the control connection and the video stream, plus `GlosTarget` for aglose's apksim (setting `apksimGlos`). Uses `android` for adb, ports and the process table. `target.KindAPKSim` stays in `target` |
| `internal/cloud/` | Unified cloud device provider contract (`Provider`, optional capability interfaces), `Registry`, `0600` `CredStore`, crash-safe session store, and Camp 1 `ADBTunnelManager` |
| `internal/target/revyl/` | Revyl cloud devices: the revyl CLI and REST clients, the target, and the WHEP receiver its video arrives on. `target.KindRevyl` stays in `target` |
| `internal/target/firebase/` | Firebase Device Streaming: reading what `android device remote ...` prints, and the project and codename checks. Running the CLI and the reservations themselves are `httpapi.RemoteDevices` (`remote.go`) |
| `internal/target/<provider>/`, `cmd/loupe/cloud_*.go` | Cloud device providers self-registered via `addCloudProvider` (`cmd/loupe/cloud.go`) |
| `internal/extrelay/`, `tools/extrelay/` | loupe-relay, which serves an extension's `reverse` from inside the app's sandbox on Firebase devices (embedded binary per ABI), and the host side of its stdio framing; `make extrelay` rebuilds it |
| `internal/composetree/`, `tools/composeagent/` | Compose inspector agent (embedded `.so` per ABI and dex) and its decoder; `make composeagent` rebuilds it |
| `tools/xcrunner/`, `internal/usbmux/` | XCUITest runner for iPhones below iOS 27, reached over usbmuxd |
| simcap | Swift helper, cloned and built by `make simcap`: simulator and iPhone capture to H.264, HID input, accessibility tree |
| `internal/record/`, `internal/mp4/` | Recordings store and a dependency-free MP4 muxer |
| `internal/config/` | The persisted settings file, its defaults and field table |
| `internal/pairing/` | Paired sessions (see [security.md](security.md)) |
| `internal/clipshare/` | The shared clipboard |
| `internal/peer/`, `internal/dest/`, `internal/t3/` | Other servers this one knows about, flag destinations, T3 Code's CLI |
| `internal/mcpserver/` | MCP server on stdio over the Agent API |
| `internal/lazyregexp/` | `regexp` compiled on first use, so a CLI command does not pay for the server's patterns. Package-level patterns go through it; its test fails on one that does not |
| `internal/trace/`, `internal/tspath/` | NDJSON trace writer; how Tailscale carries a viewer (direct, peer relay, DERP) |
| `internal/quicdial/` | The QUIC client dial every probe and the peer relay use: `quic.DialAddr` that tries every address of a host name, each from a socket of its own family |
| `internal/awake/` | Holds off the Mac's idle sleep while a viewer or agent is active |
| `web/` | Browser client. Vanilla ES modules with `app.js` as the entry point, no build step |
| `testdata/client/` | JSON fixtures the `web/*.test.mjs` suites load |
| `action/` | GitHub Action: install a PR's APK through `/api/install` and comment a viewer link |
| `action/setup/` | GitHub Action: start loupe and one device on a hosted runner ([ci.md](ci.md)) |
| `.claude-plugin/`, `plugins/loupe/` | Claude Code marketplace and the plugin that runs `loupe mcp` ([mcp.md](mcp.md#plugin)) |

Client modules by job: `transport.js` (WebTransport and WebSocket behind one
interface), `jitter.js`, `pane.js` and `panes.js` (one target's stream; up to
four side by side on docked desktop), `drawer.js` and `targets.js` (device
picker), `sheet.js` (Tools sheet), `states.js` (Connecting, Reconnecting,
Can't reach, Can't stream, No devices), `keyboard.js`, `clipboard.js`,
`record.js`, `inspect.js`, `drop.js` (drop a photo, video or `.apk` on the
viewer), `control.js` (the agent pill), `sync.js` (synced input across
panes). Every new module must be listed in `clientModules` (trap 43).

**Client caching.** The browser fetches the HTML on every visit. The server
stamps the script, stylesheet and module imports with the same `?b=` hash.
Changing any listed module, `app.js` or `style.css` gives all of them new
URLs on the next load. The browser can cache the current stamped files
privately for a year. Old stamps, token links and requests through a share
listener get `no-store`. The server compresses static text once at startup
and serves gzip to clients that accept it, except on range requests.

**Synced input.** With two or more panes open, Sync input in the overflow
menu mirrors what happens in the focused pane onto every other pane. The
focused pane sends as it always does and never waits on its siblings. A tap
or long press reaches each sibling through `POST /api/input` with a match
taken from the focused pane's UI tree: the element's id, then id and label,
then the label alone. It falls back to the relative point, and the sibling's
header shows "coords", when nothing matches or the tree is more than 5
seconds old or older than the last input. An ambiguous label also goes by
point, and the chip reads "coords (ambiguous)". The tree is
fetched when the pointer enters the pane and again 500 ms after input
settles. Swipes, wheel scrolls, keys and text go over the sibling's own
socket. Home, Back, Recents and Lock are one `/api/input` button call by
name; Recents becomes the App Switcher on iOS, and an iOS sibling gets
nothing for Back. Each sibling call carries that pane's own `X-Loupe-Viewer`,
so the human hold applies per device. A sibling that another viewer holds,
that an agent drives or claims, or that is marked hands off is skipped, and
its header chip says why. Sync turns itself off when one pane is left, and
it is not stored across page loads.

### Transports

Both stream transports implement `httpapi.Conn`, so nothing above them
branches on which is live. The client picks WebTransport and falls back to
WebSocket; `?transport=ws` forces WebSocket on the same link.

| Transport | Carries | Behavior |
| --- | --- | --- |
| WebSocket (`/ws`) | TCP | Reliable and ordered. A frame that has stopped mattering is still delivered, ahead of everything behind it |
| WebTransport (`/wt`) | QUIC, one unidirectional stream per access unit | Frames are delivered independently, each whole or absent. The sender resets a frame that goes stale mid-flight |
| Raw QUIC, ALPN `loupe/1` | Same UDP port | For a native client; Network.framework has QUIC but no WebTransport |

Raw QUIC streams are client-opened, and the first byte says what the stream is:
`0x18` is the control stream, whose first message (`QUICOpen`: target, token,
start) replaces `/wt`'s query string; `0x19` is a slot the server writes one
frame on, then closes or resets. `wtprobe -quic` probes it.

Frame headers differ. WebSocket carries 18 bytes inside the envelope;
WebTransport carries 13 (`frameID` u32, `ptsMicros` u64, `flags` u8) because
the stream boundary already delimits the frame.

**Connection rotation.** Safari's QUIC connection carries 16 MiB and stops
(trap 52), so a WebTransport session moves to a fresh connection first. The
server sends `MsgRotate` (0x09) at 12 MiB or 6000 streams, or after 1s with no
stream credit. `web/rotate.js` opens a second `/wt` and promotes it on its
first keyframe. A connection that freezes anyway is closed with code 2, and
the page reconnects at once.

**Ending on purpose.** `MsgEnded` (0x0A, JSON `{"reason":"shutDown"|"deleted"}`)
goes out on the video connection, the same over WebSocket and WebTransport. A
viewer that got it does not reconnect. A WebTransport session also closes with
code 3 and the reason as the message, for a client that only sees the close.

**Start versus reconnect.** `/ws` and `/wt` take `start=1`, meaning the open
is an explicit Start. It lifts the shut-down reopen guard (never a `deleted`
one, and not while the shutdown is still running). The client sends it only
from the shut-down screen's Start it, so a stale tab cannot boot a device
someone shut down.

## Running it

The server runs under launchd as `dev.bmcreations.loupe.dev` through
`loupe-supervisor.sh`. It starts at login and comes back after a crash. The
commands (`make agent-install`, `agent-status`, `agent-log`, `agent-uninstall`)
are in [getting-started.md](getting-started.md#4-run-it-as-a-service).

- **`make build` is the deploy.** The supervisor runs a copy of `./loupe` from
  `.run/`, because macOS returns ETXTBSY on a write to a running executable. It
  checks `./loupe`'s metadata every 2s. When the file changes, the supervisor
  compares SHA-256 hashes and restarts only if the contents differ.
- **TLS is served directly**, not through `tailscale serve`, because that
  proxies TCP only and cannot carry HTTP/3 (trap 4).
- **Tailscale is an assumption of the supervisor, not the server.** The
  supervisor issues its certificate with `tailscale cert`, so it covers only the
  `ts.net` name. A host reachable another way needs its own certificate and a
  path for TCP and UDP on the `-addr` port.
- **Plain HTTP is loopback only.** See [running.md](running.md#plain-http).

### Sleep

A sleeping Mac pauses the server, every emulator and every simulator, and the
phone retries against nothing until it wakes. Waking a Mac remotely is not
dependable, so loupe keeps it from falling asleep instead.

`internal/awake` holds an idle-sleep assertion while any viewer is attached,
and for two minutes after each `/api/input`. When nothing wants it, the
assertion is released and the Mac sleeps on its own schedule. `pmset -g
assertions` lists it as `caffeinate` asserting on loupe's behalf, and it ends
with the server. Each change is traced as `kind:"awake"`.

It prevents idle sleep only. Closing a MacBook's lid still sleeps it, and the
display may turn off, which costs the stream nothing.

### Auth

Every request needs a credential, because reaching the port is enough to drive
a device. `-no-auth` turns it off and says so at startup. What this does and
does not guarantee is in [security.md](security.md).

**The token** is read from `-token`, then `LOUPE_TOKEN`, then
`~/Library/Caches/loupe/token`, and generated into that file if absent. It
persists because the supervisor restarts on every build, and a per-start token
would invalidate the phone's bookmark each time.

**The startup banner** differs by where stdout goes:

| stdout | Banner shows |
| --- | --- |
| A terminal | Full links with `?token=`, and a QR code of the link a phone can open (its host is the certificate's first DNS name) |
| Not a terminal (launchd's `loupe-run.log`) | Links without `?token=`, no phone link, QR code or `Bearer` line, and where the token is stored instead |

`GET /api/handoff` with the master token returns the phone link. The run log and the trace
are owner-only, and the trace records request queries with the token replaced
by `REDACTED`.

**Presenting it.** An agent sends `Authorization: Bearer`. A browser that has
been here sends the cookie. A freshly opened link carries `?token=`, and a page
load is then redirected to strip it, so it stays out of history and
`Referer`. `/ws` and `/wt` are exempt from that redirect and must stay exempt:
WebTransport sends no cookies, so `?token=` is its only credential, and
stripping it fails the transport with nothing in the log (trap 11). `/healthz`
is open so the supervisor can poll it.

**The cookie** is `SameSite=Strict` and `Secure` only over TLS. It is not
`HttpOnly`, because the client reads it to build the `/wt` URL. A request that
authenticates by cookie alone must send no `Origin`, or one matching this
server's scheme, host and port; anything else gets a 403 with a JSON error.
That blocks a page on another port of the same host from riding the cookie.
Bearer and `?token=` requests skip the check. Every response carries
`Referrer-Policy: no-referrer`.

**The Home Screen app** keeps its own cookies, apart from Safari's. The web app
manifest's `start_url` carries `?token=` when the request for it held the token,
and the usual redirect then sets the cookie. The manifest and icons are open,
because iOS fetches them while adding to the Home Screen; a request without the
token gets a plain `/`.

**Paired sessions.** A paired device presents an `lsn_` session as `Authorization:
Bearer` or the `loupe_session` cookie (`HttpOnly`, `SameSite=Strict`, `Secure`
over TLS, 30-day `Max-Age`). The same Origin check applies. A view embedded in
another app uses the `loupe_embed` cookie, under the stricter checks in
[security.md](security.md#embedded-views). `GET /api/auth`
reports which credential was accepted; `POST /api/pairings` allows only the
master token or a `canPair` session; `POST /api/pair` and `GET /api/auth` are
open. An ordinary session carries the master token's full authority; only a share's
sessions are scoped ([security.md](security.md#sharing-one-device)). A browser paired this way cannot open `/wt` yet, so the web client still
uses the master token. Routes are in [security.md](security.md).

### Configuration

Settings are settled once at startup. **An explicit flag beats the file, and
the file beats the default.** The file is
`~/Library/Application Support/loupe/config.json`, or wherever `-config`
points, written with the defaults on first run. `GET /api/config` reports each
setting's value, file value, source and whether a flag pins it; the fields and
the write rules are in [running.md](running.md#configuration). Auth stays out of
the file: the token has its own file and permissions.

### Adaptive bitrate

`bitRate` is a ceiling, not a fixed rate. When the link cannot carry what the
encoder produces, the session relaunches the encoder lower and probes back up.
An encoder that can change rate while running (a simulator's) is changed in
place instead. `-adaptive-bitrate=false` turns it off; it defaults on.

How it decides:

- **The measure is goodput:** payload bytes that actually reached a viewer, not
  bytes offered to the link. A frame the transport reset mid-flight does not
  count as delivered.
- **Down:** on sustained shedding the new rate is the measured goodput, floored
  at 250 kbps. On a starved link it is goodput again, and one step at most
  halves the rate. A link carrying under half the current rate while the viewer
  waits on keyframes for a fifth of the window steps down too.
- **Up:** after 60s with almost no shedding and almost no keyframe waiting, by
  half, or to the configured rate when half would stop within a tenth of it,
  with a 12s settle after each change and at most six changes per session.
- **A live-changing encoder** (a simulator's) settles for 2s, needs 15s clean to
  step up, and allows 24 changes in any 30 minutes.
- **Slowest viewer wins:** the encoder is shared, so it fits inside the slower
  link. An interval with no viewer attached throughout is not counted.

**A simulator also steps down in size as the rate falls**, because a low rate
over a large picture comes out as blocks. After each live rate change the size
is picked from a ladder (`-maxsize` or native, then 1080, 900, 720, 540) that
aims for 0.07 bits a pixel; 540 is the floor, and holds below that. A step up
needs 1.5 times the target. Native size, and a `-maxsize` above 1080, is held
and regained at the rate the session opened with, whatever the ladder says:
`-maxsize 1440` at 4 Mbps is 0.0697 bits a pixel, which the ladder alone would
step down and never back. At 1080 and below the ladder decides. A recording
holds the size, since the MP4 writer ends on a size change. Only simcap
advertises `resize`, so Android and synthetic are unaffected.

**Synthetic adapts too**, by relaunching ffmpeg. It ignores `MaxSize`. That
makes it the way to drive the controller without hardware:

```sh
loupe -addr :18472 -synthetic -no-adb -no-simulators -no-ios-devices -no-auth \
    -bitrate 4000000 -trace trace.jsonl -tls-cert ... -tls-key ...
go run ./cmd/linkshaper -listen 100.64.0.10:18473 -to 100.64.0.10:18472 \
    -plan "0s rate=0; 10s rate=400k delay=60ms queue=300ms"
go run ./cmd/wtprobe -for 75s "https://100.64.0.10:18473/wt?target=synthetic"
```

The policy lives in `bitrate.go` and the mechanism in `relaunch.go`, apart so
the policy is cheap to test. On Android, scrcpy fixes the bitrate when the
encoder is configured, so a change means starting a second scrcpy server and
swapping it in; the new encoder opens before the old one closes, so a failed
relaunch leaves the session as it was.

### Remote track

A viewer that is not on this machine and acks its frames gets a second encode
sized for its link, so a phone on cellular no longer shares the main stream's
rate with a viewer on the LAN. The browser client and the Handset app both ack.
Local viewers, and viewers that don't ack, stay on the main stream. A viewer's
track is fixed when it joins.

**Simulators:** simcap's second encoder is gated. It encodes a capture only
while every remote viewer's link has room, so each frame it makes is
delivered. Rate control runs from 2 to 8 Mbps.

**Android devices:** a second scrcpy session on the device, with its own scid,
running only while a viewer is on the track. It starts at 720px and stops 5s
after the last viewer leaves. The settings were measured on a Solana Seeker
(MT6878) beside a 1440px 60 fps 4 Mbps main session, which held 57 to 62 fps
throughout:

| Setting | Measured under scrolling | Keyframes |
|---|---|---|
| 480px, 30 fps, 300 kbps | 0.36 to 0.47 Mbps | 6.5 to 9 KB |
| 720px, 30 fps, 750 kbps | 0.6 to 1.1 Mbps | 8 to 18 KB |
| 1080px, 30 fps, 1.5 Mbps | 1.3 to 1.8 Mbps | 11 to 29 KB |
| 1080px, 60 fps, 3 Mbps | 2.4 to 3.1 Mbps | 3.5 to 35 KB |
| The main session's own | 3.4 to 4.6 Mbps at 1440px 60 fps 4 Mbps | 4 to 91 KB |

A viewer whose link carries the main stream's rate ends on the main session's
settings. A setting at or over the main session's bitrate is left out, and
none is larger or faster than the main session. The 480px setting is reached
only by cutting. The lower settings are smaller rather than just slower
because that encoder would not go under about 1.4 Mbps at 1080px or 0.9 Mbps
at 720px, at 30 fps or at 15.

scrcpy can't hold its encoder or change it while it runs, so the adb track
differs from simcap's:

- **Frames can be dropped.** A frame the link can't take is shed by the
  viewer's queue, which then waits for a keyframe, as on the main stream.
- **A keyframe ask is a `RESET_VIDEO` on the second session only.** A slow
  viewer's resyncs no longer restart the encoder the local viewers watch.
  Asks are merged while one is outstanding; a reset answers in 100 to 215 ms.
- **Each setting brings its own SPS, and can bring another H.264 level.** The
  session reads the codec string from every remote Config and sends remote
  viewers a new init when it changes, since a browser configures its decoder
  from init alone.
- **Rate control runs from 300 kbps to the main session's bitrate, and picks
  a setting.** A cut applies at once. A raise is one setting at a time, after
  the rate has held for 2s while the current setting carries the track. A
  change starts a new session beside the running one, which takes over at its
  first frame, so the track has no gap.
- **A cut follows the rate, even straight after a raise.** At 1 Mbps a
  1.5 Mbps setting that ran for two seconds left a backlog that held rate
  control at its floor. Going back to 720px, which runs at about the link's
  rate there, took delay from 1.37 s to 1.02 s in seven seconds; 480px took it
  from 0.96 s to 44 ms in two. A raise that carried the track and is cut
  within 10s doubles the wait before that setting is tried again, up to a
  minute. In the trace, `remoteCapBps` is what rate control asked for and
  `remoteEncBps` what the encoder runs at.
- **If three launches in a row fail,** the track carries the main stream for
  the rest of the session, as before the track existed.

Emulators don't get the track unless `LOUPE_REMOTE_TRACK=on`;
`LOUPE_REMOTE_TRACK=off` turns it off for simulators and devices alike. The
mechanism is in `internal/session/remote.go` and
`internal/target/android/device_remote.go`.

## Client telemetry

The client reports what only it can know over `/api/log`, recorded in the trace
as `kind:"client"`. Read the trace (`-trace`), not the overlay, to act on a
problem: it is the one place the server's counters and the client's reports sit
on the same timeline.

| Record | Meaning |
| --- | --- |
| `boot` | Inline classic script in `index.html`, before the module: `isSecureContext`, `typeof VideoDecoder`, `typeof WebTransport`. Also installs `error` and `unhandledrejection` handlers |
| `module`, `module-end` | `app.js` entering and reaching its last line. `boot` and `load` without `module-end` means evaluation aborted; the stack is in the trace |
| `overlay`, `overlay-action` | Every dead-end or Connecting state shown (`title`, `state`), and a tap on one of its buttons |
| `ended` | The server ended a target: `target`, `reason` (`shutDown` or `deleted`), `via` (`msg` or `close`) |
| `pane-open`, `pane-close`, `pane-focus` | Panes on docked desktop; records from a pane carry `pane` and `target` |
| `sync-on`, `sync-off`, `sync-mirror` | Sync input turned on or off, with `count` panes. One `sync-mirror` per sibling per mirrored action: `input` (`tap`, `longPress`, `swipe`, `wheel`, `key`, `text`, `button`), `via` (`id`, `id+text`, `text`, `coords`, `socket`, `button`, `skipped`, `failed`), `code` and `reason` for a fallback, skip or failure, `ms` from the source input to the sibling's answer, and `treeAgeMs`. The action is `input`, not `kind`, because `/api/log` sets `kind:"client"` |
| `decode-error` | The decoder's message and whether a config was held, at most once a second. One with `beforeSuspendMs` is the page leaving, not the stream |
| `sheet-*`, `config-put`, `settings-put`, `inspect-*`, `keyboard-*`, `clipboard-*`, `record-*`, `pip-*`, `newdevice-*` | UI actions, so a tap sits on the same timeline as the frames. Clipboard records carry text length, never the text |

Server-side records worth knowing:

- **`wt-attempt`** fires on entry to the `/wt` handler. Its absence means the
  request never reached HTTP, which points below QUIC.
- **`clipboard`** records the shared clipboard (`from` is `shared`, `mac`,
  `device`, `participant` or `peer`) with `textLen` or `error`, never the text.
- **`path`** is recorded for each viewer on Tailscale: `direct` (with
  `pathAddr` and `pathScope` of `lan` or `internet`), `peerRelay` or `derp`
  (with the region). It is read from `tailscale status --json` at open and 10s
  later, and recorded again only if it changed. `pathScope: internet` or `derp`
  means the phone is away from home. A viewer not on Tailscale records nothing.

## Known gaps

- **Auth is one shared token, and only a share is scoped.** Everyone who has
  the token or an ordinary paired session can drive every target, and the
  trace cannot tell two such holders apart. A share
  ([security.md](security.md#sharing-one-device)) limits one session to one
  target and a permission. One made by `loupe share` or the MCP `share` tool
  ends with the command that made it; one made by a bare `POST /api/shares`
  ends at its deadline or a revoke. There is
  no admin or per-extension scope, and a revoked ordinary session does not
  yet close a stream it already opened.
- **Arbitration is human against agent, and claims are agent against agent.**
  Two viewers both go through, and the last to touch holds the target. Claims
  and `X-Loupe-Viewer` are honest-name coordination, not enforcement.
- **The iOS simulator HID path is private.** Touch, pinch, buttons, keys,
  text, rotation, screenshots, `/api/ui`, the bezel and adaptive bitrate work
  (see [ios.md](ios.md)). The HID path is the part most likely to break with an
  Xcode update.
- **A derived device frame is hidden in landscape.** Only the skin route turns
  (see Device frames in [targets.md](targets.md)).
- **No audio.**
- **H.265 streams end to end but cannot decode in the browser.** It needs an HEVC
  parameter-set parser, not a flag.
- **iPhone Safari cannot fullscreen a canvas**, only a `<video>`. Add to Home
  Screen gets close.
- **A session released after the 15s idle grace starts fresh.** Reconnecting
  inside that window resumes; after it the encoder is relaunched.
- **`Synthetic` ignores `MaxSize`:** it is fixed at 720x1560. It honours
  `MaxFPS` and `BitRate`.
- **Two loupe servers can share a cloud state directory.** Nothing locks it,
  so two servers on one state directory can each try to release the other's
  sessions.

## Environment notes

- **Do not move to scrcpy 4.x without changing the parser.** The jar is
  embedded and pinned, so nothing moves under a run, but 4.1 adds
  `PACKET_FLAG_SESSION` at bit 63 and shifts every video packet flag down one:

  | Flag | 3.3.4 | 4.1 |
  | --- | --- | --- |
  | `PACKET_FLAG_SESSION` | -- | bit 63 |
  | `PACKET_FLAG_CONFIG` | bit 63 | bit 62 |
  | `PACKET_FLAG_KEY_FRAME` | bit 62 | bit 61 |

  Against 4.1, `protocol.go` reads a config packet as a keyframe, a keyframe as
  neither, and adds 2^61 microseconds to every keyframe PTS, because bit 61
  falls inside `ptsMask`. `send_codec_meta` is renamed `send_stream_meta`, and
  an unknown option only warns instead of failing, so it would launch cleanly
  and misparse in silence. Control opcodes 0-17 are unchanged; 18-22 are
  appended for camera, torch and resize. Migrating is three constants, the
  option rename, and a device run.
- **scrcpy is Apache 2.0 and the jar is redistributed.** The license is at
  `third_party/scrcpy/LICENSE` and the attribution in `THIRD_PARTY_NOTICES.md`.
  Nothing here may imply this is scrcpy or that Genymobile endorses it.
- **`webtransport-go` is pinned at v0.13.0.** Older versions break Safari
  (v0.9.0 rejects every CONNECT; v0.10.0 leaves `createBidirectionalStream()`
  hanging). v0.13.0 needs its flow-control limits and Safari 27's older
  settings key set by hand; `TestWebTransportServerIsFullyConfigured` asserts
  both.
- **`web/` has no build step.** Plain ES modules, served from `embed.FS`.
