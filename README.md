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

## Give your coding agent a phone

A coding agent can change your app without ever seeing it run. Loupe gives it
Android and iOS devices to install the build on, tap through and check,
several at once if you like. You watch in your browser, and touch the screen
to take over.

<p align="center">
  <img src="assets/two-phones.gif" alt="Loupe in a browser with an iPhone simulator and an Android emulator side by side. The agent types and sends the same chat message on both. A person clicks Take over on the iPhone, its banner changes to claude is waiting for you, and the agent sends another message on Android." width="720">
</p>

It runs on your Mac, with real devices, emulators and simulators, and works
with any agent that can use [MCP](docs/mcp.md), a [shell](docs/cli.md) or
[HTTP](docs/agent-api.md).

## Quick start

```sh
brew install bmcreations/tap/loupe
loupe setup
```

[`loupe setup`](docs/cli.md#check-an-install) starts Loupe in the background,
looks for the Android tools, iOS simulator support and Claude Code, and offers
to set up what's missing. It asks before each change. Then it opens Loupe in your
browser, signed in.

The browser lists the Android devices connected through adb and every emulator
and simulator you have installed. Open one to stream it, and Loupe boots it if
needed. Apple simulators need Xcode and the runtime for each platform.

For another agent, register `loupe mcp` as an MCP server.

Loupe also works with [physical iPhones and iPads](docs/ios.md#sign-simcap-with-a-team),
and you can [open it on your phone](docs/getting-started.md#3-open-it-on-your-phone).

## Use it from your editor or T3 Code

Your agent drives the device through `loupe mcp`, and you can watch it next to
your work:

- **T3 Code** opens the viewer in its browser panel, and takes flags into its
  threads ([setup](docs/getting-started.md#t3-code)).
- **VS Code** has an extension that shows the device in the side bar. Releases
  after v0.17.0 attach it as a `.vsix` with a SHA-256 checksum
  ([setup](docs/getting-started.md#vs-code),
  [extension guide](editors/vscode/README.md)).
- **[Claude Code](docs/getting-started.md#claude-code),
  [Claude Desktop](docs/getting-started.md#claude-desktop),
  [Codex](docs/getting-started.md#codex),
  [Antigravity](docs/getting-started.md#antigravity),
  [Cursor (now Grok Build)](docs/getting-started.md#cursor-now-grok-build)** and
  **[Windsurf (now Devin Desktop)](docs/getting-started.md#windsurf-now-devin-desktop)**
  connect over MCP. `loupe view -follow active -open` shows the device in your
  browser.

The editor extension, the viewer link and starting the server on demand are not
in v0.17.0 or earlier. Until a release has them,
[build from source](docs/getting-started.md#build-a-current-binary).

## Things to ask your agent

> Fix this bug, then use Loupe to show me it working on Android and iOS.

> Use Loupe to go through signup on a phone and a tablet at the same time.
> Send me a screenshot of anything that looks wrong.

> Use Loupe to reproduce this crash and send me the crash report.

## Work on the same device

<p align="center">
  <img src="assets/coop.svg" alt="Three views of the web client: the banner reads claude is driving with a Take over button while the agent's cursor sits on Sign in; a finger on the screen and the banner reads claude is waiting for you; a red box around part of the screen with the Flag for agent card open" width="100%">
</p>

You see the agent's cursor before it taps. Touch the screen and you're
driving, while the agent waits for you. To report a problem, draw a box around
it: the agent gets your [note, the screenshot and the UI tree](docs/flags.md).

Agents [claim a device](docs/agent-api.md) before they drive it, so two of them
don't fight over one.

## apksim or an emulator?

Google's Android simulator, apksim, runs a single Android 17 app natively on
the Mac, without an emulator. Loupe supports both, so pick per test:

- **apksim** for one app's own screens and flows.
- **An emulator or a phone** when the test needs Play Services, the camera,
  a second app, a deep link, the clipboard, or another Android version.

apksim is off by default. [Setting up apksim](docs/targets.md#setting-up-apksim)
covers turning it on, and
[its limitations](docs/agent-api.md#apksim-limitations) covers what it
can't do.

## What it does

- **Streams devices to a browser:** Android phones, emulators and simulators,
  [iOS, tvOS and watchOS simulators, iPhones and iPads](docs/ios.md), and devices on
  [your other machines](docs/remote-targets.md).
- **Gives you full control:** multi-touch, hardware buttons, your phone's own
  keyboard and [the clipboard](docs/targets.md#shared-clipboard).
- **Gives agents the UI tree**, input, app installs, screenshots, logs, crash
  reports, files and a fake camera image over [MCP tools](docs/mcp.md), CLI
  and [HTTP API](docs/agent-api.md).
- **Manages emulators and simulators:** [creates, boots, pauses and resets](docs/targets.md)
  AVDs, and runs iOS simulators with slim mode (~8.9 GB → ~2.8 GB), idle freeze
  with auto-thaw, idle shutdown, and APFS snapshots ([docs/ios.md](docs/ios.md)).
- **Records** a device to [MP4](docs/recording.md).
- **Works in CI:** GitHub Actions [link a PR to a device](action/README.md)
  running its APK, or [start a device on a hosted runner](docs/ci.md).
- **Runs extensions:** [liveswap](docs/getting-started.md#6-add-liveswap)
  swaps a code edit into a running debug app.
  [Metrobridge](docs/extensions.md#metro-react-native-logs) reads React Native
  logs and finds component definitions in Hermes development builds.
  Install it with `loupe ext add metro`.
  [Slipway](docs/getting-started.md#7-add-slipway) keeps iOS and Android
  builds on your Mac and gives you install links for your phone.
  You can also [write your own extension](docs/extensions.md).

## Security

Only your Mac can reach Loupe by default, and every request needs a token.
Anyone with that token can drive every device, so treat it like a password. To
let someone in, [share one device](docs/cli.md#share-one-device) for a set time
instead. [security.md](docs/security.md) covers what is protected and what isn't.

## Docs

- [Getting started](docs/getting-started.md): building from source, your phone,
  running as a service
- [CLI](docs/cli.md), [MCP](docs/mcp.md) and [HTTP API](docs/agent-api.md)
- [Waiting for a launched app](docs/agent-api.md#waiting-for-a-launched-app):
  the `ready` option on launch and install, and
  [what it means on each platform](docs/agent-api.md#waiting-for-a-launched-app)
- [Android](docs/targets.md) and [iOS](docs/ios.md) devices
- [Flags and settings](docs/running.md)
- [Everything else](docs/README.md)

## License

Apache 2.0. [Third-party notices](THIRD_PARTY_NOTICES.md) cover scrcpy-server,
which Loupe bundles, and trademarks.
