# Targets

AVDs, Revyl cloud devices, the Android phone keyboard, the clipboard and
device frames. iOS simulators and physical iPhones are in `docs/ios.md`.

## AVD targets

Every installed AVD is a target, booted or not, with the id `avd:<name>`. The
picker shows its OS, API level and form without booting it. The AVD directory
is rescanned on each `GET /api/targets` and on any `avd:<name>` the server does
not know (at most every 2 seconds), so an AVD made with `avdmanager` or Android
Studio appears and boots without a restart. A removed AVD stays listed until
a restart; delete through `DELETE /api/devices`.

### Display settings under a claim

An agent’s Android display changes revert on release or lapse. For example,
`{"changes":{"darkMode":true},"keep":["darkMode"]}` leaves dark mode on.
See [Settings under a claim](agent-api.md#settings-under-a-claim) for the
full list. Loupe restores these settings before saving `loupe-warm`, even
when the caller still holds the claim. If a restore fails, a normal or
idle shutdown stops the emulator without replacing its snapshot. An
explicit `save=1` fails with 502 and leaves the emulator running.

### Running emulators

A running emulator is its AVD, matched by name, never by port. An emulator
started from Android Studio is the same target as one this server booted.

- While the AVD runs, every capability (`/api/ui`, `/api/input`, screenshots,
  frames) goes to the emulator. While it is not running, each fails with "open
  it in the viewer to boot it".
- The serial (`emulator-5554`) still works as an id, and `/api/targets`
  reports it as `serial`. The alias lasts only while the AVD runs.
- `-avd <name>` boots that AVD at startup.
- The emulator binary comes from the SDK: `-android-sdk`, `ANDROID_HOME`,
  `ANDROID_SDK_ROOT`, then `~/Library/Android/sdk`.
- A boot picks a free even console port in 5554-5584, for an AVD or an apksim
  simulator. A pair (console port, adb port one above) is taken while this
  loupe holds it, while another loupe on the Mac holds its lock file in
  `/tmp/loupe-ports-<uid>/`, while either port does not refuse a connection,
  or while adb lists its serial in any state but `offline`. adb keeps an
  `offline` row for a while after an emulator exits, so a pair it lists
  `offline` with nothing listening is free. A pair whose lock file cannot be
  taken, because the directory is a symlink, belongs to another user or is
  open to other users, is skipped. A connection attempt that times out or
  fails another way, such as with no file descriptors left, does not count as
  refused, and once such attempts have taken a second in one search the
  pairs left are skipped without one.
- With no pair free, `POST /api/devices/boot` answers 502 `no free emulator
  console port between 5554 and 5584`, followed by how many pairs this loupe holds, how
  many are in use on the host and how many adb lists, the adb error when
  the listing failed, the lock error when a pair had no lock file, and how
  many pairs did not answer the listening check.
- The emulator runs in its own session, so restarting the server leaves it
  running and the next process attaches by name. Only the picker's Shut Down or
  Delete stops one.
- A booted AVD defaults to a hidden window and no audio. To test two-way audio,
  set `LOUPE_EMULATOR_AUDIO=1` in Loupe’s environment before the next AVD boot.
  Loupe requests a token-authenticated SDK controller on the console port
  plus 3000. Handset offers audio on macOS when the running emulator publishes
  a matching local controller and bearer token. `emulatorWindow`
  (`-emulator-window`) shows the window from the next boot. An emulator started
  from Android Studio keeps its window.

An emulator whose process runs while adb lists it `offline` (or `authorizing`)
is not attached by a device sync, so it usually has no target to open and
nothing else times it. One that was attached while ready can stay attached
with its last known info after adb moves the same serial to `offline` or
stops listing it; boot status then reports it `booting`. An attached emulator
reads `up` while adb lists its serial as `device`, while loupe has it paused,
and when adb gives no listing at all. Boot status and its row say that an
emulator is not ready once that has lasted 2 minutes, and a
boot into it fails with "shut it down with `POST /api/devices/shutdown`, then
boot it again" instead of "wait for it to finish booting", whether it is
attached, still ours or neither. See "Unready emulators" below for when loupe
stops one itself.

### Opening a shut-down AVD

By default a shut-down AVD cold-boots with `-no-snapshot-load` and saves no
automatic snapshot. Automatic post-boot snapshot saves fault every page of
guest RAM (adding ~2.8 GB of dirty footprint on a 4 GB AVD), and loading the
snapshot back faults the entire `ram.bin` because `OnDemandSnapshotLoad` hangs
on Apple Silicon HVF. On a Pixel 9 API 37 AVD (Apple M5 Pro), skipping
automatic `loupe-warm` cut footprint from 5.58 GB to 2.76 GB while cold-booting
in 5.9 s (versus 4.2 s warm) and streaming at 60 fps.

To keep an install, or anything else set up by hand, for every later boot,
use Save & Shut Down in the picker (`POST /api/devices/shutdown?save=1`). It
ends the stream, saves the state over `loupe-warm` and shuts the AVD down;
the next open loads `loupe-warm` and starts there, and each later boot still
discards what its own session changed. The save writes the snapshot and pauses
the VM for 1-2 s. The picker row then reads "Start state saved <date>", from
`startSavedAt` in the listing. A save that fails, or a stream that has not let
go within 3 s, leaves the AVD running and unsaved; the stream has already
ended by then, so reopen it to keep watching. Reset goes back to the
system image's own data and removes the saved start state.

A saved start state can leave adb reporting `unauthorized` even after Android
accepts the host key again. While waiting for an emulator it started, loupe
checks the AVD name on the console and reconnects adb up to three times.
If the boot succeeds and “Allow USB debugging?” has focus, loupe presses
Back to dismiss it. It never presses Allow. If Android keeps refusing the
key, the usual boot timeout still applies.

`emulatorKeepState` (off by default, `-emulator-keep-state`) saves the state
over `loupe-warm` before a shutdown, the idle one and the picker's Shut Down,
so the next open resumes where the last left off. Delete never saves. A failed
save is traced and the shutdown goes on.

### Slim emulator boots

`-emulator-slim` (config `emulatorSlim`, off by default) boots AVDs with a
2048 MB guest RAM cap (`-lowram -memory 2048`, honoring `config.ini`'s 2G so
Emulator 37+ does not silently double it to 4096 MB), `-no-window` and
`-no-skin` when hidden, trimmed host subsystems (`-no-location-ui`,
`-no-metrics`, `-no-sim`, `-no-passive-gps`, `-camera-back none`,
`-camera-front none` when no camera is staged, and unused emulator features
disabled), and non-essential background consumer apps disabled in the guest.
Play Services (`gms`), Play Store (`vending`), WebView, Chrome, Dialer, Files,
Launcher, Gboard, Settings, 4 CPU cores, `-gpu host`, and native display
resolution stay untouched.

Packages loupe itself disables are recorded in `loupe-slim.txt` inside the AVD
directory. Turning `emulatorSlim` off re-enables only those packages on the
next boot and removes the marker. Reset removes the marker along with the AVD's
data.

### Idle pause and shutdown

A headless emulator nobody is using is paused, then shut down. A windowed
emulator is never touched, since it may be on someone's screen.

| Setting | Default | Flag | Effect |
| --- | --- | --- | --- |
| `emulatorPauseSec` | 300 | `-emulator-pause` | Seconds unused before the VM is paused; 0 never pauses |
| `emulatorShutdownSec` | 1800 | `-emulator-shutdown` | Seconds unused before the emulator is shut down; 0 never |
| `emulatorKeepState` | off | `-emulator-keep-state` | Save state before a shutdown |

All three are also in the config file and `/api/config`, and apply immediately.

An emulator counts as in use while it has a session (a viewer or a recording)
or a `/api/logcat?follow=1`, and for any call that reaches it. A live claim
also holds it: neither the pause nor the shutdown touches a claimed emulator
(the clock restarts while the claim lasts), and taking a claim resumes one
that is paused. A claim lapses 10 minutes after its holder's last call.

- **Paused** means the VM is stopped and its CPU use drops to near zero (about
  0.3%). The next call that needs the device, or an open, resumes it in about
  10ms. `/api/targets` never resumes one: it reports `paused: true`.
- **Shut down** counts from the last use, so a paused emulator keeps ageing and
  is shut down without a resume. The next open boots from `loupe-warm`, so
  whatever changed since the boot is gone unless `emulatorKeepState` is on.
- A Shut Down from the picker during an idle shutdown answers 409 `busy`, and
  so does a new claim (`POST /api/claims`) through any loupe server on the
  Mac; claim again once it has ended. An
  open while the idle shutdown runs is refused instead of booting into it.
- An attached emulator that adb lists as `offline`, `authorizing` or
  `unauthorized` is neither paused nor shut down here, unless loupe had
  already paused it. It is left to the stop described under "Unready
  emulators", which saves nothing, so `emulatorKeepState` never writes a
  wedged guest over `loupe-warm`.
- Only loupe resumes a paused emulator. Android Studio's Run, `adb install` or
  `adb shell` from a terminal hangs on a paused emulator until a loupe call
  wakes it. Claim the emulator first (`POST /api/claims`) to keep it awake
  for that work; `emulatorPauseSec` 0 turns the pause off.

### Unready emulators

A wedged emulator is one whose process is alive while adb lists its serial as
`offline`, `authorizing` or `unauthorized`. A boot that is working shows
`device` once adb attaches; 2 minutes in the other states is treated as a hang.

- After 2 minutes, `GET /api/devices/boot` carries `unreadyForSec` and the
  AVD's row carries a `reason` that says to shut it down. The row stays
  available and keeps its state. An attached one keeps the picker's Shut Down.
  A detached one is listed like a shut-down AVD, so the picker offers Reset
  and Delete, not Shut Down; `POST /api/devices/shutdown` for it is still
  accepted, because its process is alive.
- After 20 minutes (longer than a boot's `wait` can be, 15 minutes), loupe
  shuts it down itself, the same way the idle shutdown does: only a headless
  emulator, with no session, no live claim and no shutdown, delete or reset
  already running. A windowed or claimed one is reported and left. Nothing is
  saved first and nothing is reset; a wedged guest has no state worth keeping.
  Before it stops one, loupe reads boot status again and goes on only for the
  process it has been timing, still alive and still listed as not ready, and
  then reads the claim and the session once more. A new claim made after
  that, while the stop runs, answers 409 `busy`. The trace records the stop
  as `offline-stop`.
- `emulatorShutdownSec` 0 turns the stop off, and the report stays.
- Nothing is judged before the first device sync, while adb is down, or under
  `-no-adb`, for a serial adb does not list, or for a paused emulator. The
  20 minutes are unbroken: the clock restarts on any pass that judges
  nothing for one of those reasons, when adb lists the emulator ready, when
  its process ends and when a different process takes its place.

Simulators have their own freeze and shutdown, off by default: see
[Idle freeze and shutdown](ios.md#idle-freeze-and-shutdown).

### Shut down, delete and reset

| Action | Route | Result |
| --- | --- | --- |
| Save & Shut Down | `POST /api/devices/shutdown?target=avd:<name>&save=1` | Saves the state over `loupe-warm`, then stops the emulator; every later boot starts from it |
| Shut Down | `POST /api/devices/shutdown?target=avd:<name>` | Stops the emulator; the AVD stays and opens from `loupe-warm` |
| Delete | `DELETE /api/devices?target=avd:<name>` | Stops it, then removes the AVD and its `loupe-warm` snapshot |
| Reset | `POST /api/devices/reset?target=avd:<name>` | Stops it without saving and wipes it: the next boot is a cold `-wipe-data` boot, then a fresh `loupe-warm` |

The picker offers Save & Shut Down, Shut Down and Delete on a running AVD,
and Reset and Delete on a shut-down one (see `docs/agent-api.md`). Reset in
the picker asks first.

- Shutdown took about 1.6s with a viewer attached; delete about 1.8s.
- A shutdown waits for the emulator process to end, and gives the console
  kill 5s and each adb state check 2s of their own, so a hung adb cannot use
  up the request. Every boot loupe starts has `-no-snapshot-save`, so one
  still alive 10s after the console kill returned or was skipped is killed
  with SIGKILL. The SIGKILL goes only to the qemu process the shutdown began
  with, or to the qemu its launcher became (the launcher's own pid, or its
  child): a qemu that started under the same AVD name since is left alone.
  An emulator that saves on exit is never killed hard, and the request fails
  when its time runs out. A frozen emulator can keep `adb emu kill` waiting
  for its 5s budget before that 10s starts. When the process is already gone
  the console is not asked at all, and the shutdown is a clean stop as soon
  as adb drops the serial or fails to answer, and at the latest 3s after the
  process was seen gone. A shutdown or a boot that works, or an AVD attaching
  or stopping, clears the row's `lastError`.
- After a Shut Down or Delete, a plain open of that target is refused for 10s,
  so the viewer's reconnect does not boot the emulator you just stopped. An
  explicit `start=1` open lifts that after a Shut Down. A deleted target is
  refused as `deleted` for a minute and unknown after that.
- Reset returns the system image's own data, as Android Studio's Wipe Data does,
  so anything set up by hand after the first boot is lost. It takes a cold boot
  (39s on a loaded Mac). Removing only the snapshot is not a reset: once a kept
  state has been saved over `loupe-warm`, a cold boot reads the disk as the last
  session left it.

### New device

New device in the picker creates an AVD or a simulator from what is already
installed. Nothing is downloaded.

- `GET /api/devices/options` lists the platforms that can create, each with
  `os`, `devices` and `pairs` (which devices an OS takes). A platform with no
  OS installed is listed with `os: []` and no `pairs`. The `apksim` platform
  has no `pairs`: every device takes its one OS (see
  [apksim simulators](#apksim-simulators)).
- `POST /api/devices {platform, os, device, name}` answers 202 with the row id:
  `avd:<name>`, or `sim-new:<name>` for a simulator, which has no UDID yet. The
  finished job reports `createdId` as `sim:<udid>`.
- Android is offered when `avdmanager` is found at startup
  (`-android-avdmanager`, then `cmdline-tools/*/bin` in the SDK) and runs.
  Startup runs `avdmanager list device -c` once to check, since avdmanager
  is a script that starts Java. Apple simulators are offered when `simctl` lists
  simulators and simcap runs.
- `/api/avds` and `/api/devices` share one slot. A create on either answers 409
  `creating` while the other runs, and 409 `avdExists` when a device of that
  name exists on that platform.
- A failed create's row stays in `/api/targets` as `createFailed` until the
  next create on either route, or a restart: the slot is in memory only. No
  target is behind the row, so `DELETE /api/devices` answers 404 for it.
- Only valid pairs are offered. Android TV, Wear, automotive and desktop devices are
  never listed, a device is not offered on an image older than its API floor
  (`pixel_fold` needs 34, `pixel_9` 35), and a tablet image takes tablets only.
  The `ios` creation platform covers iOS, tvOS and watchOS. Each runtime
  offers only its supported device types. The created target’s `os` is
  `ios`, `tvos` or `watchos`.
- The SDK's avdmanager has no Pixel 10 definition, so New device cannot make
  one.
- Android names match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` and collide without
  regard to case. Simulator names match `^[A-Za-z0-9][A-Za-z0-9 ._()-]{0,63}$`
  and are also compared without case.
- A finished AVD gets `hw.keyboard=yes`, `hw.gpu.enabled=yes`, a display name
  and, for a Play Store image, `PlayStore.enabled=true`. If that patch fails the
  create still succeeds and the job carries a `warning`.
- The new simulator appears in the picker straight away.

Not run against a live server or a phone: only the parsers ran against a real
SDK and Xcode, and the create paths against fakes.

#### Without avdmanager

With no avdmanager, or one that does not run, `profilesFallback` is true and
the client uses Google's `android` CLI through `/api/avds/*`.

- avdmanager that does not run is the usual case on a Mac set up by the CLI
  alone that still has `cmdline-tools` from an old Android Studio and no Java
  runtime. There avdmanager exits 1 with `Unable to locate a Java Runtime`,
  and startup logs `warning: New device is not using <path>, which does not
  run` with that message.

- `GET /api/avds/profiles` lists the CLI's profiles (`small_phone`,
  `medium_phone`, `medium_tablet` and three desktops), each with `exists`.
- `POST /api/avds {"profile"}` answers 202 and creates in the background.
- The CLI is found by `-android-cli`, then `/usr/local/bin`,
  `/opt/homebrew/bin` and loupe's own download (below). It is looked up on
  every request, so a CLI installed while loupe runs is offered without a
  restart. Without it both endpoints answer 404, `profilesFallback` is false,
  and the picker hides the entry.
- `--sdk` is the SDK root as found on that request. With none, the CLI uses
  `~/Library/Android/sdk`.
- The profile list is kept once a listing names profiles. A failed or empty
  listing is asked again on the next request.
- The AVD is named after the profile, so a profile makes one AVD. A profile
  whose `avd:<name>` is already a target answers 409 `avdExists`. One create
  runs at a time; another answers 409 `creating`.
- While it runs, `/api/targets` carries a row for `avd:<profile>` with state
  `creating`, and the row text moves from `Preparing` to `Getting the system
  image` to `Creating the device`. A failure leaves state `createFailed` with
  the CLI's error until the next create. On success the AVD appears in the
  picker without a restart.
- The first create downloads the system image (2.3 GB for API 36.1, about 4.6
  minutes). With the image already installed a create took under a second.
- The CLI ignores `ANDROID_AVD_HOME`. With it set elsewhere, a created AVD
  would never appear, so loupe offers no create: both endpoints answer 404
  with both paths, checked per request, and startup logs the same warning.
- AVDs registered after startup get the emulator from the SDK as found then,
  so an AVD whose create brought the emulator boots without a restart.

#### Without an SDK

A Mac with neither Android Studio nor an SDK needs only the CLI. On a macOS
27.2.1 VM with no SDK, `android info` reported `~/Library/Android/sdk` as the
SDK root, and the first `android emulator create small_phone` fetched
platform-tools, the emulator and the system image into it (37 MB, 1.2 GB and
2.3 GB, in 2m25s). Phones and Firebase devices need adb with no create, so
`/api/android/cli` installs the CLI and adb. It sits beside `/api/avds`
rather than under `/api/remote` because emulators need the CLI with no
Firebase account.

- `GET` reports `installed`, `path` and `version` for the CLI, `adbInstalled`,
  `adbPath` and `adbVersion`, `canInstall`, `canUpgrade`, `installing` with
  `step` (`cli`, then `platform-tools`), and `error` from the last install or
  upgrade. Both versions are left out when unknown, and while an install or
  upgrade runs.
- `apksimSupported` is true when the installed CLI has the `apksim` command,
  which it lists in `android --help` only when `ANDROID_CLI_APKSIM=1` is set.
  It is asked once per file, like the versions: again when the file's size or
  modification time changes, and not repeated for 30s after an answer that
  never came. A CLI without the command answers false and is not asked again.
  `apksimPackInstalled` is true when `~/.android/cli/packs/<cli version>/apksim/`
  exists. The pack is a separate download of about 280 MB (about 590 MB on
  disk), so it can be absent
  with the command present. Both are false with no CLI. The `apksim` setting
  decides whether anything is offered; it also needs `apksimSupported`.
- `POST` installs whatever is missing in the background and answers 202, or
  200 when nothing is. A missing CLI that this server cannot install is 501.
- The CLI comes from Homebrew's `android-cli` cask when brew is installed, else
  as a checksum-verified download into
  `~/Library/Application Support/loupe/bin/android`, which needs no admin.
- adb comes from `android sdk install platform-tools`, with the same `--sdk` as
  a create. The verdict is adb being found and no `Error:` line, not the exit
  status.
- `version` is what `android --version` prints (`1.1.16919734`). `adbVersion`
  is the platform-tools release from the `Version 37.0.1-15733141` line of
  `adb version`, without the build number: the first line, `Android Debug
  Bridge version 1.0.41`, is the protocol's version and does not change
  between releases. Each is asked once per file, again when the file's size or
  modification time changes. A probe that gives nothing, such as a CLI's
  first-ever run, which takes about 12s, is not repeated for 30s, and a GET
  does not wait for one in flight.
- `POST /api/android/cli/upgrade` upgrades an installed CLI and answers 202.
  It runs `android update`, the CLI's own self-update, then
  `android sdk update --no-downgrade platform-tools` when `android sdk list
  platform-tools` shows them installed in the SDK. That is the adb loupe runs
  only when `<sdk>/platform-tools` is on loupe's `PATH`, as Handset arranges;
  with another adb first, such as Homebrew's `android-platform-tools`,
  `adbVersion` does not move. The CLI's update is its own, so a CLI installed by
  Homebrew's cask is updated in place and not by `brew upgrade`. The same
  `installing`, `step` and `error` report it. `canUpgrade` is true when the CLI
  is installed and `canInstall` is true. The upgrade is 503 with no CLI, and
  501 when this server cannot install. No latest version is reported: the CLI
  has no cheap way to ask for it.
- One install or upgrade runs at a time, shared with `POST /api/remote/cli`.
  During one, `POST /api/android/cli` answers 409 `installing`, or 200 with
  nothing missing, and the upgrade route answers 409 `installing`. `/api/remote/cli`
  still answers 202 and reports the running CLI step as `cliInstalling`.
- adb counts as installed only where loupe runs it from: `-adb`, else `PATH`.
  The Handset Mac app launches loupe with `<sdk>/platform-tools` on `PATH`
  before it exists. A loupe started without that gets an `error` naming the
  path to pass as `-adb`.
- With no adb, every AVD reads `adbUnreachable` after 3 track-devices failures
  and the watcher retries at most every 30s. A finished `platform-tools` step
  or AVD create cuts that wait short, so the first AVD can open at once.

The route, the per-request lookup and the cut-short wait have run only against
fakes.

### When adb is wedged

A wedged adb server looks like every AVD being shut down. Loupe handles it in
three steps:

- Before booting, it looks for a running emulator process for that AVD and
  refuses with "already running (pid N) but adb cannot reach it", rather than
  booting a second copy.
- After 3 track-devices failures in a row (about 3s), every adb device and
  every AVD without a live session reports state `adbUnreachable`, with adb's
  stderr as the reason. A session already streaming is left alone.
- After 6 (about 30s), loupe restarts the adb server itself, at most once every
  10 minutes. This drops Android Studio's adb connection for a second or two;
  it reconnects on its own.

The restart has only run under unit tests, not against a wedged server.

### Tunnel serials

A Firebase device shows up in adb as `localhost:<port>`, the port of the
`android` CLI's tunnel to it. That tunnel can drop while the reservation still
stands, and a new one comes up on a new port. Two things follow:

- When the tunnel of a reservation this loupe holds drops, loupe runs
  `android device remote connect` for it within about 5 s of adb no longer
  listing the serial; on a Pixel 10 the new serial was up 6 s after the
  disconnect. The device comes back as a new `localhost:<port>` row,
  and the old row ends as deleted. Viewers, claims and flags on the old id do
  not move to the new one. A failed reconnect is retried after 30 s, then
  doubling up to 5 minutes, and `/api/remote` shows why on the reservation's
  `error`. A reconnect never extends or releases the reservation.
- A `localhost:<port>` or `127.0.0.1:<port>` serial that adb stops listing is
  dropped from the picker after a minute missing, whichever loupe or tool
  opened the tunnel. A USB or Wi-Fi device is still kept as missing, so the
  picker can say where it went.

### No devices

With no targets at all, the picker shows New device and How to connect a phone.

## Waiting for a launched app

`ready` on a launch or an install
([agent-api.md](agent-api.md#waiting-for-a-launched-app)) waits until the app
is in front and its tree has stopped changing:

```sh
loupe launch "avd:Pixel_10" com.example.app --expect "Sign in"
loupe install "emulator-5554" app.apk --launch --expect "Sign in"
```

On an Android emulator or device:

| `ready` proves | It does not prove |
|---|---|
| The launched package is top-resumed and its tree held still. With `signals.drawn` true, a frame of its window completed after the launch was sent. | Which screen, unless you sent `expect`. With `drawn` absent (`drawnOmitted` `alreadyRunning` or `noFrameSource`), that any frame followed the launch. |

A cold start or a relaunch requires `drawn`. An app already running may have
nothing new to draw, so it succeeds with `drawnOmitted` `alreadyRunning`.
`noFrameSource` is kept for a device that has no way to report frames, not for
one failed read. Frames drawn outside Android's view renderer (`SurfaceView`,
`NativeActivity`) are not counted, so such an app can answer `notDrawn` though
it drew.

A wait on an emulator that loupe paused wakes it.

The failure codes are `exited`, `promptBlocked`, `canceled`, `notForeground`,
`noTree`, `notDrawn`, `expectMissing` and `unsettled`. apksim and `glos:` rows
answer `readyUnsupported`. Simulators and iPhones are in
[ios.md](ios.md#waiting-for-a-launched-app).

## apksim (aglose) apps

Two programs are called apksim. Everything under "apksim simulators" below is
Google's `android apksim`. The `apksimGlos` setting (`-apksim-glos`) is
[aglose's apksim](https://apksim.dev) (from the `aglose/apksim` brew tap),
which runs one APK headless on the Mac and takes input over a token-guarded
control port. Loupe lists one row per `*.apk` in `<config dir>/apksim-apps/`,
with the id `glos:<name>`, kind `apksim` and transport `apksim`. The setting is
off by default and needs no `android` CLI.

A row boots on first open (`apksim --headless --no-network --control auto`),
streams H.264 capped at 60 fps, and stops on Shut Down or when loupe exits. It
has no Delete, and no idle stop yet. Turning the setting off unlists the rows
and stops the instances.

Measured against the apksim test app: 61 fps with a worst frame gap of 30 ms
while swiping, through `/ws` with `cmd/wsprobe`. A static screen sends nothing
after its first keyframe; a single viewer that joined a static screen got one
at once. A viewer's tap and scroll over `/wt` landed (`wtprobe -tap`, checked
against `/api/ui`). A rotation with a viewer attached resent init at the new
size and a keyframe, and `/api/record` wrote a valid H.264 MP4 (130 frames).

Driven through `/api/input` and checked: tap by text and by coordinates,
swipe, scroll, long press, pinch, text, keys (letters, digits, Enter, Delete,
Tab, Escape, arrows, Home, End, Page Up and Down, Back, Home, App Switch, Menu,
Ctrl with a letter), rotate to 0, 90 and 270, screenshots and `/api/ui`. Tap by
id and a viewer's key and text input have only run against a fake control port.
`openURL` answers 502 when the app has no handler for the URL; the success
case is untested.

| Code | Meaning |
|---|---|
| `singleApp` | One APK per instance |
| `noInstall` | No install; the APK is the file in `apksim-apps/` |
| `noUninstall` | No uninstall |
| `noLogcat` | No logcat |
| `singleTouch` | One pointer; a second finger is dropped |
| `noLiveResize` | The stream size follows `size`, not a viewer's request |

Rotate 180 answers 502, since apksim has no such rotation.

`/api/app` and `/api/apps` name the app a running row has, with its
`versionName` and `versionCode` as they were at boot. The versions need the
Android SDK's `aapt2`. A stopped row names no app: see
[`/api/app`](agent-api.md#get-apiapptargetid).

## apksim simulators

An apksim simulator runs one Android 17 app natively on the Mac, with no
emulator. Its row has the id `apksim:<name>`, kind `apksim` and transport
`apksim`, and ranks with the emulators. `profile` is the profile it was
created with, and `serial` is its `emulator-NNNN` adb serial while it runs.
The picker offers Delete while it is stopped and Shut Down and Delete while it
runs; it has no saved state to reset or save. Loupe shuts one down after the
`emulatorShutdown` setting's idle time, counted the same way as an emulator's,
and never pauses one.

A Shut Down, or a Shut Down during a boot, returns once the process table
shows the simulator's adbd and engine gone, including an adbd the launcher
forked as it was told to stop, and then frees its port pair. If the table
cannot be read, or an adbd survives SIGKILL, the Shut Down fails and loupe
keeps the pair until a later Shut Down, Boot or Delete of the same simulator
reads the table and finds no adbd on it. A later Shut Down that finds the
simulator's adbd still on that pair stops it and its engine, and fails if
another adbd of the same simulator runs on a different pair. Adopting a
running simulator fails, and signals nothing, when its pair's lock file cannot
be taken.

Rows list while the `apksim` setting is on and the installed `android` CLI
has the `apksim` command (`apksimSupported`). A CLI install or upgrade that
adds the command lists them without a restart. Turning the setting off
unlists every row at once, a claimed or booting one included, releases its
claim, ends its viewers with `deleted`, and stops the simulators in the
background; the files in `<config dir>/loupe/apksim/` and the sandboxes stay,
and the rows come back when the setting is on again. A simulator a previous
loupe started is adopted when the rows list.

New device offers the platform `apksim`, labelled "Android Simulator
(apksim)", with the one OS `37` (Android 17) and six devices: `phone`
(1080 × 2400, 420 dpi), `phone-small` (720 × 1280, 320 dpi), `foldable`
(2208 × 1840, 420 dpi), `tablet` (2560 × 1600, 320 dpi), `tv` (1920 × 1080,
320 dpi) and `wear` (454 × 454, 320 dpi). A device
whose profile file the installed pack lacks is left out.
`existingNames.apksim` lists the simulators' names.

- `POST /api/devices {"platform":"apksim","os":"37","device":"<id>","name":"<name>"}`
  writes the simulator's file and answers 202 `{"id":"apksim:<name>"}` with
  the row already listed and stopped. It does not take the create slot and
  starts no job, so it never answers 409 `creating`.
- Names match `^[A-Za-z0-9][A-Za-z0-9._-]{0,57}$` and collide only with other
  apksim simulators, without regard to case: 409 `avdExists`.
- An os other than `37`, a device not offered, or a name outside the rule
  answers 400. With the setting off or the CLI lacking `apksim`, the platform
  is not listed and a create answers 400 `unknown platform "apksim"`.
- `DELETE /api/devices?target=apksim:<name>` stops it and removes its file and
  sandbox.

`limitations` lists what it cannot do, so an agent can pick another target
before it claims one:

| Code | Meaning |
|---|---|
| `android17Only` | Android 17, API 37, and no other version |
| `noPlayServices` | No Google Play services |
| `noCamera` | No camera |
| `noWindowBlur` | Window blur is not drawn |
| `noUIAutomator` | The view tree comes from `dump-views`, not uiautomator |
| `singleApp` | One app at a time |
| `fakedServices` | System services are simulated |
| `noVideo` | Present only while a capability check has failed; screenshots and input still work |

### Setting up apksim

- **Opt-in.** The `apksim` setting is off by default. Turn it on with the
  setting, which applies at once, or start loupe with `-apksim`.
- **Supported CLI.** Support is read from the installed `android` CLI, not from
  its version: loupe runs `ANDROID_CLI_APKSIM=1 android --help` and looks for
  the `apksim` command (`apksimSupported` in `GET /api/android/cli`). It was
  checked against CLI `1.1.17205650`.
- **Engine pack.** The pack is a separate download of about 280 MB, about
  590 MB on disk. The CLI fetches it the first time a simulator starts (stage `downloadingPack`), so
  that first boot waits on the download, for up to 30 minutes. Later starts
  reuse it, and `apksimPackInstalled` in `GET /api/android/cli` says whether
  it is there.
- **Video helpers.** The live stream needs two universal (`arm64` and `x86_64`)
  helpers: `loupe-apksim-capture.dylib` and `loupe-apksim-enc`, a Swift H.264
  encoder on VideoToolbox that needs no ffmpeg. macOS release tarballs and
  Homebrew installs include both beside `loupe`. Source builds still run
  `make apksim`. Loupe looks for them in `LOUPE_APKSIM_ENC` and
  `LOUPE_APKSIM_CAPTURE`, then beside the loupe binary, then in
  `~/Library/Application Support/loupe/bin/` (where Loupe.app links its
  copies), then in `.build/`. Without them the row carries `noVideo`, and
  screenshots, input and the other agent calls still work.

### What was measured about profiles

On Android CLI `1.1.17205650`, `wm size` and `wm density` report 1080 × 2400
at 420 dpi for all six profiles, whatever the profile is. The app-visible
window, the screenshots and `densityDpi` matched the sizes and densities
listed under New device above for all six, measured through Loupe `a9666ac7`.
So read a simulator's size from its screenshot or the app, not from `wm`.

### Calls that differ on apksim

- **Launch.** `POST /api/input` with `{"action":"launch"}` starts the app
  with `am start -n <package>/<activity>`, so the result names the component
  and has no pid. With only a package, Loupe reads the activity from the
  sandbox's `data/system/packages.json` (the MAIN LAUNCHER activity, else the
  first MAIN one), because `cmd package resolve-activity` does not work on
  apksim.

  The first launch after a boot goes through adb, which starts the engine.
  While the engine runs, a launch goes over the engine's control connection.
  adbd relays an adb launch to the engine over that same socket, which
  serves one connection at a time and which Loupe holds: on Android CLI
  `1.1.17205650` a second adb launch hung for 30 s and a second engine
  started 45 s after it, so the picture and the input went to different
  engines.

  A launch answers 501, with the reason in `error`, when Loupe cannot make
  it without risking a second engine: two engines already run for the
  simulator, the engine does not accept on its control socket within 5 s, or
  an earlier adb launch ended without `am`'s answer and no engine shows yet.
  Shutting the simulator down and booting it again clears all three.
- **Apps.** `GET /api/apps` lists the installed apps from the same
  `packages.json`, running or stopped. `GET /api/app` names the shown
  window's activity, and answers `{"package":"","activity":""}` while the
  simulator runs with no app started.
- **Logcat.** `GET /api/logcat` returns a dump of the engine's log buffer,
  read over the engine's control connection: the last 500 lines by default,
  at most 20000 with `lines`. `since`, `tag` and `text` filter on the host
  side, and `text` is case-insensitive. `follow`, `pid`, `package`,
  `foreground` and the `ndjson` format answer 422 `notSupported`. The dump
  holds the app's own log lines, including those it logs at launch and on a
  tap.
- **Other 501s.** Long press, pinch, rotate, terminate, open URL, a modifier
  key, the clipboard and uninstall answer 501; see
  [apksim limitations](agent-api.md#apksim-limitations).
- **Streams.** A viewer that opens a stopped simulator boots it. A simulator
  with a stream or a call in flight is not shut down for being idle. This page
  makes no frame-rate or latency claim for the stream.
- **Shutdown.** Shutting down a simulator sends SIGTERM, then SIGKILL after a
  5 s grace, and also ends the detached `apksim_engine` and removes its
  shared-memory file and video ring; nothing is left to clean up by hand.
  A shutdown of a stopped simulator answers 422. There is no pause.
- **Turning the setting off.** While a simulator is claimed and running,
  setting `apksim` to false removes its row and claim, ends its engine and
  processes, and keeps its files, so turning the setting on again lists it
  stopped.

### Previews

`POST /api/preview` installs a new build on a fresh engine and answers once it
is drawn and answering ([agent-api.md](agent-api.md#previews-on-apksim)).
Every build restarts the simulator, because apksim runs one app per engine and
has no terminate. The first preview after a Loupe restart restarts it even for
the same build, since the record of the last one lives in memory.

When a ready build's app exits on its own, by Back, a crash or an ANR, its
engine exits with it. The next preview boots a fresh engine even for the same
build, and answers `restarted: true`. An engine a preview saw running that
exits on its own leaves `droidsim-shm-<pid>-<n>` files. The next preview
read of the process table, or the simulator's stop, removes them once no
engine holds that pid.

The restart ends every open stream with reason `preview`. A pane, the owner's
or a share guest's, then reads "<label> is updating" and long-polls
`GET /api/preview`, 25 s per request and 150 s in all:

- On `ready` it reconnects on the same link, without `start=1`.
- On `failed` it reads "The new build did not start" with the stage and code,
  and offers **Start it** and **Pick another device**. A `failed` with code
  `superseded` keeps it waiting, since a newer build is on its way.
- When a poll fails or the 150 s pass, it shows the usual shut-down screen. A
  share guest whose share was revoked or ran out gets the share-ended screen
  instead, and does not reconnect.

While a preview prepares, the reopen guard holds: `start=1` and
`POST /api/devices/boot` do not open the stream onto a build that has not been
verified, and the boot answers 409 `busy`. A shutdown or delete still goes
ahead, and the preview then fails with code `shutdown`.

A guest reads `GET /api/preview` for its share's own target and cannot call
either POST. The preview creates no share, link or code and moves no
deadline; a share that is revoked or expires during the update ends the
guest's wait with the share-ended screen.

## Extensions on Firebase devices

A Firebase Device Streaming device reaches loupe over adb through the
`android` CLI's proxy, and that proxy serves `adb reverse` from a daemon an
app may not connect to. Loupe serves an extension's `reverse` with its own
relay there instead; [extensions.md](extensions.md#reverse-on-firebase-devices)
has the mechanism. The same app with liveswap, seen in December 2026:

| Device | Reverse served by | What happened |
| --- | --- | --- |
| Pixel 10 (`frankel`), Android 16, API 36, on Firebase | Firebase's `ReverseDaemon`, domain `shell` | `adb reverse` succeeded. Every connect from the app was denied `connectto` on `tcontext=u:r:shell:s0`. |
| The same Pixel 10 on Firebase, reserved through loupe, relay forced on | loupe-relay | The relay ran as `runas_app` at the app's level (`s0:c71,c257,c512,c768`), bound the name after loupe removed Firebase's reverse, and the app's connections reached liveswap with no denial. Launch took 6 s, and the relay was gone within 2 s of loupe stopping. |
| The same Pixel 10 on Firebase, reserved through loupe, no override | loupe-relay | After `android device remote disconnect`, the reservation was on the new serial 6 s later, and the old row was gone by the next listing. A launch on the new serial started the relay as `runas_app` at the same level, with no `connectto` denial, and the app's liveswap runtime posted its `attach` report through it 7 s later. |
| Seeker, Android 16, API 36, over USB (`SM02G4061915766`) | adbd | Reported to reach liveswap; not rerun for this table. |
| Pixel 9 API 37 emulator, Android 17, arm64-v8a (`emulator-5554`) | loupe-relay, forced on for the test | The relay ran as `runas_app` at the app's level (`s0:c233,c256,c512,c768`) and the app's connections reached liveswap with no `connectto` denial. A relaunch replaced the relay in about a second, and stopping loupe ended it within a second. |

## Revyl cloud devices

A cloud Android emulator or iOS simulator on the user's own Revyl
(revyl.com) account is a target with the id `revyl:<sessionId>` and kind
`revyl`. loupe drives it through Revyl's `revyl` CLI, except input, which
goes over the device-proxy endpoint the CLI itself uses (see
[Input](#input)). The flags and `--json` shapes come from revyl-cli v0.2.27
(commit `35b06ed8`). It is all tested against a fake CLI, a fake device
proxy and a local WHEP server. On 2026-11-18 the device-proxy input,
`revyl device tap`, and the `workflow_run_id` that `device start` and
`device info` report were checked against a live account, with revyl-cli
v0.2.18. The iOS install, launch, tunnel, hierarchy and screenshot commands
come from revyl-cli v0.2.116 and are tested only against the fake
CLI.

### CLI and account

- The CLI is found by `-revyl-cli`, then `~/.revyl/bin/revyl` (where Revyl's
  install script puts it), `/opt/homebrew/bin`, `/usr/local/bin`, PATH, then
  `~/Library/Application Support/loupe/bin/revyl`, where earlier loupe builds
  downloaded their own copy. It is looked up on every request, so one
  installed later needs no restart.
- loupe needs revyl-cli 0.2.94 or newer. `GET /api/revyl/account` reports
  the version found (`revyl version`), and `cliTooOld` with an upgrade path
  when it is older.
- With none, or one too old, `POST /api/revyl/cli` downloads Revyl's install
  script from `https://revyl.com/install.sh` and runs it with
  `REVYL_INSTALL_DIR=~/.revyl/bin` and `REVYL_NO_MODIFY_PATH=1`, so it leaves
  the shell's rc files alone. The script, run by hand into `~/.revyl/bin`,
  installed v0.2.116; this route has not run it against revyl.com. The
  script fetches the latest GitHub release and checks it against the release's `checksums.txt`,
  but skips the check when that file or the binary's entry in it is missing.
  loupe pins no version or hash of its own, so it trusts revyl.com and
  GitHub over HTTPS.
  `~/.revyl/bin` comes first in the search after `-revyl-cli`, so the new
  binary wins over an older one elsewhere, unless `-revyl-cli` names the
  older one. loupe then checks the installed version against the minimum.
  No Homebrew and no admin.
- Sign-in is the user's: `revyl auth login` stores `~/.revyl/credentials.json`,
  or `REVYL_API_KEY` is in loupe's environment. `POST /api/revyl/account`
  runs the login and answers with its approval URL and code once the CLI
  prints them. The CLI also opens the URL in the Mac's browser, and has no
  flag to stop it. The URL and code stay out of the trace.
- loupe reads the key for input over the device proxy: `REVYL_API_KEY`
  first, else `api_key` in `~/.revyl/credentials.json`, read again for every
  gesture so a new sign-in needs no restart. The key stays out of errors,
  the trace and every API response.
- Every run sets `REVYL_TELEMETRY_DISABLED=1` and `REVYL_NO_UPDATE_NOTIFIER=1`,
  and runs in `~/Library/Application Support/loupe/revyl`, so a project's
  `.revyl/config.yaml` in loupe's start directory is not read.

### Sessions

- `POST /api/revyl` starts one device at a time; another start answers 409,
  as does a start once `LOUPE_CLOUD_MAX_SESSIONS` sessions loupe started are
  active or stopping.
  While it starts, `/api/targets` has a `revyl-starting:<key>` row with state
  `starting` and transport `cloud`. The start waits for Revyl's queue, up to
  6 minutes.
- Revyl bills from the start until the device stops or goes 900 seconds
  without a command (`--timeout`, the CLI's default). Whether a WHEP viewer
  alone keeps it alive is unknown.
- At startup, and every minute while loupe holds a device, loupe reads the
  account's sessions from `revyl device list`. A session it did not start is
  adopted as a target and left running when loupe exits. One loupe started
  is stopped at exit. A session that leaves the list leaves the picker.
- A start still running at exit is not waited out. The CLI gets SIGINT,
  which `revyl device start` catches to cancel the device at Revyl
  (revyl-cli v0.2.27 `cmd/revyl/device.go:1111`), and is killed 5 seconds
  later if it is still running. A start that finishes anyway prints its
  session, and loupe stops that device. Once loupe is shutting down,
  `POST /api/revyl` answers 503. A `DELETE /api/revyl` for a device still
  starting answers 409.
- Exit runs these stops first, at the same time as the Firebase releases
  and the HTTP shutdown, and gives them 10 seconds from the signal; the
  5-second SIGINT wait comes out of those 10. Under launchd the window can
  be shorter: launchd SIGKILLs a job ExitTimeOut after its SIGTERM, and
  `launchctl print` shows 5 seconds for a job whose plist sets none.
  loupe's own plist sets 30, and `loupe-supervisor.sh` passes the SIGTERM
  on within 2 seconds and gives loupe 25 seconds to exit, so the whole
  budget applies there. With 5 seconds the SIGINT wait can use all of it,
  so the stop of a device whose start finished anyway runs only with a
  longer window. A stop still running at the cutoff is abandoned, and whether
  Revyl acted on its request is not known. A device that comes up after
  loupe has gone is adopted by the next loupe and runs until it is stopped
  or Revyl's 900-second idle timeout ends it. Once exit begins,
  `POST /api/remote` answers 503 too.
- `DELETE /api/revyl` runs `revyl device stop` for up to 45 seconds whether
  or not the client waits for the answer, so a client that hangs up or times
  out does not leave the device billing. Until the CLI confirms, the device
  stays in `/api/revyl` as `stopping` and keeps its target, and a second
  `DELETE` while that stop runs answers 409. A stop that fails or runs out of time answers 502
  and leaves the device `stopping` with `stopError`. loupe retries the stop
  5 s later, doubling up to 5 minutes, until Revyl confirms it or the session
  is gone from the account, and a `DELETE` meanwhile retries at once. Exit
  retries it too. Exit waits for a stop in progress, within its 10 seconds.
  A device that never stops counts toward `LOUPE_CLOUD_MAX_SESSIONS` and keeps
  the account from signing out; `DELETE /api/cloud/revyl/sessions?key=…&force=1`
  tries the stop once more and drops the row either way, with a `warning` that
  the session may still be billed.
- Until loupe has read the account's sessions once, it does not know a
  device left running before it restarted. Until then, a `DELETE /api/revyl`
  for a device it does not know runs `revyl device list` first, so that one is
  found and stopped instead of answered 404. If the list fails, the answer
  is 502, not 404. While a start runs, the list leaves sessions loupe does
  not know to the start, so the answer is 409 until the start is up.
- The WHEP, viewer and worker URLs Revyl returns are kept out of
  `/api/targets`, `/api/revyl` and the trace, and any URL in the CLI's
  error output is cut before it reaches either.
- For 2 minutes after loupe starts or stops a session, `revyl device list`
  is not trusted over loupe, in case it lags.

### Video

`revyl device info` gives the session's `whep_url`. loupe is a WHEP client:
it offers a receive-only H.264 track, assembles RTP into access units on the
marker bit, and hands them to the normal session, so viewers, recording and
the agent stream work unchanged. `Meta` takes the size from the SPS, and
`Open` returns only once the first SPS has arrived. A keyframe request is an
RTCP PLI, sent at most every 250 ms. No header is sent with the offer;
whether Revyl needs one is unknown.

Revyl's video loses packets while the screen moves, and it sends a keyframe
once a second whatever loupe asks for: on 2026-11-20 neither a PLI nor a FIR
brought one sooner. A lost packet that is never resent therefore costs about
a second of pictures, so loupe works to recover packets:

- The offer has RTX, a separate stream for resent packets, as a browser's
  does. Revyl resends on it, and pion puts the packets back in the track.
  Over the same 20 swipes, packets that never arrived fell from 18 of 12,591
  without it to 1 of 16,402 with it.
- Packets behind a gap wait up to 200 ms after they arrive for the gap to
  fill. Packets in order are not held. A resend usually takes 30-150 ms; a
  burst of about 100 lost packets took up to 1.15 s, which the hold does not
  cover.

A packet that arrives after its gap was given up on is dropped.

With a trace path set, the stream writes a `whep-answer` record with the
answer's codec, feedback and header-extension lines, and a `whep` record
each second it receives: `pkts`, `gaps` (forward jumps) and the `missing`
packets they skipped, `late` packets that filled one and `lateMaxMs`,
`stale` packets, `pics` assembled and `sent`, pictures dropped as
`dropBroken`, `dropAwaitKey` or `depackErr`, `plis`, `idrs`, `keyWaitMs`
(the longest PLI-to-keyframe wait), `tsSkips` (pictures more than two 60 fps
intervals apart), `queueMax` and `sendMaxMs`.

### Input

A viewer's press goes to the device as it happens while Revyl's worker
socket is open (see [Live touch](#live-touch)), so a drag moves the screen
while the finger is down. Otherwise Revyl takes whole gestures.

- A whole gesture is a press buffered from down to up and sent when the
  finger lifts: a tap, a long-press when held 500 ms or more, otherwise a
  drag from where it started to where it ended. Such a drag shows on the
  device only after the lift.
- Only the first finger is tracked. Multi-touch, pinch and scroll are not
  supported.
- Android takes pixels and iOS points. Stream pixels are scaled by the
  session's `screen_width` and `screen_height`. An iOS session that reports
  no size refuses input rather than guess the scale.
- Keys: Home, Back (Android only), Enter and Backspace. Revyl's phones take
  no other key.
- Text is typed at the last tap, so tap the field first. It does not clear
  the field.
- Gestures go one at a time, in order, each a round trip to Revyl, so input
  lags the finger by at least that. A viewer's input returns at once. Up to
  32 gestures wait, and past that a gesture is refused, but a viewer's text
  never is: typing that waits at the same point joins into one call, so a
  burst of keystrokes is one request.

Each gesture is a `POST` to
`https://backend.revyl.ai/api/v1/execution/device-proxy/<workflow_run_id>/<action>`
(revyl-cli `internal/api/client.go:6603`), with the session's
`workflow_run_id` from `revyl device info`. Revyl does not document this
endpoint. The actions are `tap`, `drag`, `longpress`, `go_home`, `back`,
`key` (`ENTER` or `BACKSPACE`) and `input`, with the bodies the CLI's MCP
tools send. On 2026-11-18, against revyl-cli v0.2.18, a tap took a median of
500 to 640 ms over one kept-alive HTTPS connection, against 860 to 1100 ms
for `revyl device tap`. The device's own part was about 6 ms.

- The request sends `Authorization: Bearer <key>` and `User-Agent:
  loupe/<version>`. A request that claimed to be the CLI, with
  `X-Revyl-Client: cli` and no CLI version, was refused with 426
  `cli_upgrade_required`.
- The CLI sends the gesture instead when there is no key or no
  `workflow_run_id`, or when Revyl did not act on the request: it was never
  sent, the backend refused it with 401, 403, 404 or 426, or the proxy
  answered a 5xx with code `worker_gone`, which the Revyl CLI documents as
  the action never reaching the device. After a 426 the
  stream stops trying the proxy; after a 401 or 403 it stops until the key
  changes.
- A gesture is not resent after any other 5xx, a timeout or a dropped connection
  once the request went out, or when the device answers `success: false`. The device
  may already have acted, and a tap sent twice lands twice.
- The trace has one `input` record per gesture: the gesture, `via` (`rest`
  or `cli`), `ms`, and why the proxy was skipped or failed. The key, the URL
  and typed text stay out of it.
- The proxy URL is fixed. The CLI's own overrides, such as
  `REVYL_BACKEND_URL`, move the CLI fallback but not the proxy.

### Live touch

A viewer's touches on Android and iOS go over the websocket Revyl's browser
viewer uses. Revyl does not document it; its shape was read from Revyl's
viewer and live sessions on 2026-11-19. Every failure falls back to whole
gestures.

- When the stream opens, loupe asks
  `GET https://backend.revyl.ai/api/v1/execution/streaming/worker-connection/<workflow_run_id>`,
  with the same bearer key, for `worker_ws_url`, and dials it with
  `Origin: https://app.revyl.ai`. The URL carries a token, so it stays out of
  the trace and errors.
- Touches are text frames `{"event_type": "STREAM", "action":
  "MANUAL_TOUCH_DOWN" | "MANUAL_TOUCH_MOVE" | "MANUAL_TOUCH_UP", "action_id",
  "client_sent_at_ms", "x", "y"}`, scaled onto the `device_width` and
  `device_height` worker-connection reports: pixels on Android (1080x2400 on
  a live session) and points on iOS (402x874 for an iPhone streamed at
  1206x2622). Without them, the session's `screen_width` and `screen_height`
  are used, as for whole gestures. The up adds `gesture`
  (`tap`, `long_press` or `drag`) and `duration_ms`. Moves are joined to the
  newest point, at most one every 16 ms.
- The size follows the socket's updates. A text frame with `device_width`
  and `device_height`, or `width` and `height` under `deviceDimensions` or
  `device_dimensions`, replaces it for every press that starts afterwards; a
  press already down keeps the size it started with. On Android the
  `DEVICE_INIT_STATUS` frame carries the pair, and Revyl's viewer takes a new
  size from its `elements` frames. A side under 1, from 65536 up, or not a
  number leaves the size as it was. On iOS a size that is the current one
  at 2x or 3x, or a half or third of it, either way up, is the screen in
  pixels and is ignored, so touches stay in points; no iOS frame with a
  size has been seen yet. Rotation still swaps the axes of the newest size,
  and the 1% shape check below uses it.
- The worker opens with a `DEVICE_INIT_STATUS` frame, and a press goes live
  only once its `manual_input_ready` is true. It answers each touch with
  `ACTION_RECEIVED` and the up with `ACTION_ACK`, carrying the up's
  `action_id` and `success`. The next gesture waits up to 3 s for that ack,
  so it cannot reach the device before the lift.
- A live press holds the queue from down to lift, so an agent's gesture
  waits behind it. A press nothing is heard of for 30 s is lifted. A drag or
  long-press that waited behind other gestures until its finger had lifted
  goes as one gesture, since its moves would otherwise land at once.
- A cancelled or quiet press whose down already went out is lifted where
  it is, so one that had not moved lands as a tap or long-press. A whole
  gesture that is cancelled is dropped instead.
- A stream whose aspect ratio is more than 1% off the reported size, turned
  with the stream, keeps its presses off the socket: each goes as one
  gesture, scaled by the session's size. Revyl's viewer turns input off past
  the same 1% on some iPhones rather than guess where a touch lands.
- The worker pings the socket and drops a viewer that does not answer, so
  each ping gets a pong with its id, as Revyl's viewer sends.
- With no socket, a press goes as one gesture and a later press tries the
  socket again: 2 s after a failure, doubling to a minute. If the socket
  fails partway through a press, the rest goes over the proxy at the lift:
  the whole gesture when nothing was sent, or a drag from the last point sent
  to the lift. A tap or long-press whose down already went out is not sent
  again, since it would land twice.
- A live press has one `input` record with `via: ws`, `frames`, and `ack`
  when no ack came. A whole gesture's record gives, under `live`, why the
  last try at the socket failed, or that the stream was of another shape. A
  frame that changes the size has a `live-size` record with the new `size`,
  the one it `was`, and the `frame` type it came in; one ignored on iOS
  also has `ignored`. The socket has a `live-open` record when it opens and
  a `live-close` record when it stops: `by` (`worker` with its close
  `status`, `loupe`, `eof` or `error`), `uptimeMs`, and the `pings` and
  `pongs` it answered.

### Agent input

`/api/input` and `/api/sequence` reach a Revyl device through an open
session (a viewer, a recording or another holder). An agent's gesture joins
the same queue as the viewer's touches, behind whatever is already waiting,
and goes out the same way. With no session the call answers 409 and says to
open the device in a viewer.

- The call answers once Revyl has, with Revyl's result: 200 when it acted,
  502 when it refused or failed. A viewer's input, by contrast, returns at
  once.
- Coordinates are stream pixels, as for every target, and are mapped like a
  viewer's touches: pixels on Android, points on iOS. The target reports the
  stream's size as its screen size, so the event log, the agent cursor,
  overlays and flags place a Revyl point, and a flag records the size.
- `tap` sets where `text` types next, as a viewer's tap does. `text` before
  any tap answers 409. An agent's text is its own call: it does not join a
  viewer's typing, and a viewer's typing does not join it.
- `swipe` is a drag from the first point to the second, and `ms` is ignored.
  Neither the proxy's drag body nor `revyl device drag` takes a duration, and
  `revyl device swipe`, which does, takes a direction instead of an end point.
- `key` takes 3 (Home), 4 (Back, Android only), 66 (Enter) and 67
  (Backspace).
  Any other keycode answers 501, naming the ones the device takes. `button`
  takes `home`, and `back` on Android; `recents` and `lock` answer 501, and a
  name outside the button table answers 400 as on every target.
- An agent's gesture counts against the 32-gesture limit, text included, and
  past it is refused with 502.
- If the session closes before the gesture is sent, the call answers 409. If
  it closes while the gesture is in flight, the 409 says the gesture may have
  landed. A gesture still waiting when the 10 s request timeout runs out is
  taken off the queue, so it does not land after the agent was told it failed.
- Tap or wait by `match`, `expect` and `scroll` read the UI tree with
  `revyl device hierarchy`, one CLI round trip per read. None of the three
  has been tested on a Revyl target yet. `pinch`, `rotate`,
  `reclaim`, `hardwareKeyboard` and `openURL` answer 501, and so does
  `launch` on Android.

### UI tree and screenshots

- `/api/ui` reads `revyl device hierarchy --json`, which wraps the worker's
  own dump in a string: uiautomator XML on Android, and on iOS a format Revyl
  does not document. On a live iOS session (revyl-cli v0.2.116, December
  2026) it was a JSON list of elements with `type`, `AXLabel`, `AXUniqueId`
  (the accessibility identifier, loupe's `id`), `AXValue`, `enabled` and a
  `frame` in points. loupe also reads XCUITest's XML page source and
  WebDriverAgent's field names (`label`, `name`, `rawIdentifier`, `rect`), in
  case a worker serves those.
- Bounds are stream pixels while the session is open, the space taps take.
  With none they are Revyl's device units, points on iOS, and no tap can use
  them until a viewer opens the device. The live iOS session measured
  440×956 points, the `screen_width` and `screen_height` Revyl reports.
- `/api/screenshot` runs `revyl device screenshot --out` and answers PNG,
  re-encoding the worker's image when it is another format. The image is in
  screen pixels, not the tree's units: 1320×2868 on that 440×956 session.

### iOS: install and launch

- `/api/install` on a Revyl iOS simulator takes a simulator `.app`, zipped
  as for a local simulator. loupe reads its bundle ID, finds the account's
  iOS app of that name with `revyl app list` or makes one with
  `revyl app create`, uploads the build with `revyl build upload`, and
  installs that build with `revyl device install`. Each install is a new
  build on the account. The answer's `output` is the install command's
  JSON without its `app_url`, a download link for the build that stays
  valid for 7 days.
- `launch` runs `revyl device launch <bundle> --session-id <id>`, with each
  launch argument as its own `--launch-arg=<arg>`. A bundle that is not
  installed answers 404 `notInstalled`. `relaunch` answers 400, and the
  answer never says `relaunched`: loupe cannot tell whether the app was
  running.
- A launch extension can hand the launch arguments and ask for a tunnel from
  the device back to this Mac. See
  [extensions.md](extensions.md#on-a-revyl-ios-simulator). The tunnel is a
  `revyl device tunnel` process, one per session, and loupe stops it with
  the device or when no registered extension names its port.

Install, launch with an extension's arguments and a tunnel, `/api/ui`,
`/api/screenshot`, adopting the session after a restart and `DELETE
/api/revyl` ran against a live Revyl iOS simulator with revyl-cli v0.2.116.
Agent input is tested against the fake device proxy and CLI, not yet against
a live device.

### What it does not do

`/api/install` on Android, logcat, crashes, settings and the clipboard
answer 501. The lifecycle routes under
`/api/devices` answer 422 `notSupported`; stop a device with `DELETE
/api/revyl`.

## Phone keyboard on Android

`hardwareKeyboard` on an adb device or a running AVD makes Android treat the
phone as having a physical keyboard, so it hides the on-screen keyboard while
you type from the viewer. Typing still goes in as text and key events.
`/api/input`'s `text` and `key` use the same path while a session is open, and
`adb shell input` when none is.

- It needs a session: with none, the switch answers 409.
- It lasts as long as the session. When the target's last stream closes the
  setting clears and the next phone to connect keeps its own keyboard.
- Turning it off brings the on-screen keyboard back.
- A key sent right after a burst of two or more characters waits for the text
  to land: 300ms plus 20ms each, capped at one second. A paste or a predicted
  word waits; a single keystroke never does.

## Clipboard

### Android

Copies on the device are offered to the viewer as a banner to tap, and the
viewer can set the device clipboard.

### Simulators

- A paste is typed, not Cmd+V, because iOS asks before an app reads what
  another process put on the pasteboard. Text with a character that has no key
  fails before anything is sent.
- `POST /api/drop` pastes an image into a text field through the edit menu. It
  taps the field, raises the menu, taps Paste, then reads the field back.
  `verified:true` means the field's value changed; `verified:false` means the
  field had no value to compare. Errors:
  - `noPaste`: no Paste item appeared, for example on a static label.
  - `pasteFailed`: two attempts left the field unchanged.
- A drop waits up to 5s after an app launch for its tree to read, since taps
  sent in the first 1.2-2.5s are lost. Straight after a launch it can still
  miss: one of five drops answered `noPaste`.
- A drop takes 2.5-5s.

### Safari

Safari gives access to the clipboard only inside a tap. Copy from device and
Paste to device each need a tap, and iOS shows its own Paste callout when
another app set the clipboard. All four paths ran in Safari against an
emulator and a simulator; none has run on a real iPhone.

### Shared clipboard

With `sharedClipboard` on (`-shared-clipboard`, off by default, applies
immediately), every copy replaces one shared value, and it is written to every
other target with a session and to the Mac. The source can be a target with a
session or the server's Mac.

- A target with no session misses it. Opening a session writes the current
  value to it, unless that target is where the value came from.
- Peer targets are never written, since their owner holds them.
- A copy carrying `org.nspasteboard.ConcealedType`, `TransientType` or
  `AutoGeneratedType`, which password managers set, is reported as
  `confidential` and stays on the Mac.
- It needs a simcap built with `hostpasteboard` (check `-caps`); run
  `make simcap` otherwise.
- Steps are traced as `kind:"clipboard"` with lengths only, never text.

Servers share it over `/api/clipboard/shared` (`docs/agent-api.md`). A hub
bridges its value to every peer that also has `sharedClipboard` on. Each server
writes only its own targets and its own Mac. Order is arrival order on each
server, and a same-millisecond tie goes to the larger id. Two copies made at
once on two servers each take the other's, and the servers hold different
values until the next copy.

Handset's Device > Share Clipboard toggles `sharedClipboard`. When the server is
on another Mac, Handset also syncs that Mac's pasteboard, skipping the same
three password-manager types. When the server reports `hostPasteboard` in
`GET /api/config`, meaning it mirrors this same Mac, Handset leaves the
pasteboard alone.

## Full screen

Full screen in the overflow menu hides every control and the bezel and fits the
stream to the whole page. Hold the handle at the top edge to leave.

In a Safari tab the address bar stays, because iPhone Safari only lets video go
full screen. Opened from the Home Screen, the page asks for no Safari bars
(`apple-mobile-web-app-capable`); that has not been tried on iOS 27.

## Device frames

`GET /api/frame` describes the bezel to draw around a stream, and
`/api/frame/asset` serves the images it names. A target without a framer
answers 501, as synthetic does.

| `source` | Where it comes from |
| --- | --- |
| `skin` | The SDK skin, exact art and exact geometry: an emulator's from its AVD, a physical Android device's by model name. Xcode's chrome for a simulator, and for a physical iPhone the chrome of the simulator for its model |
| `derived` | A generic bezel around what an Android device reports about itself |

- **Skins** are read from the installed SDK and never vendored, since the
  Android SDK terms restrict redistribution. An emulator's comes from its AVD's
  `skin.path`. A physical device's is `<sdk>/skins/<model>/layout`, the model
  lower-cased with spaces as `_` (`Pixel 8 Pro` is `pixel_8_pro`), with the SDK
  found from `ANDROID_HOME`, `ANDROID_SDK_ROOT`, `~/Library/Android/sdk` or
  `~/Android/Sdk`. The SDK has skins for Google's devices only, and none at
  the top of a fold's skin directory. On a machine without that skin, for any
  other model, or when a skin read fails, the frame falls back to `derived`.
- A **physical Pixel's skin** is drawn at the skin's display size, and the
  client scales the stream into it, so a Pixel rendering below its panel's
  resolution still fits. A `wm size` whose shape differs from the skin's
  display by more than 1% gets a derived frame instead. The skin carries no
  cutout, so the punch hole a derived frame draws is not shown.
- **Derived** frames use `wm size`, `wm density` and the display cutout. A
  device does not report its corner radius, so only a skin carries a real one;
  a derived frame uses a chosen bezel width and radius.
- **Rotation.** `/api/frame` answers for the orientation the device is in.
  `rotation` is the number of clockwise quarter turns the client applies to the
  art, and the geometry in the response is already turned. While a turned skin
  frame is shown, the client rechecks every 3s so a flip between the two
  landscapes redraws.
- A **derived frame does not turn**: the client hides it in the other
  orientation.
- **Simulators** use Xcode's DeviceKit chrome, read in place. A Duo answers
  with the lit panel's frame, so it changes when the fold changes.
- A **physical iPhone** uses the chrome of the simulator device type whose
  `modelIdentifier` is the phone's devicectl `productType`, rendered once and
  shared with simulators of that type. An iPad or a model Xcode has no device
  type for has no frame. The frame is always upright with no
  `contentRotation`, and the client hides it when the stream is not portrait.
- A **turned simulator** keeps its picture's size: the content is drawn turned
  inside it, and the frame's geometry and art stay upright. `contentRotation`
  is the number of clockwise quarter turns that show the picture and the frame
  together upright: `(4 - orientation) % 4`, so 3 for landscapeLeft (rotate
  `to` 1) and 1 for landscapeRight (`to` 3). It is omitted when upright. The
  stream's size does not change, so no init is resent.
- The **web client turns a simulator's picture** by `contentRotation`, with
  the bezel when one is shown and alone when it is off. It reads the field from
  `/api/frame` when the pane first loads its frame, again on every `rotate`
  event published to the target's viewers, and every 3s while the page is
  visible, which catches a turn made in Simulator.app. A pointer or wheel on the turned
  picture is turned back into the stream's portrait pixels before it is sent,
  the same device pixels `/api/input` takes, and an agent's touch and cursor
  markers are turned forward onto the picture. The inspect overlay, flag
  regions and extension overlays are still drawn unturned.
- **Android** also sets `contentRotation` when an app locks the device another
  way than its display (`ContentRotationFor`). The web client does not apply
  it there: an Android picture already follows the display's turn, and the
  bezel turns by `rotation`.
- The art is cached and ETagged. It is about 230KB for a Pixel.
- The frame is **on by default in the client** (`frameWantedFrom`). The
  toggle turns it off and keeps that in `loupe.frame`. It costs about a tenth
  of each axis of the screen.
