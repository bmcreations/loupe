# Getting started

From a clone to a device streaming on your phone, then running as a
service, then driven by an agent. Each step works before the next one
starts, so stop at the first that fails.

## What you need

- **A Mac, or a Linux host for Android only** ([On Linux](#on-linux)).
  iOS simulators and iPhones need a Mac. The Windows binary from
  `make dist` compiles, but running loupe on Windows is not supported.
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
./loupe -addr 127.0.0.1:8080 -synthetic -no-devices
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
  -tls-cert my-mac.tailnet-0000.ts.net.crt \
  -tls-key my-mac.tailnet-0000.ts.net.key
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

Under launchd the run log never holds the token. Read it from
`~/Library/Caches/loupe/token`, or fetch the phone link with
`GET /api/handoff`. While anyone is watching, loupe keeps the Mac from
idle-sleeping ([Sleep](architecture.md#sleep)). Closing a MacBook's lid still
sleeps it.

## 5. Connect an agent

```sh
cp loupe ~/.local/bin/loupe          # a copy, so make build can replace ./loupe
claude mcp add loupe -- ~/.local/bin/loupe mcp
```

Or install the loupe plugin instead ([mcp.md](mcp.md#plugin)), which a T3
Code thread needs to receive flags.

The agent then has tools to list targets, read the UI tree, take
screenshots, tap, swipe, type, launch apps, read logs and crashes, and
install APKs. It claims a device before it drives one, and a person's input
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
one app without it, add `-with none`:

```sh
loupe launch sim:<udid> run.handset.porchlight              # loads liveswap
loupe launch sim:<udid> run.handset.porchlight -with none   # doesn't
```

A launch that leaves out `-with` loads liveswap only when it starts the app.
On a physical iPhone a launch of a running app without `relaunch` brings it
to the front without liveswap; `relaunch`, or naming liveswap, restarts the
app with it. liveswap's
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

## On Linux

loupe runs on Linux for Android phones and AVDs. iOS needs a Mac
([#116](https://github.com/bmcreations/loupe/issues/116)). The steps above
hold, with these differences:

- **The SDK.** loupe looks in `ANDROID_HOME`, `ANDROID_SDK_ROOT`, then
  `~/Android/Sdk`, and finds adb on PATH. Google ships the emulator for
  x86_64 Linux only, and it needs KVM: your user must be able to open
  `/dev/kvm`, usually through the `kvm` group.
- **No display.** With neither `DISPLAY` nor `WAYLAND_DISPLAY` set, as on a
  server or under the service, loupe boots emulators with
  `-gpu swiftshader_indirect` and `QT_QPA_PLATFORM=offscreen`. On a GitHub
  ubuntu-latest runner, the emulator's default window system exited at once
  there, and `-gpu host` failed with "Could not initialize emulated
  framebuffer". swiftshader renders on the CPU. An explicit `-gpu` still
  wins.
- **Step 3.** `tailscale cert` run as your own user needs
  `sudo tailscale set --operator=$USER` once; tailscaled otherwise answers
  "Access denied".
- **Step 4.** `make agent-install` writes a systemd user unit,
  `~/.config/systemd/user/loupe.service`, from `systemd/loupe.service` and
  starts it, and the other `make agent-*` targets drive it through
  `systemctl --user`. A user unit stops when you log out and does not start
  at boot unless linger is on: `sudo loginctl enable-linger $USER`. The unit
  puts `~/Android/Sdk/platform-tools` on PATH. For an SDK elsewhere, or to
  give the server a display, run `systemctl --user edit loupe` and set
  `ANDROID_HOME`, `PATH` or `DISPLAY` there. The token is in
  `~/.cache/loupe/token`.
- **Emulators outlive a restart.** The unit stops only the supervisor
  (`KillMode=process`), so an emulator stays up across `make agent-restart`
  as it does under launchd. `make agent-uninstall` leaves running emulators
  up too. The journal names each emulator process as "remains running" after
  a stop and "Found left-over process" at the next start, with a hint about
  unclean termination; with this mode both are expected.
- **Sleep.** loupe asks logind not to sleep while anyone is watching
  ([Sleep](architecture.md#sleep)). On Ubuntu 26.04, polkit 127's stock
  policy for that lock, `org.freedesktop.login1.inhibit-block-sleep`, says
  `yes` to active and inactive sessions and `auth_admin_keep` to anything
  else. The unit runs in no session, so polkit refused it there unless the
  same user was logged in on the console, and loupe warned once and asked
  again a minute later. This rule, with your user name for `you`, let the
  unit take the lock, and polkit read it without a restart:

  ```js
  // /etc/polkit-1/rules.d/49-loupe.rules
  polkit.addRule(function(action, subject) {
    if (action.id == "org.freedesktop.login1.inhibit-block-sleep" &&
        subject.user == "you") {
      return polkit.Result.YES;
    }
  });
  ```
- **UDP buffers.** For WebTransport and raw QUIC, quic-go asks for 7 MiB
  socket buffers, and Linux caps them at `net.core.rmem_max` and
  `net.core.wmem_max`. Below that, loupe logs "failed to sufficiently
  increase receive buffer size" at each start and streams anyway: a GitHub
  ubuntu-latest runner, at 1 MiB, logged it and still streamed over both.
  quic-go's [UDP buffer sizes](https://github.com/quic-go/quic-go/wiki/UDP-Buffer-Sizes)
  page lifts the cap with
  `sudo sysctl -w net.core.rmem_max=7500000 net.core.wmem_max=7500000`;
  put the same two settings in a file under `/etc/sysctl.d/` to keep them.

### Checking a Linux machine

CI has no USB phone, GPU, desktop session, tailnet or idle sleep, so those
are untested. `scripts/linux-vet.sh` runs loupe from your checkout on
127.0.0.1:18997 with its own token and config, and reports on a phone, an
AVD with and without a display, the sleep lock, and the machine itself.
`--unit` also installs the systemd user unit and removes it afterwards,
`--sleep` idles past the sleep timeout with and without a viewer, `--soak
HOURS` samples for that long, and `--feel` asks a few questions. It lists
what it changes and asks before it starts. The sleep-lock and idle-sleep
legs need `ffmpeg` for a test stream and skip without it.

The report keeps only counts, sizes, timings and versions, replaces
names, addresses and serials, and is refused if anything identifying is
left. It prints the `gh pr comment` command to post it and never posts
without asking. `scripts/linux-vet.sh --selftest` checks the redaction
without a device.

## Next

- [running.md](running.md): every flag, the settings file, and how to read
  the stats overlay.
- [targets.md](targets.md): AVD lifecycle, the phone keyboard, the
  clipboard, device frames.
- [security.md](security.md): what the token protects, and pairing a
  device with its own revocable session.
