---
name: loupe-probes
description: Use when verifying loupe end to end without a browser or phone: wtprobe, overlaptest, rotprobe/touchrotprobe, simprobe, kbprobe, nativeprobe, jitter replay, or the page layout self-check. Covers which probe answers which question and how to run it.
---

## Verification discipline

Server-side WebTransport is proven with **`cmd/wtprobe`**, a native Go client,
not inferred from a browser. When a browser and a server disagree, run the probe:

```sh
go run ./cmd/wtprobe "https://100.64.0.10:18456/wt?target=synthetic"
```

`cmd/overlaptest` is the same idea for the relaunch path. It opens a second
scrcpy server against a real device while the first is still streaming, then
closes the first, which is the one part of the swap that fakes cannot exercise:

```sh
go run ./cmd/overlaptest ACME00000000001
```

`cmd/rotprobe` and `cmd/touchrotprobe` are the pair for rotation. The first
reports what the stream does across a rotation -- whether it ends, whether the
codec meta is resent, and what each parameter set's SPS decodes to. The second
answers the only question that matters for input, by sending a touch with the
stale size and then with the live one and reading scrcpy's own verdict:

```sh
go run ./cmd/touchrotprobe emulator-5554
```

It raises the server's log level to verbose through `scrcpy.Config.LogLevel`,
because the rejection is logged at VERBOSE and is silent otherwise. Point
neither of them at a device someone is using -- they rotate it.

`cmd/simprobe` is the one for iOS simulators. It runs `simcap`, our own
Swift helper that reads the simulator framebuffer through CoreSimulator and
encodes it with VideoToolbox, and reads the output with the scrcpy parser, so
a pass means the bytes are already in the shape the session consumes:

```sh
make simcap
go run ./cmd/simprobe -animate <udid>
```

simcap is kept apart
from `make build` because the frameworks it opens are private and move with
Xcode -- SimulatorKit is under `Contents/SharedFrameworks` in Xcode 27, not
`Developer/Library/PrivateFrameworks`.

Measured on an iPhone 17 simulator, iOS 27.0, 1206x2622: first frame 625-790ms
after launch, 59-60fps under motion with arrival p50 16.7ms and p90 18.3ms, a
keyframe every second and 14-21ms after a `TYPE_RESET_VIDEO` byte, and exit in
under 10ms when stdin closes. A static screen still gets a frame out at
startup and a keyframe a second, from an idle floor that re-encodes an
unchanged screen once a second.

`-setbitrate bps` sends simcap's live bitrate command at the halfway point,
and the `kbps/second` line shows whether the encoder followed it.

`-animate` uses a CSS transform, not a `requestAnimationFrame` loop: rAF
painted at 6-7fps in the simulator's Safari, and a probe driven by it measures
the page. Point it at a simulator nobody is using -- it opens Safari.

`cmd/kbprobe` attaches the Android hardware keyboard through its own
session and types, saving a screenshot at each step (with it attached,
Gboard's `mInputShown` still reads true, so only a picture says whether it
went down). `-seq 'text:hi,key:67'` sends steps back to back and prints the
focused field, which is how the ordering above was measured. It types into
whatever has focus.

`wtprobe -tap x,y` sends one tap in stream pixels after the first frame, which
checks a target's viewer input path without a browser. It drives the target.

`wtprobe -dump file` writes each frame's arrival, PTS and flags, and
`node web/jitter.replay.mjs file [jitter.js] [interactive]` replays them
through a jitter buffer on a 60Hz grid and reports how long frames waited to
be drawn. That is the number a user feels as lag, and a browser cannot give it
for two versions of the buffer on the same arrivals -- or at all when its pane
is hidden, since a hidden page does not paint. The client now reports it live
as `holdMs` beside `bufferMs`, because the two disagreed by 50ms before the
clock followed the transit floor.



A healthy synthetic run reports a few hundred frames, a keyframe every second,
and a first frame starting `00 00 00 01 67`. Point it at the address the phone
uses. Loopback has a 16KB MTU and will hide anything the path cannot carry,
which is how trap 11 stayed invisible.

The client reports what only it can know (decode rate, render rate, rtt as the
phone measures it) and the server joins it with its own counters into one trace
record per second. Read `loupe-trace.jsonl`, do not read numbers off a phone.

Layout is checked the same way, by asking the page rather than reading a
screenshot. `window.__loupeLayoutCheck()` returns an array of violations, and
`[]` means the page is laid out correctly. Its rules: with a skin
frame shown, the mask rect equals the screen rect to the pixel (trap 40); the
screen fits inside the stage on both axes (trap 18); the screen does not
intersect the nav row, the overflow corner or a half-height inspect sheet; the
nav row sits on the side the handedness setting names; the control, clipboard
and record banners (`.recBanner`) cover neither the top bar nor the
immersive handle, and float over the top of the device, since `#stage`
keeps no slot for them; and in immersive mode no control or
bezel is shown and the screen is a contain fit centred on the stage. Docked (`html.docked`, a window 900px or wider), the picker is pinned on the
left and Tools on the right, each `min(360px, 28vw)` wide, with no open or
close: neither panel may intersect the screen, the nav row and overflow
corner may not sit under a panel, the hand side is judged against the
midline between the panels' inner edges, Inspect takes Tools' slot, and
immersive hides both. Those rules were run in Playwright against a spare
server at 1440, 1024 and 900 wide, right-handed at 900, and back to phone
width; not in Safari or on an iPad. `window.__loupeLayout()` returns the rects it read.
The rules live in `web/livecheck.js` and are pure, with a node test, because
`app.js` has no harness (trap 21).

A device-shell probe that runs under `run-as` (`internal/target/android/devicefile.go`)
relies on what toybox and mksh do as the app, which is not what they do as
the shell user. Before writing one, run each command it uses under `run-as`
on the oldest and newest API the device check covers (Pixel_6_API_29 and
Pixel_9_API_37), and stub the measured behaviour in the real-shell test, not
the expected one. On API 37 `/data/user/0` is a bind mount and `readlink -f`
and `-m` both fail under `run-as`; the stub that assumed otherwise passed
while the device failed (trap 70).


## Simulator tree health

Before blaming loupe for a sim drop, tap or `/api/ui` failure on a test app,
dump simcap's tree for that app and for Settings:

```sh
{ echo ui; sleep 2; } | .build/simcap <udid> -input | head -c 160
```

An app root of `{"frame":[0,0,0,0],"role":"AXApplication"}` with no children,
while Settings dumps fine, means that app's accessibility is broken: stop and
fix or replace the test app. No loupe change can be judged on it.

A change to what the tree reports as visible or occluded is judged at its
container's edges, not in the middle. Before the PR, run match taps scrolled
and unscrolled: a node centred just inside each edge must open, and one
centred just outside must answer `noMatch`. Then scan every saved reply for a
node that is not occluded but has its centre outside its container. simcap#17
first passed on one mid-page tap, while a link centred between the page and
Safari's toolbar read as visible and its tap did nothing.

## Spare server

Test changes against a spare server, never the launchd one. Start it with a
token, never `-no-auth`, and only on loopback:

```sh
go build -o /tmp/loupe-spare/loupe ./cmd/loupe
/tmp/loupe-spare/loupe -addr 127.0.0.1:18998 -token spare -no-ios-devices -no-simulators \
  -config /tmp/loupe-spare/cfg.json > /tmp/loupe-spare/log.txt 2>&1 &
```

Check the log for `bind: address already in use` before trusting any answer:
a leftover server on the port will answer instead. It is stopped only when
the port shows nothing; report it stopped after this prints `free`, not
after the kill:

```sh
pkill -f '/tmp/loupe-spare/loupe -addr 127.0.0.1:18998'
lsof -nP -iTCP:18998 -sTCP:LISTEN || echo free
```

## Relayed-link rig

`scripts/relayed-rig.sh` reproduces a viewer on a relayed, spiky WebSocket
link (Tailscale DERP over hotel wifi) next to one on loopback. It starts a
spare server on the synthetic target, `cmd/linkshaper -shape-tcp` in front of
it, and two `cmd/wsprobe` viewers, then stops each by the PID it started:

```sh
scripts/relayed-rig.sh -o /path/run1 -for 120            # A direct, B shaped
scripts/relayed-rig.sh -o /path/run2 -for 120 -unshaped  # control
scripts/relayed-rig.sh -o /path/run1b -for 120 -no-a     # B alone
scripts/relayed-rig.sh -report /path/run1                # tables from saved files
```

- `linkshaper -shape-tcp` applies a plan to TCP: `delay`, `jitter`, `rate`,
  plus `spike=`, `spikelen=`, `spikeevery=` (seeded, each spike logged) and
  `window=` (bytes in flight). TCP cannot drop, so `loss` is refused and a
  spike stalls the stream in order. `-src IP` dials the server from a LAN
  address so the server judges the viewer remote.
- `wsprobe` sends what `web/` sends: acks, a ping every 500 ms, an EWMA
  `rttMs`, and `decFps` as frames it received (it does not decode). It writes
  one JSON line a second with frames, keyframes, `now - sentAt` delay and
  the longest gap. Same Mac as the server, so the delay is real one-way.
- Synthetic ignores keyframe requests, so each wait for a key runs to the
  next one-second keyframe and `awaitKey` sheds read high. Compare against an
  emulator before quoting keyframe counts.
