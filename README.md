<p align="center">
  <img src="assets/hero.svg" alt="Loupe. Give your coding agent a fleet of phones. Watch live in your browser. Tap to take over." width="100%">
</p>

<p align="center">
  <img src="https://img.shields.io/badge/macOS-111?style=flat-square&logo=apple&logoColor=white" alt="macOS">
  <img src="https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white" alt="Go 1.26">
  <img src="https://img.shields.io/badge/agents-MCP%20%7C%20CLI%20%7C%20HTTP-2DD4BF?style=flat-square" alt="MCP, CLI and HTTP for agents">
  <a href="https://github.com/bmcreations/loupe/actions/workflows/ci.yml"><img src="https://img.shields.io/github/actions/workflow/status/bmcreations/loupe/ci.yml?branch=main&style=flat-square&label=tests" alt="CI status"></a>
  <a href="https://github.com/bmcreations/loupe/releases/latest"><img src="https://img.shields.io/github/v/release/bmcreations/loupe?style=flat-square&label=release" alt="Latest release"></a>
  <img src="https://img.shields.io/badge/license-Apache%202.0-blue?style=flat-square" alt="Apache 2.0 license">
</p>

## The mobile device layer for AI agents

Loupe lets your coding agent test Android and iOS apps in parallel on real
devices, emulators and simulators. It runs on your Mac. Your agent can
install builds, tap buttons by name, read the UI tree and check for crashes
through [MCP](docs/mcp.md), the [CLI](docs/cli.md) or [HTTP](docs/agent-api.md).

Open any device in your browser to see where the agent is about to tap.
Touch the screen to take over, [flag a bug](docs/flags.md) for the agent
or [share a device](docs/cli.md#share-one-device) with a teammate.

## Quick start

```sh
brew install bmcreations/tap/loupe
brew services start loupe
open "http://localhost:18456/?token=$(cat ~/Library/Caches/loupe/token)"
```

The picker lists Android devices connected through adb and every installed
Android Virtual Device (AVD). Open one to stream it. Loupe boots the AVD
if needed.

To [connect your agent](#drive-it-from-a-shell-or-an-agent), use `loupe mcp`
as the server command in your MCP client. If you have two Android emulators,
try this prompt.

> Use Loupe to check both emulators in parallel. Open Settings on each,
> find the Android version and send me the two screenshots.

For iOS simulators, install simcap. It builds with your copy of Xcode.

```sh
brew install --HEAD bmcreations/tap/simcap && brew services restart loupe
```

For a physical iPhone or iPad, [sign simcap with your development team](docs/ios.md#sign-simcap-with-a-team).
By default, only your Mac can reach the server. To open Loupe in your
phone's browser, [set up TLS](docs/getting-started.md#3-open-it-on-your-phone).

## Work on the same device as your agent

<p align="center">
  <img src="assets/coop.svg" alt="Three views of the web client: the banner reads claude is driving with a Take over button while the agent's cursor sits on Sign in; a finger on the screen and the banner reads claude is waiting for you; a red box around part of the screen with the Flag for agent card open" width="100%">
</p>

Open a device in the browser while an agent drives it, and the web client
shows who has control and where the agent is about to tap.

1. **The agent claims the device.** A second agent gets `claimedBy` and picks
   another one.
2. **In the browser, you see its cursor before it taps.** The banner reads
   "claude is driving", and Take over gives you control. Between an agent's
   calls the cursor stays where it last acted for 20 seconds, dimmed.
3. **Touch the screen and you're driving.** The agent's input is refused with
   `humanHeld` and a retry time, and the banner reads "claude is waiting for
   you". Mark a device hands off to refuse agents entirely.
4. **Box what's wrong and send it.** Flag for agent sends your note, the
   screenshot and the UI tree. An interrupt stops the agent mid-task.

The cursor, the banner and Take over are only in the browser. An agent
working alone sees none of them: the CLI, MCP or HTTP just answers
`claimedBy` or `humanHeld`. Claims and the human hold are in
[docs/agent-api.md](docs/agent-api.md), flags and interrupts in
[docs/flags.md](docs/flags.md).

## Drive it from a shell or an agent

<p align="center">
  <img src="assets/cli.svg" alt="A terminal session: loupe targets lists devices, loupe ui finds the Sign in button's center, loupe tap taps it, and a second tap is refused with humanHeld while a person uses the device" width="100%">
</p>

Every command is also an MCP tool. Point Claude Code or any MCP client at
`loupe mcp` and it gets the same commands, with the same claims:

```sh
claude mcp add loupe -- loupe mcp
```

Claude Code can install it as a plugin instead, the only form a headless
session such as a T3 Code thread can receive flags through
([mcp.md](docs/mcp.md#setup)):

```sh
claude plugin marketplace add bmcreations/loupe
claude plugin install loupe@loupe
```

`tap` takes a node instead of a point: `loupe tap <target> --text "Sign in"`
finds it in the accessibility tree and taps its center, and `--id` and
`--desc` match the other fields. Two matches are refused with the candidates
rather than guessed at. Coordinates still work, in device pixels, the ones
`ui` reports in each node's `center`. `sequence` runs several steps in one
call, and stops at the first that fails. Drive from the accessibility tree
rather than from the video. `boot` starts a shut-down AVD or simulator, with
`--wait` for how long to wait (`0` returns at once), and `boot-status` reports
on an AVD boot still running.
[docs/cli.md](docs/cli.md) covers the commands, [docs/mcp.md](docs/mcp.md)
the tools, and [docs/agent-api.md](docs/agent-api.md) every HTTP route.

### Android simulators (apksim, opt-in)

An apksim simulator runs one Android 17 app natively on the Mac, with no
emulator. It is off until you turn it on, with `-apksim` or the `apksim`
setting, and then it needs an `android` CLI that lists the `apksim` command
(`apksimSupported` in `GET /api/android/cli`; checked against CLI
1.1.17205650). The engine pack is a separate download of about 280 MB, made
the first time a simulator starts, and takes about 590 MB on disk. Streaming needs two helpers, built with
`make apksim`; without them screenshots, input and the other agent calls
still work, and the row carries `noVideo`. The stream is encoded by a helper
that ships in this repo, so it needs no ffmpeg.

An agent reads what a simulator cannot do before it claims one. Each
`apksim:<name>` row in `GET /api/targets` (the `targets` tool in MCP) has a
`profile` (`phone`, `phone-small`, `foldable`, `tablet`, `tv` or `wear`) and
a `limitations` list, such as `noPlayServices`, `noCamera` and `singleApp`.
The calls a simulator cannot make, and a log read that is a dump only, are
listed in [targets.md](docs/targets.md#apksim-simulators) and
[agent-api.md](docs/agent-api.md#apksim-limitations).

## What it does

<p align="center">
  <img src="assets/pipeline.svg" alt="Android phones, Android emulators and iOS simulators feed one loupe binary; it streams to a browser and serves scripts and agents" width="100%">
</p>

**Streams devices**

- **Android phones over adb.** One plugged in later appears in the picker;
  one unplugged stays listed as missing, with the reason.
- **Every installed AVD**, booted or not. Opening one cold-boots cleanly
  (skipping automatic snapshots to avoid faulting full guest RAM); `-emulator-slim`
  caps guest RAM at 2048 MB, runs headless (`-no-window`), trims unused host
  subsystems, and disables non-essential consumer apps while keeping Play
  Services, Chrome, WebView, and 60 fps streaming intact. An idle emulator is
  paused after 5 minutes and shut down after 30. Save & Shut Down keeps what
  you installed for every later boot, Reset returns one to a clean state, and
  New device creates an AVD from the system images you have.
- **Android simulators (apksim)**, off by default. Each runs one Android 17
  app natively on the Mac, with no emulator. See
  [Android simulators](#android-simulators-apksim-opt-in).
- **iOS simulators** through [simcap](https://github.com/bmcreations/simcap).
  Physical iPhones and iPads over USB, and over Wi-Fi from iOS 27. See
  [docs/ios.md](docs/ios.md).
- **Devices on your other machines.** Add another loupe server as a peer
  and its targets join your picker. See
  [docs/remote-targets.md](docs/remote-targets.md).

**Feels like the device is in your hand**

- Video goes over WebTransport (HTTP/3), with WebSocket as a fallback.
  Adaptive bitrate lowers the encoder's rate when the link can't carry it
  and raises it again when the link recovers.
- Multi-touch, swipes, hardware buttons, and your phone's own keyboard.
- The clipboard works both ways, and can be shared across every open target
  and the Mac's pasteboard.
- Add it to the Home Screen and it runs full screen as an app.

**Lets agents work beside you**

- The accessibility tree with a precomputed `center` per node, tap by text,
  resource id or description, swipe, text, keys, waiting for a node, app launch, deep links, screenshots, APK and iOS app install, logs, crash
  reports, boot and shutdown. On a debuggable Compose app, each node names
  the composable that drew it, with its source line.
- `camera` points an AVD's, simulator's or iPhone's back camera at an
  image, so a scanner can be tested without holding a phone up to a screen.
- `pull` copies a file or folder to the Mac, read-only, such as a
  Macrobenchmark run's traces and JSON. On Android it reads what `adb pull`
  reads, plus a debuggable app's private data such as its databases, and on iOS a development app's container
  (`GET /api/files`, [agent-api.md](docs/agent-api.md)).
- Claims, the human hold and flags let you share a device with an agent. See
  [Work on the same device as your agent](#work-on-the-same-device-as-your-agent).
- **Recording** writes the encoder's output to an MP4, with no re-encode.

**Runs extensions**

- `loupe ext add <name>` takes an extension from loupe's index, fetches it
  at the commit the index pins, builds it and runs it, and starts it again
  each time loupe starts.
- [liveswap](https://github.com/bmcreations/liveswap) swaps a code edit into
  a debug app on a simulator, an emulator, a physical iPhone or an Android
  phone without a relaunch, and answers with a screenshot and the UI tree.
  See [docs/getting-started.md](docs/getting-started.md#6-add-liveswap).
- An extension is a separate program that loupe proxies under `/api/ext`,
  and it can draw overlays on a device.
  [docs/extensions.md](docs/extensions.md) covers writing one.

**Fits into your workflow**

- A GitHub Action installs a pull request's APK on a target and comments on
  the PR with a link that opens it. See [action/README.md](action/README.md).
- Another starts loupe and an Android emulator or iOS simulator on a
  GitHub-hosted runner, for tests and agents in CI. See
  [docs/ci.md](docs/ci.md).
- `loupe pair` gives a device its own session, which you can revoke without
  re-keying every other device.

## Security

Anyone who can reach the port can drive every device on it, so every
request needs the shared token or a paired session, and plain HTTP is
refused on anything but loopback. The token and every ordinary session have
full access. The one scoped credential is a share: `loupe share` gives one
device to a browser link and an agent token, for a set time, and ends when
the command does. [docs/security.md](docs/security.md) says what is
protected and what isn't.

## Build from source

```sh
git clone https://github.com/bmcreations/loupe && cd loupe
make build
./loupe -addr 127.0.0.1:8080 -synthetic -no-adb -no-simulators -no-ios-devices
```

Go is all it takes. The scrcpy-server jar is embedded and the web client has
no build step, so there is no scrcpy to install and no npm. The test
pattern needs ffmpeg; it should hold about 60 fps in the stats overlay
before you plug in a device. [docs/running.md](docs/running.md) lists every
flag.

## Docs

| Doc | For |
| --- | --- |
| [getting-started.md](docs/getting-started.md) | From an install to a phone, a service and an agent |
| [cli.md](docs/cli.md) | `loupe <command>`, claims between commands |
| [mcp.md](docs/mcp.md) | `loupe mcp` and pushing flags into Claude Code |
| [agent-api.md](docs/agent-api.md) | Every `/api/*` route, claims and the human hold |
| [targets.md](docs/targets.md) | AVDs, Android devices, the phone keyboard, the clipboard, device frames |
| [ios.md](docs/ios.md) | iOS simulators and physical iPhones |
| [running.md](docs/running.md) | Every flag, the settings file, the stats overlay, tests |
| [security.md](docs/security.md) | The token, TLS, pairing and sessions |

[docs/README.md](docs/README.md) indexes the rest: architecture, the wire
protocol, flags, recording, extensions and notes for working on the code.

## Licensing

loupe is Apache 2.0. It embeds and redistributes the scrcpy-server jar,
which is also Apache 2.0; `third_party/scrcpy/LICENSE` and
`THIRD_PARTY_NOTICES.md` carry that text and the upstream attribution.
Section 6 grants no trademark rights: nothing here may imply this is scrcpy
or that Genymobile endorses it.

simcap, the iOS helper, is also Apache 2.0 and lives in its own repo,
[bmcreations/simcap](https://github.com/bmcreations/simcap). It calls
private frameworks from your own Xcode install; [docs/ios.md](docs/ios.md)
says which, and what that means for an Xcode update.

iPhone, iPad, Mac, macOS and Xcode are trademarks of Apple Inc. loupe is
not affiliated with Apple.
