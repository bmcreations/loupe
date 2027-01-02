# Getting started

From a clone to a device streaming on your phone, then running as a
service, then driven by an agent. Each step works before the next one
starts, so stop at the first that fails.

## What you need

- **A Mac.** The Windows binary from `make dist` compiles, but running
  loupe on Windows is not supported. iOS simulators, the launchd service and
  keeping the Mac awake are macOS only.
- **Go 1.26**, per `go.mod`. Nothing else is needed to build: the
  scrcpy-server jar and the Compose inspector agent are embedded, and the
  web client has no build step.
- **adb** for Android devices, and the Android emulator for AVDs. loupe
  finds the SDK through `ANDROID_HOME`, `ANDROID_SDK_ROOT`, then
  `~/Library/Android/sdk`.
- **Xcode with an iOS simulator runtime**, for simulators. loupe is
  developed against Xcode 27.
- **ffmpeg**, only for the `-synthetic` test pattern in step 1.
- **A TLS certificate the phone trusts**, to reach loupe from another
  device. A tailnet is the easy way; see step 3.

## Homebrew or a clone

```sh
brew install bmcreations/tap/loupe
brew install --HEAD bmcreations/tap/simcap   # only for iOS simulators
```

That installs `loupe` and, if you want it, simcap on your PATH, so every
`./loupe` below is `loupe`. `brew services start loupe` runs
`loupe -addr 127.0.0.1:18456` under launchd and logs to
`$(brew --prefix)/var/log/loupe.log`. That is loopback only, in plain HTTP:
enough for this Mac's browser, Handset and agents, but not a phone. To reach
it from a phone, run it as step 4 does, with a certificate on `:18456`. The steps below build from a clone,
which is what you want to change loupe itself or to sign simcap for a
physical iPhone.

## 1. Build it and check the client

```sh
git clone https://github.com/bmcreations/loupe
cd loupe
make build
./loupe -addr 127.0.0.1:8080 -synthetic -no-adb -no-simulators -no-ios-devices
```

Open the link the server prints; it carries the access token. You should
see a moving test pattern with a stats overlay at about 60 fps. That
exercises the browser's decoder and the transport with no device involved.
If it does not hold 60 fps, nothing on the device side will fix it.

## 2. Stream a real device

```sh
adb devices          # the device must be listed and authorized
./loupe -addr 127.0.0.1:8080
```

Phones are picked up live, so one plugged in later appears in the picker.
Every installed AVD is listed too, as `avd:<name>`, and opening one boots
it. loupe boots emulators with `-gpu host` by default, the only GPU mode
that reaches 60 fps. You don't need scrcpy installed, because loupe pushes
its own copy of the server jar on every launch.

For iOS simulators, build the helper once and restart. It needs Xcode:

```sh
make simcap          # clones bmcreations/simcap and builds it into .build/simcap
```

loupe uses `.build/simcap` when it runs from the checkout, and otherwise
the `simcap` on PATH, which is where the Homebrew formula puts it. Every
available simulator then appears as `sim:<udid>`, booted or not.
Physical iPhones work over USB, and over Wi-Fi from iOS 27; see [ios.md](ios.md).

## 3. Open it on your phone

Without TLS, loupe binds loopback only, so another device can't reach it.
It refuses any other address rather than send the token in the clear.

With Tailscale, turn on HTTPS certificates in the tailnet's admin console,
then issue a certificate for the Mac's tailnet name in the repo root and
serve on it:

```sh
tailscale cert my-mac.tailnet-0000.ts.net
./loupe -addr :18456 \
  -tls-cert "$PWD/my-mac.tailnet-0000.ts.net.crt" \
  -tls-key "$PWD/my-mac.tailnet-0000.ts.net.key"
```

Any certificate the phone trusts works the same way. loupe serves TLS
itself rather than behind a proxy, because the video goes over HTTP/3
(WebTransport), which needs UDP as well as TCP on the port. A proxy that
only carries TCP, such as `tailscale serve`, can't carry it.

In a terminal, the server prints a link and a QR code for the phone. Open
it once in Safari. The link sets a cookie and strips the token from the
address. To keep it, add it to the Home Screen: the installed app carries
its own credential and opens full screen.

## 4. Run it as a service

```sh
make agent-install     # write the LaunchAgent and start it
make agent-status      # state, pid, last exit
make agent-log         # tail loupe-run.log
make build             # the deploy: the supervisor restarts onto the new binary
make agent-uninstall   # stop it and remove the plist
```

The service runs `loupe-supervisor.sh` on port 18456 with TLS. Do step 3's
`tailscale cert` first: the supervisor uses the `*.ts.net.crt` it left in
the repo root, or the name in `LOUPE_TS_HOSTNAME`, and reissues the
certificate with `tailscale cert` when it is 30 days old. It restarts
the server after a crash and onto every new build, so from then on
`make build` is the deploy step. It also runs `-synthetic`, so the test
pattern is always there. A host reached some other way needs its own
certificate and TCP and UDP open on the port; see
[architecture.md](architecture.md#running-it).

`make agent-install` leaves another loupe alone. It stops before building
when another loupe is listening on 18456 (Loupe.app, a Homebrew service,
another agent), or when a checkout's supervisor is set up under
`dev.bmcreations.loupe`, the label Loupe.app now uses; it says which. The
supervisor starts nothing while another loupe holds the port, and starts the
server once the port is free.

Under launchd the run log never holds the token. Read it from
`~/Library/Caches/loupe/token`, or fetch the phone link with
that token from `GET /api/handoff`. While anyone is watching, loupe keeps the Mac from
idle-sleeping ([Sleep](architecture.md#sleep)). Closing a MacBook's lid still
sleeps it.

## 5. Connect an agent

An agent reaches loupe through `loupe mcp`. [Build a current binary](#build-a-current-binary),
then follow the steps for your app: [T3 Code](#t3-code),
[Claude Code](#claude-code), [Claude Desktop](#claude-desktop),
[Codex](#codex), [Antigravity](#antigravity),
[Cursor](#cursor-now-grok-build), [Windsurf](#windsurf-now-devin-desktop) or
[VS Code](#vs-code).

### Build a current binary

v0.17.0 and earlier releases have no `loupe start`, don't start a server from
`loupe mcp`, and have neither the `view` tool nor the VS Code extension. For
those, build from the clone to a path outside it. The build replaces any file
already at that path, so check `ls -l ~/.local/bin/loupe` first.

If you already have Homebrew's `loupe`, Loupe.app, or `make agent-install`, read
[When another loupe is installed](#when-another-loupe-is-installed) before
running `loupe start`.

```sh
go build -o ~/.local/bin/loupe ./cmd/loupe
~/.local/bin/loupe start    # starts a server if none is running
~/.local/bin/loupe setup
```

Run `loupe start` first: `loupe setup` starts only the Homebrew service, not a
source build. [`loupe setup`](cli.md#check-an-install) asks before each change,
registers the binary you ran it from for Codex and VS Code, installs the
Claude Code plugin, and ignores what you haven't installed.
The message from `loupe start` suggests `brew services start loupe`; skip it,
because that runs the Homebrew release.

#### When another loupe is installed

`loupe start`, `loupe mcp` and the extension's **Start Loupe** button leave a
server that already answers on 18456 in place. If none answers, they start a
loaded `dev.bmcreations.loupe` launchd job (Loupe.app or `make agent-install`),
or else an installed Homebrew formula, even one whose service is stopped. Only
without either do they start the binary they were run from.

To use the source build and keep the other install, stop its server if it is
running (`brew services stop loupe`, or
`launchctl bootout gui/$(id -u)/dev.bmcreations.loupe` until the job is next
loaded). Then run the build in a terminal you leave open:

```sh
~/.local/bin/loupe -addr 127.0.0.1:18456
```

Which binary an app runs for MCP is a separate choice:

- A config entry that names a path runs that binary. `loupe setup` registers
  the binary you ran it from with Codex and VS Code.
- The Claude Code plugin, including the one `loupe setup` installs, and the
  VS Code extension take the first binary they find: `$LOUPE_BIN`,
  Handset.app's, `loupe` on `PATH`, `~/.local/bin/loupe`, then Homebrew's and
  `/usr/local/bin`. To pick the source build, set `LOUPE_BIN` to its absolute
  path in the environment the app starts in.

`LOUPE_BIN` doesn't change which service gets started.

#### iOS simulators

A server started in the background runs in `~/Library/Logs/loupe`, so it can't
see a clone's `.build/simcap`. It needs `simcap` on its `PATH`
(`brew install --HEAD bmcreations/tap/simcap`). Check that `command -v simcap`
prints a path, then run `loupe start` from that terminal before you open the
agent app: an app opened from the Dock may not have Homebrew on its `PATH`. A
server that was already running needs a restart.

#### Update

Run `git pull` and the `go build` line again, then restart the server. If it
runs in your terminal, press Ctrl-C and run the same command. If `loupe start`
left it in the background, find its process ID and command:

```sh
lsof -nP -iTCP:18456 -sTCP:LISTEN    # note the PID
ps -p 12345 -o command=              # put that PID in place of 12345
```

Continue only if the command is exactly
`/Users/you/.local/bin/loupe -addr 127.0.0.1:18456`. Anything else is another
server: stop it the way it was started. Restarting ends open streams.

```sh
kill 12345
ps -p 12345 -o command=              # repeat until this prints nothing
~/.local/bin/loupe start
```

In the config files below, replace `/Users/you` with your home directory.
Apps don't expand `~` there.

### T3 Code

Add the server in **Settings → Tools**, or under `mcpServers` in
`~/.t3/userdata/settings.json`:

```json
{
  "mcpServers": {
    "loupe": { "command": "/Users/you/.local/bin/loupe", "args": ["mcp"] }
  }
}
```

Agent sessions get it when they next start
([T3's MCP docs](https://github.com/pingdotgg/t3code/blob/main/docs/user/tools.md)).
`loupe setup` doesn't edit T3 Code's settings; it suggests the Claude Code
plugin or `codex mcp add`. For a Claude thread, you can use the
[plugin](#claude-code) instead of this entry. Don't use both.

To watch the device, ask the agent to open loupe in the browser panel. It calls
`view`, which returns a sign-in link good once, for two minutes, and opens it
with `preview_open`. From a plain HTTP server the link is a loopback address,
so the panel has to run on the Mac that runs loupe. From a TLS server whose
certificate doesn't cover `localhost`, the link names the certificate's
hostname, which has to resolve to that Mac from where the panel runs.

To send flags from the viewer to T3 threads, set `t3Projects`
([Sending to T3 Code](flags.md#sending-to-t3-code)). A Claude thread can also
receive them through the plugin's [channel](mcp.md#flags-over-channels).

### Claude Code

```sh
claude plugin marketplace add bmcreations/loupe
claude plugin install loupe@loupe
```

`loupe setup` asks `Connect it now?` and runs the same two commands. Start a
new session afterwards. To register the binary directly instead:

```sh
claude mcp add --scope user loupe -- ~/.local/bin/loupe mcp
```

Use one or the other; with both, every tool is listed twice. Only the plugin
can receive flags in a headless session ([mcp.md](mcp.md#setup)).

### Claude Desktop

Open **Settings → Developer → Edit Config**, which opens
`~/Library/Application Support/Claude/claude_desktop_config.json`. Add loupe
under `mcpServers`, beside any servers already there:

```json
{
  "mcpServers": {
    "loupe": { "command": "/Users/you/.local/bin/loupe", "args": ["mcp"] }
  }
}
```

Quit Claude Desktop completely and open it again. It asks you to approve tool
calls. `loupe setup` prints this entry and leaves the file to you.

### Codex

```sh
codex mcp add loupe -- ~/.local/bin/loupe mcp
```

`loupe setup` asks `Connect Codex?` and runs this when the `codex` command is
on `PATH`; with only the app, it prints the entry instead. Without the command,
add it to `~/.codex/config.toml`:

```toml
[mcp_servers.loupe]
command = "/Users/you/.local/bin/loupe"
args = ["mcp"]
```

The ChatGPT desktop app, Codex CLI and the Codex IDE extension share that file.
Restart the one you use.

### Antigravity

With the Antigravity CLI:

```sh
agy mcp add loupe ~/.local/bin/loupe mcp
```

Without it, add the [Claude Desktop entry](#claude-desktop) to
`~/.gemini/config/mcp_config.json`. `loupe setup` prints it only when it finds
the `antigravity` command or Antigravity.app; `agy` alone doesn't count. In the
CLI,
`/mcp` reloads the config and shows whether loupe connected.

### Cursor (now Grok Build)

Add the [Claude Desktop entry](#claude-desktop) to `~/.cursor/mcp.json`, or to
`.cursor/mcp.json` for one project. `loupe setup` prints it under `Cursor` only
when it finds the `cursor` command or Cursor.app, so Grok Build alone isn't
detected. The agent asks for approval before it uses a tool.

For the screen beside your code, install the
[extension](#vs-code) with **Extensions: Install from VSIX…**. It has not been
tested in Grok Build.

### Windsurf (now Devin Desktop)

Add the [Claude Desktop entry](#claude-desktop) to
`~/.config/devin/mcp_config.json`, or to `.devin/mcp_config.json` for one
project. In the Agents window, **Customize → MCPs** lists it. `loupe setup`
still names Windsurf and its Cascade menu; use the paths here instead. Devin
asks for approval before each MCP tool unless you allow it.

The [extension](#vs-code) has not been tested in Devin Desktop.

### VS Code

Register the server:

```sh
code --add-mcp "{\"name\":\"loupe\",\"command\":\"$HOME/.local/bin/loupe\",\"args\":[\"mcp\"]}"
```

`loupe setup` asks `Connect VS Code?` and runs this when `code` is on `PATH`.
Without it, run **MCP: Open User Configuration** and add:

```json
{
  "servers": {
    "loupe": { "type": "stdio", "command": "/Users/you/.local/bin/loupe", "args": ["mcp"] }
  }
}
```

Approve the server when VS Code asks.

The extension shows the device your agent is using in the secondary side bar.
It is a viewer: it doesn't register the MCP server.

Releases after v0.17.0 attach it as `loupe-vscode-<version>.vsix`, with its
SHA-256 in `loupe-vscode-<version>.vsix.sha256`. Download both from
[GitHub releases](https://github.com/bmcreations/loupe/releases), then check and
install the file:

```sh
cd ~/Downloads
version=X.Y.Z    # the release you downloaded, without the v
shasum -a 256 -c "loupe-vscode-$version.vsix.sha256" &&
  code --install-extension "loupe-vscode-$version.vsix"
```

To package it from a clone instead, with Node.js 22 or later:

```sh
(cd editors/vscode && npx -y @vscode/vsce package --no-dependencies -o ~/Downloads/loupe.vsix)
code --install-extension ~/Downloads/loupe.vsix
```

Without the `code` command, run **Extensions: Install from VSIX…** and pick the
file. Open the **Loupe** view's **Device** section, and press **Start Loupe**
if no server is running. The view asks you to update loupe when the running server is too old for it. The
`loupe.follow` setting picks which device it shows: `active`, or
`session:<id>` for one agent's.

The extension tries `https://localhost:18456`, then `http://127.0.0.1:18456`,
and verifies TLS certificates. If your server's certificate names another host,
such as a `ts.net` one, set `loupe.url` to `https://<that host>:18456`.
**Start Loupe** starts only a loopback server, so start that one yourself.

### What the agent can do

The agent then has tools to list targets, read the UI tree, take
screenshots, tap, swipe, type, launch apps, read logs and crashes, and
install APKs and iOS builds. It claims a device before it drives one, and a person's input
on the same device holds the agent off for five seconds. Without MCP, the
same routes are plain HTTP:

```sh
curl -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  "https://my-mac.tailnet-0000.ts.net:18456/api/ui?target=avd:Pixel_10&interactive=1"
```

[agent-api.md](agent-api.md) lists every route, and [mcp.md](mcp.md)
covers the MCP server.

## 6. Add liveswap

[liveswap](https://github.com/bmcreations/liveswap) swaps a code edit into a
debug app running on a simulator, an emulator or a physical iPhone, without
a relaunch, and answers with a screenshot and the UI tree. It runs as a
loupe extension:

```sh
loupe ext add liveswap
```

loupe fetches liveswap at the commit its index pins, builds it, starts it,
and starts it again each time loupe starts. The build needs Go 1.26 and
Python 3. For iOS, liveswap also needs Xcode with the simulator SDK, and
`xcodegen` for an app that has only a `project.yml`. On a physical iPhone
the app must be development-signed, and this Mac needs an Apple Development
identity for the team that signed it. For Android it needs
JDK 21 and an Android SDK with build-tools and the NDK, and the app must be
debuggable. Run `ext add` from a shell where `JAVA_HOME` and `ANDROID_HOME`
are set: it passes them and `PATH` to liveswap, which would otherwise get
launchd's environment ([extensions.md](extensions.md#managed-extensions)).

From then on, every launch through loupe loads liveswap into the app, with
nothing extra on the launch, and the answer lists it under `with`. To launch
one app without it, add `-with none`, and the answer has no `with`:

```sh
loupe launch sim:<udid> run.handset.porchlight              # loads liveswap
loupe launch sim:<udid> run.handset.porchlight -with none   # doesn't
```

A launch that leaves out `-with` loads liveswap only when it starts the app.
On a physical iPhone a launch of a running app without `-relaunch` brings it
to the front without liveswap; `-relaunch`, or `-with liveswap`, restarts
the app with it. liveswap's
[limits](https://github.com/bmcreations/liveswap/blob/main/docs/limits.md)
list what else differs on a phone.

```sh
loupe launch ios:<udid> run.handset.porchlight -with liveswap
```

After an edit, call `apply` from the app's project directory. `ext call`
sends the directory it runs in, and liveswap builds that project:

```sh
cd ~/src/porchlight/swiftui
loupe ext call liveswap 'apply?target=sim:<udid>' -method POST
```

The answer carries the UI tree in `ui` and a screenshot. The first iOS
apply rebuilds and relaunches the app with liveswap's Swift flags and
answers `"fallback": "bootstrap"`; later applies swap the edit in place.
An agent makes the same call with the `call_extension` tool, which sends no
directory, so the path names the project:
`apply?target=sim:<udid>&project=/abs/path/to/app`.

`loupe ext remove liveswap` stops it and deletes loupe's copy. liveswap's
README covers which edits it can swap and what each answer means.

## 7. Add Slipway

[Slipway](https://github.com/bmcreations/slipway) stores iOS and Android
builds on your Mac. For install links, put the Mac and phone on the same
Tailscale network and start loupe with absolute paths to the certificate
and key as in [step 3](#3-open-it-on-your-phone). Slipway uses that pair
to serve links on the Mac's tailnet address on port 18471.

If you already run `slipway serve`, follow the
[migration steps](https://github.com/bmcreations/slipway/blob/main/docs/loupe.md#moving-from-standalone)
first. Both copies use the same data directory.

```sh
loupe ext add slipway
```

Open **Builds** in loupe's drawer. If port 18470 is busy, loupe picks
another API port and keeps it. In that case, export the `SLIPWAY_SERVER`
value shown on **Builds** in your shell.

The extension starts the server. For the shell commands, run
`go install ./cmd/slipway` in a Slipway checkout and make sure `slipway`
is on your `PATH`.

### Your first build

Add a [`.slipway.json` build recipe](https://github.com/bmcreations/slipway/blob/main/docs/config.md)
to your app's repository. From the directory containing that file, allow
Slipway to run jobs for the project and restart it to read the change.

```sh
slipway projects add .
loupe ext add slipway
```

Slipway refuses jobs until you add a project. You can also build in your
shell and upload the result with one command.

```sh
slipway build ios     # or slipway build android
```

Open the printed link on your phone. If install links are off, **Builds**
shows why and still lists the upload. Removing the extension with
`loupe ext remove slipway` leaves your builds in place.

## Next

- [running.md](running.md): every flag, the settings file, and how to read
  the stats overlay.
- [targets.md](targets.md): AVD lifecycle, the phone keyboard, the
  clipboard, device frames.
- [security.md](security.md): what the token protects, and pairing a
  device with its own revocable session.
