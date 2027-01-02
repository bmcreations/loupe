# Apple simulators and physical iOS devices

Loupe supports iOS, tvOS and watchOS simulators and physical iPhones and iPads. A paired phone
streams over USB, or over Wi-Fi from iOS 27; touch below iOS 27 needs an
XCUITest runner. Android targets, the phone keyboard, the clipboard and device frames
are in `docs/targets.md`.

## Install simcap

Both need simcap, an Apache 2.0 Swift helper from
[bmcreations/simcap](https://github.com/bmcreations/simcap). loupe runs
without it, with Android targets only.

| Command | Result |
| --- | --- |
| `make simcap` | Clones it into `.build/simcap-src`, builds it with Xcode and writes `.build/simcap`. Enough for simulators. |
| `make simcap TEAM=<team id>` | The same, signed with your Apple Development identity. Streaming a phone needs this (see "Sign simcap with a team"). |
| `brew install --HEAD bmcreations/tap/simcap` | Builds the same source ad hoc onto PATH. Enough for simulators. |

`-simcap` overrides the path. simcap is not part of `make build`.

simcap uses private frameworks that ship with Xcode (CoreSimulator,
SimulatorKit, AccessibilityPlatformTranslation), loaded from your own Xcode
install. Apple does not support them, and an Xcode update can break simcap
until it is fixed. If simcap stops building or launching after an update,
file an issue on its repo.

## Apple simulator targets

Every available iOS, tvOS or watchOS simulator has a `sim:<udid>` target.
Opening it boots it if needed. Install the runtime in Xcode’s Components
settings and rebuild simcap for Watch orientation, Crown turns and TV
Play/Pause. Slim boot settings apply only to iOS.

- **Simulators are listed only when simcap is built.** Without it they would
  be in the picker and fail every open with "simcap is not built".
- The list refreshes every 5s. A failed listing keeps the last one rather
  than marking every simulator missing. That holds at startup too: when the
  first listing fails or hangs (each listing gives up after 5s), loupe still
  polls, and the simulators appear once a listing works. The log gets one
  warning when listing starts failing, one when the error changes, a
  reminder at most once a minute, and one line when it recovers, with the
  number of failed attempts. The warning carries the first line of simctl's
  stderr.
- **A simulator shut down outside loupe** (`simctl`, Device Hub, Simulator.app
  quitting) is picked up by that refresh. Its input helper is restarted the
  next time the simulator is booted or driven, so `ui` and input work again
  without restarting loupe. A simulator that still has no framebuffer answers
  502 with a message saying to retry in a few seconds, or to shut it down and
  boot it again through loupe.
  Boot and Open do not wait for that refresh: each re-reads the simulator's
  state first (one `simctl list`, about 0.1s), so a boot right after an
  outside shutdown boots it. During `Shutting Down` the boot waits for the
  shutdown to finish, up to 10s. `ui` and input still follow the 5s refresh.
- **After `simctl create`**, pass the new `sim:<udid>` directly to boot.
  A lookup of an unknown simulator asks simctl before answering 404, at
  most once every 2s. It waits up to 3s in all, including any rescan already
  running.
- `GET /api/targets` waits for simctl, up to 1s and at most once every 2s,
  only when a simulator was created or deleted since the last listing or no
  listing has succeeded. So `simctl create` then `GET /api/targets` shows the
  new simulator. Otherwise it answers from the last listing, and starts a
  refresh in the background when that is at least 2s old. A simulator booted,
  shut down or renamed outside loupe can take until the next 5s poll to show.
- **A first boot** after `simctl create` or an OS update migrates data and can
  outrun a boot's `wait`. The 504 then says the simulator is still booting,
  with simctl's state and the time waited, and the boot goes on. `GET
  /api/devices/boot?target=sim:<udid>` watches it (`state` `booting`, then
  `up`). Before driving it, `POST /api/devices/boot` again: that waits for the
  same boot, answers 200 once it has finished, and runs loupe's setup after a
  boot (the input helper, the Device Hub check), which a caller that only polls
  `GET` skips. Until then the simulator is not "already running", even once
  simctl lists it `Booted`. Wait for that 200 before shutting it down too:
  a shutdown about a second into a boot has left simulators unable to read
  their accessibility tree on every later boot.
- **Shut Down and Delete** in the picker stop a simulator and remove it. A
  stopped simulator refuses a reopen while the stop runs and for 10s after
  it. A deleted simulator is
  dropped from the list at once, not left as a dimmed `missing` row. One
  deleted outside loupe is dropped at the next refresh, and its freeze state
  goes once its device directory is gone and no `launchd_sim` runs for it, so
  a listing that misses a simulator for one refresh keeps its last use.

### Apple TV and Apple Watch

Use **New device → Apple** and pick the runtime first. Apple TV and Watch
have their own groups in the drawer. An Apple Watch can run on its own.
Loupe does not set up a paired iPhone.

| Simulator | Viewer | `button` names for the CLI, MCP and `POST /api/input` |
| --- | --- | --- |
| Apple TV | Use the directional pad or arrow keys. Return selects the focused item and Escape goes back. | `up`, `down`, `left`, `right`, `select`, `menu`, `playPause`, `home` |
| Apple Watch | Tap or swipe on the screen. The three buttons turn the Digital Crown up, press it and turn it down. | `crownUp`, `crown`, `crownDown`, `home`, `lock`, `appSwitcher` |

On Apple TV, move focus with the remote and check `focused` in `/api/ui`
before sending `{"action":"button","button":"select"}`. A screen coordinate
doesn’t select a TV item. On Watch, `crown` and `home` both press the Crown.

When the system names the frontmost app but lists no children, Loupe samples
the screen with accessibility hit tests. The response carries `probed: true`
and MCP labels it partial. A small control can fall between samples, and a
playing video may expose only its app. A missing node in that response
doesn’t establish that a control is gone.

### What works on iOS

| Feature | Behavior |
| --- | --- |
| Video | Honours `maxSize`: the longer side is scaled down, so a simulator uses about the same bandwidth as an Android device capped at 1080. |
| Input | Taps, swipes, Home, Lock, app switcher (two Home presses) and typing, from the viewer and `/api/input`. Works with no viewer session open. |
| Long press | `/api/input {"action":"longPress","x","y","ms"}` holds one finger still for `ms` and lifts it. 1000 ms opened a Home Screen icon's menu 3 times out of 3. The lift is sent even if the request is cancelled. |
| Terminate | `/api/input {"action":"terminate","package"}` is `simctl terminate`. An installed app that is not running is a success; a bundle the simulator lacks is 404 `notInstalled`. |
| Coordinates | `/api/input`, `/api/ui` and `/api/screenshot` use framebuffer pixels. Touches in the stream are scaled up for you. |
| Two fingers | The stream turns a second finger into a two-point gesture, which zoomed a photo in Photos. `/api/input {"action":"pinch","x","y","scale"}` runs the same gesture, spreading over 30% to 60% of the screen's short side for a scale of 2. No rotation. |
| Scroll | A wheel or trackpad scroll from a viewer drags one finger and lifts it when the deltas stop. A unit drags 14% of the screen's height. The finger lands only past about 20 points, so a nudge never taps. A trackpad's momentum carries it, so a flick ends without a second fling. At the edge it lifts and grips again where the scroll began. 3 units moved Settings' list 37% of the screen. |
| `/api/ui` | The accessibility tree of the frontmost app, SpringBoard on the Home Screen. A node's `center` goes straight into `/api/input`. The label is `text`; a text field's contents or placeholder are `value`, which Android never sets. After a boot, the first accessibility request waits up to 6 seconds for SpringBoard to start, then answers 503 if it has not. Just after a launch or while SpringBoard restarts, the read waits up to 3 seconds for an app to come to the front, letting a dump already underway finish, then answers 503 with `Retry-After: 2`. If every read answers 503 on the Home Screen, shut down the simulator and boot it again through loupe. If that happens on every boot, delete the simulator and create a new one. |
| Bitrate | Adaptive bitrate changes the encoder in place, with no restart or keyframe wait (see Adaptive bitrate in `docs/architecture.md`). |
| Keyboard | Opening the phone's keyboard from the viewer hides the simulator's on-screen keyboard, so it does not cover the lower half. |
| Open URL | `https` links open in the app that claims them (below). |
| Drop | A picture dropped on a text field is pasted (below). |
| Push | `POST /api/push` hands an APNs payload to an app, as `simctl push` does (below). |
| Rotate | `/api/input {"action":"rotate"}` turns a booted simulator through CoreDevice's orientation control (Device Hub's rotate buttons). `to` is 0..3 counter-clockwise quarter turns, 1 landscapeLeft; with no `to` it steps one. The framebuffer keeps its size and the content is drawn turned inside it. Needs a simcap with `orient`. |
| Install | `/api/install` with a simulator build, as a zipped `.app` or an `.ipa` (`docs/agent-api.md`). The MCP `install` tool and `loupe install` also take the `.app` directory and zip it; an HTTP caller still zips it. |

**`occluded` catches only part of what is covered.** With Settings' search
open, the root list is still in the tree under the results, and tapping a
covered row opens the wrong thing. A node is marked `occluded` when another
element answers at its centre or the centre is off the screen, and
`?interactive=1` drops those. The check follows the accessibility tree, not
the pixels, so blank space drawn over a row does not mark it.

**Bars that list no children are filled in by hit tests.** A navigation
bar or tab bar can reach the tree as a `Group` with no children while its
buttons answer a hit test: Flipcash's Chats bar dumped as `Group` id `Chat`,
and its "+" and every tab were missing. loupe hit-tests along each childless,
visible `Group`, `Toolbar` or `TabGroup` and adds what answers inside it as
its children, in reading order, so a `match` on `BackButton` or
`new-chat-button` finds them. A group that answers at its centre as itself
is taken for a leaf and costs one probe. It runs at most 96 hit tests a dump,
and added about 90ms on Chats. Settings' root and General dumped the same
nodes as before.

**Web pages are found by hit tests too.** WebKit renders a WKWebView's
page, Safari's included, in its own WebContent process, and the simulator's
accessibility never links it to the app: Safari on tv.apple.com/search
dumped only Back, Page Menu, Address, refresh and Tabs. simcap hit-tests a
4x8 grid at points no native leaf covers, climbs each hit in a WebContent
process to the page, a `Group` titled with the page's title, and adds the
page under the application. That page went from 6 nodes in 10ms to 48 in
90ms, and a `match` on the link `Movies` opened the Movies page. A page node
whose center is outside the page's frame is `occluded`: a link centered
between the page's bottom edge and Safari's toolbar did not open from a tap.
A web view smaller than a grid cell, about 100x109 points on iPhone 18 Pro,
can fall between the points. Page nodes never carry `focused`, since WebKit
calls every one of them focused. Only Safari has been measured. Needs simcap
with bmcreations/simcap#17, and bmcreations/simcap#18 for the `occluded` page nodes.

A dump takes 90-100ms on the Home Screen, about 50ms of it the web page
grid, since open wallpaper leaves most grid points to test, and under a
second on a busy screen, and 1-4.6s the first time after the input process
starts. The input process stops after two minutes idle and restarts on the
next command.

**A Flutter `Semantics` that sets only `identifier`, wrapped around a button,
had no id on a simulator in the build checked (Flutter 3.50.0, debug).**
Around an `IconButton` it gives Android a `View` with the id (#134), but a
simulator's `/api/ui` shows the Button with no id, and `tap id=` answers
`noMatch`. Flutter's iOS embedding does not make a semantics node an
accessibility element when it carries only an identifier (`SemanticsObject.mm`
in Flutter 3.50.0), and the simulator's accessibility translator hands simcap
elements only. On an iPhone 17 simulator with iOS 27.2, simcap's reads did not
return the id: no element in the tree carried it, the hit test at the button's
centre answered the button without it, and the parent read returned nothing
for any element. These layouts kept the id, and `tap id=` ran the action on
each of two tries:

| Layout | `/api/ui` |
| --- | --- |
| `Semantics(identifier: 'send', label: 'Send', button: true, child: ExcludeSemantics(child: IconButton(...)))` | Button "Send", id `send` |
| `MergeSemantics(child: Semantics(identifier: 'send', child: IconButton(...)))` | Button "Send", id `send` |
| `Semantics(identifier: 'close', button: true, label: 'Close', child: GestureDetector(...))` | Button "Close", id `close` |
| `Semantics(identifier: 'message', child: TextField(...))` | TextField, id `message` |

Setting `label` and `button: true` without `ExcludeSemantics` is not enough:
`/api/ui` then lists two Send buttons with the same bounds, the one with id
`send` marked `occluded` because the `IconButton` answers the hit test, and
`tap id=send` answers `noMatch`. In the layout from #134, `text=Send` matched
the button and sent the message.
A cabled iPhone reads its tree another way and was not checked.

### Waiting for a launched app

`ready` on a launch or an install
([agent-api.md](agent-api.md#waiting-for-a-launched-app)) waits until the app
is frontmost and its tree has stopped changing:

```sh
loupe launch "sim:<udid>" com.example.app --expect "Sign in"
loupe install "ios:<udid>" build/Demo.app --launch --expect "Sign in"
```

| Target | `ready` proves | It does not prove |
|---|---|---|
| Simulator | The launched bundle is frontmost and its tree held still. | That a frame was drawn, or which screen. A splash with a still tree passes. |
| iPhone over USB | The launched app is running and frontmost, and its tree held still. | That a frame was drawn, which screen, or that it is the same process the launch started. A system permission prompt is not detected. |
| iPhone over Wi-Fi | Nothing: refused with `readyUnsupported`, before anything is installed or launched. | |

iOS reports no `drawn` timestamp. Send `expect` to wait for a particular
screen. If Loupe cannot identify the frontmost app, a stable tree alone
cannot satisfy the wait. It could belong to another app.

Start with the default 10-second deadline. A USB wait needs at least two
samples. In ten cold launches of one test app on an iPhone 16 Pro running
iOS 27.2.1, the median wait after launch was 3.5 seconds and the longest
was 5.4 seconds. These times exclude installation and launch. If your app
needs longer, set `--ready_ms` in milliseconds.

The failure codes are `exited`, `canceled`, `notForeground`, `noTree`,
`expectMissing` and `unsettled`, and on a simulator `promptBlocked`.

### Boot with fewer background daemons

`-simulator-slim` (config `simulatorSlim`) boots a simulator with 168
background daemons disabled. On an iPhone 17 Pro it cut memory footprint from
about 8.9 GB to 2.8 GB. Frame rate did not change, so it is a memory setting,
not a smoothness one.

- It applies only to boots loupe performs. A simulator already booted, or
  booted from Xcode, keeps what it last booted with.
- iOS 18.5 and newer. Older runtimes are left alone.
- `com.apple.assetsd` stays on: it is the Photos library, which `/api/media`
  needs.
- Turning the setting off re-enables only the daemons loupe disabled, so
  overrides you set another way stay.
- Each slim boot traces `{"kind":"simulator","action":"slim"}` with `wanted`
  and `honoured`. `honoured` is read back from the simulator and is the only
  evidence a slim boot took.

### Idle freeze and shutdown

A simulator nobody is using can be frozen, then shut down. Both ship off:

| Setting | Default | Flag | Effect |
| --- | --- | --- | --- |
| `simulatorPauseSec` | 0 | `-simulator-pause` | Seconds unused before the simulator is frozen; 0 never freezes |
| `simulatorShutdownSec` | 0 | `-simulator-shutdown` | Seconds unused before the simulator is shut down; 0 never |

Each takes 0 or 60 to 86400. With both set, the shutdown must come after the
pause. Both are in the config file and `/api/config`, and apply immediately.
The design was tested at 300 and 1800.

Freezing stops the simulator's `launchd_sim` and every process under it with
SIGSTOP. In the spike behind this feature, a freeze took 209 ms at most and a
thaw 176 ms, over trees of 73 to 96 processes.

Only a simulator a loupe server booted slim (`simulatorSlim`) is frozen. One
booted from Xcode or a terminal is left alone, and nothing is frozen while
Simulator.app or Device Hub is open; either one starting thaws every frozen
simulator. The Device Hub check also reads the flag in
[Device Hub and buttons](#device-hub-and-buttons). loupe's own input helper
raises that flag when it sends input through CoreDevice, and the flag stays up
until the simulator shuts down. Once this server's helper has taken that
route, the flag is not read, and Device Hub's process is what keeps such a
simulator awake. After a server restart, a simulator with the flag up freezes
only once that server has started its input helper for it. Any call through
the helper does that: `/api/ui`, `/api/screenshot`, a tap, swipe, key, button,
rotation or posture change, and the clipboard. A `launch` or `terminate` runs
through `simctl` and does not count. The idle check never starts the helper.

A simulator counts as in use while it has a session (a viewer or a
recording), a `/api/logcat?follow=1`, a live claim, or the hands-off mark, and
for any call that reaches it. Every loupe server on the host shares the last
use, so a simulator another server is driving is not frozen.

- **Frozen** means nothing in the simulator runs. The next call that reaches
  it, an open, or taking a claim thaws it first. `/api/targets` and
  `GET /api/devices/boot` never thaw one: they report `paused: true`. A
  thaw that fails answers 502 `simulator did not thaw` and the next call tries
  again.
- **Shut down** counts from the last use, so a frozen simulator keeps ageing
  and is thawed only to be shut down.
- Booting any simulator thaws every frozen one first, since a boot beside a
  frozen simulator stalls. They stay awake for one `simulatorPauseSec`.
- A server that exits thaws what it froze, and one that starts thaws what a
  crashed server left frozen. One shut down outside loupe is thawed once
  the listing shows it `Shutting Down`, so the shutdown can finish.
- Every server on the host shares the freeze state in
  `~/Library/Application Support/loupe/simfreeze`. It is not under
  `~/Library/Caches`, which macOS may purge while a simulator is frozen.
  A freeze marker that does not parse is thawed only when this state's boot
  record names the stopped `launchd_sim`; otherwise the thaw answers 502 and
  the marker stays.
- Each freeze, thaw and idle shutdown is traced as `kind: "sim-pause"` with
  `action` (`freeze`, `thaw`, `thaw-all`, `shutdown`), `tookMs` and `procs`.
  A freeze or shutdown waits up to 5 s for a `simctl list` that covers the
  simulator (`listingWaitMs`); one that outlasts the wait is traced as
  `deferred` and left for the next pass.

Only loupe thaws a frozen simulator. `xcrun simctl launch`, `install`,
`spawn`, `io` and `openurl`, Xcode's Run and Test, and the Device Hub hang
against one until a loupe call thaws it, and `simctl list` still shows it
`Booted`. Such a hung call may leave CoreSimulatorService degraded for the
whole host, so avoid them:

- Claim the simulator first (`POST /api/claims`). Taking a claim thaws it and
  a live claim keeps it awake. The lease lapses 10 minutes after the holder's
  last call, so an `xcodebuild test` longer than that must keep calling loupe
  (any `?target=` call), or the simulator freezes `simulatorPauseSec` later.
- Check `paused: true` in `/api/targets`; any loupe call on the target thaws
  it.
- `simulatorPauseSec` 0 turns the freeze off.
- Booting a simulator outside loupe while others are frozen can stall the
  new one until loupe thaws the others, which it does when a listing first
  shows the new simulator booting. Listings run every 5 s, but that is not a
  bound on the stall: a listing that fails or hangs, or no loupe server
  running, holds the thaw back. Boot through loupe, which thaws first.
- A loupe build from before this feature, such as a spare server from an
  older worktree, is an outside caller too: it neither records use nor thaws.
  Do not run one against simulators while a newer server has the freeze on.

### Device Hub and buttons

Xcode 27 replaced Simulator.app with Device Hub. While it holds a simulator
through the legacy HID client, Home and keys answer `ok` and do nothing.
simcap normally sends input through CoreDevice, as Device Hub does, which
goes around the hold. Only if simcap cannot open that route does the legacy
client apply:

- On a simulator this server booted or has reclaimed once, a button or key
  that finds the hold takes the simulator back and then goes through. This
  restarts backboardd and relaunches the front app: it takes about 10s, what
  the app held in memory is lost and the other apps close. It holds until
  Device Hub is relaunched.
- On any other simulator the answer is 409 with `code: "hubHeld"`, since
  someone else may be using it. The viewer asks before sending
  `/api/input {"action":"reclaim"}`.
- Each reclaim is traced as `kind:"agent"`, `action:"reclaimed"`, with
  `tookMs` and `reopened`.

### Universal links on a simulator

`simctl openurl` hands every https URL to Safari. loupe works out which
installed app claims the link and opens it there, as a tap on the link would.
An app is a candidate when its `associated-domains` entitlement has
`applinks:<host>` (or `applinks:*.<domain>`) and the host's
apple-app-site-association file includes the URL's path. The file comes from
Apple's CDN, then from the host's `/.well-known/`.

If nothing claims the URL, the file cannot be fetched or the helper fails,
the URL goes to `simctl openurl`. A custom scheme such as `flipcash://open`
also goes through `simctl`. `/api/input`'s open-URL action reports the app's
bundle ID as `started` (`docs/agent-api.md`).

### Drop a picture on a field

Dropping an image on a text field in the viewer pastes it there. A photo or
video dropped anywhere else goes to the device's library (Photos). Both are
iOS-simulator behaviors. The routes and error codes are `POST /api/drop` and
`POST /api/media` in `docs/agent-api.md`.

### Push notifications

`POST /api/push` sends an APNs payload to an app on a simulator, so a flow that
starts from a notification can run without a server. A physical iPhone needs
real APNs and answers 501. The route, its errors and the claim rules are in
`docs/agent-api.md`.

- The body is a JSON object with an `aps` object, 4096 bytes at most.
- **`"mutable-content": 1` inside `aps`, with an `alert`, is what makes iOS run
  the app's notification service extension.** Without it the extension is
  skipped and the banner shows the payload as sent.
- `Simulator Target Bundle` is not needed in the payload. `?package=` decides
  the app, as the argument does for simctl.
- Only an app's remote push is covered. VoIP, complication and File Provider
  pushes are not.
- A banner appears only if the app has notification permission. A foreground
  app gets its delegate callback instead. A 200 means simctl accepted the push.
- Over HTTP the bytes go to simctl as sent. The MCP tool and `loupe push` take a
  JSON object and encode it again: key order can change, and an integer above
  2^53 loses precision.

### Confirm a simulator request from Handset

Open the simulator in Handset and choose **Device Controls → Face ID**
(or **Touch ID**). Enroll the simulator if needed. Save your work before
choosing a test app. Loupe restarts it with the simulator input helper.

Turn on **Prompt Automatically** for this session. When the selected app
calls `LAContext.evaluatePolicy`, Handset asks you to confirm on your own
device. The simulator accepts the result once, for up to 30 seconds, while
the same request is pending. Leaving the device in Handset clears the opt-in.
Use the manual controls for apps opened outside Loupe or for other prompts,
such as a Keychain access that doesn't call this API.

**Live Activity** adds a shortcut back to the session. To receive alerts
while Handset is in the background, set up
[APNs token authentication](https://developer.apple.com/documentation/usernotifications/establishing-a-token-based-connection-to-apns)
for Handset on the Mac paired with your phone. When the device is on
another Mac, only the hub needs the key. Use a key authorized for
`dev.bmcreations.loupe.handset` in the environment of the installed app.
Keep the key outside the checkout. In the user’s Application Support
folder, save `loupe/handset-apns.json` with your Apple team ID, APNs
key ID and absolute key path.

```json
{
  "teamID": "<team ID>",
  "keyID": "<key ID>",
  "keyFile": "/path/to/key.p8",
  "production": false
}
```

Set both files to mode `600` and restart Loupe. Use `false` for development
builds and `true` for production. The app needs the Push Notifications
entitlement and an embedded Live Activity extension.

Loupe watches the selected app for up to 15 minutes after Handset leaves
the foreground. It sends a generic alert without the app name, device
name or request ID. Tap the activity to reopen Handset. Handset checks
for a current request before asking for a new biometric confirmation.

### Test a simulated match on a physical iPhone

The [RequestCheck fixture](../internal/target/ios/testdata/RequestCheck.swift)
displays a test result on an unlocked iPhone. Build it as an iOS 17 or later
development app with `DEBUG` enabled. Install it on the receiving phone.
Pair Handset with the Mac that can launch it or with a hub paired to that Mac.

1. In Handset, open the receiving iPhone and choose **Device Controls →
   Camera & Face ID**. On a Touch ID device, choose **Camera & Touch ID**.
2. Turn on **Face ID Test** or **Touch ID Test**, then choose RequestCheck’s
   bundle ID under **Development Apps**. Loupe restarts the app. Camera
   sharing can stay off.
3. Turn on **Prompt Automatically** and close the controls. Tap **Request Now**
   in RequestCheck and confirm on the phone running Handset. For a background
   test, enable **Live Activity**, tap **Start 15-second test**, then go Home
   on the Handset phone. Tap the alert to return and confirm.
4. Look for **Test matched** in RequestCheck. Choose **End Test** in
   Handset to reopen RequestCheck without the test session.

RequestCheck creates a new request ID for each test and accepts a reply
only for that launch and request. Canceling, leaving RequestCheck or waiting
30 seconds ends the request. Loupe checks the receipt before reporting a
match. An app that uses only the iOS authentication APIs needs a separate
debug test path to exchange these events. The result has no effect on
device unlock, Keychain access or system authentication.

### Confirm a test order or sign-in

Run `internal/target/ios/testdata/build-checkout.sh /tmp/requestcheck` and
install the resulting `RequestCheck.app` on an iOS simulator. For a physical
iPhone, set `PROFILE` and `IDENTITY` for development signing and pass
`iphoneos` as the second argument.

To test sign-in and checkout after a normal launch, turn on
**Device Controls → Automatic Requests** in Handset. Open **Checkout Test**
on the remote Home Screen. Tap **Sign In** to simulate a login or
**Place Test Order** to review the $24 order.
Handset remembers the setting for this Mac and device.

For a manual test order on either target, open **Payments → Test with
Face ID** in Handset, then tap **Request Confirmation** in RequestCheck.
Review the $24 order in Handset and use Face ID to approve it, or choose
**Decline** or **Cancel**. RequestCheck acknowledges the result without opening a wallet.

### Text size, appearance and the status bar

`/api/settings` on a booted simulator has `contentSize` (the twelve text
sizes, AX1 to AX5 included), `darkMode`, and `pinnedStatusBar`, which pins
the clock to 9:41 with full bars and battery for screenshots you will compare.
The viewer's settings panel shows them, text size as a dropdown. They go
through `simctl ui` and `simctl status_bar`, so a running app sees each change
live. An agent’s changes to all three revert when its claim ends, even
across a server restart. Viewer changes stay in place. To keep an agent’s
change, include its id in [`keep`](agent-api.md#settings-under-a-claim).

### An iPhone Duo

A Duo streams whichever panel is lit, so a folded Duo does not stream black.
The viewer's fold button changes posture (`/api/settings` offers `posture`
as `closed` or `opened`; a fold takes about 2.4s and an unfold 1s), and
`hingeAngle` sets the hinge to a degree (`docs/agent-api.md`, Device settings). Every
other simulator answers 501 to a posture change.

### Untested

- Two fingers from a real viewer on a phone.
- Wheel scroll on a phone, through CoreDevice or the XCUITest runner.
- Typing from an iPhone: autocorrect, dictation and a held Backspace are
  unmeasured.
- The swipe gesture and the overlay in a browser through the self-signed
  address, Safari on a real iPhone and VoiceOver.

## Physical iOS devices

Streaming works over a cable, and over Wi-Fi from iOS 27. Input depends on
the iOS version, below.

Every iPhone and iPad paired with this Mac is a target, `ios:<udid>`, over a
cable or the network. They are listed from `xcrun devicectl list devices`
every 10s. `-no-ios-devices` turns the listing off.

| State | Meaning |
| --- | --- |
| `device`, transport `wired` or `localNetwork` | Reachable. |
| `disconnected` | An idle tunnel. The phone is still reachable and the tunnel reopens when something uses it. |
| `offline` / `unavailable` | Listed by devicectl, not reachable, no transport. |
| `missing` | devicectl no longer lists it. |

A phone is never opened by default; Android devices rank ahead of it.

| | Cable | Wi-Fi |
| --- | --- | --- |
| Video | through QuickTime's screen-capture device (tested on iOS 26.6) | iOS 27 or later (tested on 27.2) |
| Home, Lock, keys | CoreDevice HID | CoreDevice HID |
| Touch on iOS 27 or later | CoreDevice HID | CoreDevice HID |
| Touch below iOS 27 | an XCUITest runner on the phone | answers that it needs a cable |
| Accessibility tree (`/api/ui`) | simcap-bridge | answers that it needs a cable |
| Camera | development-signed apps | development-signed apps |

Opening a Wi-Fi phone before iOS 27, or with a simcap that lacks `phonewifi`
in `-caps`, answers that streaming needs a cable. CoreDevice itself refuses
with 9001, "Remote control requires iOS 27.0".

- **Launch** is `/api/input {"action":"launch"}` through devicectl and takes
  under a second. A bundle the device lacks answers 404 `notInstalled`; any
  other failure is a 502 with devicectl's words. On a launch with `args`, `env`,
  extensions or a staged camera image, devicectl sometimes answered the
  first launch after loupe started with CoreDeviceError 10004 ("The process
  identifier of the launched application could not be determined"), about
  0.2s in; loupe launches once more with the same arguments and
  environment, and a second 10004 is the 502, since an app that quits as it
  starts gets the same answer (`/api/crashes`). `args`, `env` and
  `relaunch` restart a running app with devicectl's `--terminate-existing`,
  under the simulator's limits; `env` may not set `DYLD_INSERT_LIBRARIES`.
- **Screenshot** is `/api/screenshot`, through `simcap -phone-input` over
  CoreDevice's screenshot capability when `simcap` lists `phoneshot`, falling
  back to `devicectl` (about 0.5s over a cable).
- **Logs** come through `syslog_relay` (`GET /api/logcat` in
  `docs/agent-api.md`).
- **Install** is `/api/install` with an `.ipa` or a zipped `.app`, through
  devicectl, about 8s for a 22 MB build (`docs/agent-api.md`). The MCP
  `install` tool and `loupe install` also take the `.app` directory and zip
  it; an HTTP caller still zips it.
- **Open URL** opens http and https in Safari, about 1.4s; other schemes
  are a 400, and a universal link does not reach its app
  (`docs/agent-api.md`).
- **Wi-Fi video** is a stream of our own, so it is the part most likely to
  break with an Xcode update. A locked phone looks like a still screen.
- **Frame** (`/api/frame`) on an iPhone is the chrome of the simulator
  device type whose `modelIdentifier` is the phone's `productType`
  (`iPhone17,1` is iPhone 16 Pro, a 1308x2724 frame around a 1206x2622
  screen). An iPad, or a model with no device type in this Xcode, has no
  frame. It does not turn with the phone (`docs/targets.md`).
- Plugging a phone in can raise macOS's "what is this audio device" prompt
  once. "Other device" answers it.
- **Camera** is `/api/camera`: a staged image becomes a development-signed
  app's back camera, through the same shim a simulator uses. dyld ignores
  the shim in App Store, TestFlight and enterprise builds, the phone must be
  unlocked, and a Mac camera (`hostCamera`) answers 501
  (`docs/agent-api.md`). A launch copies the shim and the image into the app
  before it restarts it, so a launch that cannot copy them leaves a running
  app as it was. Signed copies that are gone from the Mac's cache are signed
  again on the next camera call or launch. If the first copy into an ad hoc
  or enterprise build fails, the launch returns the copy's error and the app
  keeps running, with no `noCameraShim`. Nothing devicectl reports says which
  team signed an app (`devicectl device info apps` has no signing field), so
  an app signed by a team none of this Mac's identities belongs to is found
  out by launching it, unless loupe installed the app or probed it before
  and so knows the team, which is refused before anything restarts the
  app. That refusal repeats on every call until the app changes: each
  call reads the phone's app list (which starts nothing), and a bundle URL
  that moved since the last refusal is a reinstall, so loupe forgets the
  team and finds it again. An app no longer in the list answers
  `notInstalled` (404), not `noCameraShim`, and loupe forgets its team.
  The first refusal after an install through loupe has no URL to compare
  yet and records one, so an Xcode install between the two goes unseen;
  install again through loupe. Otherwise the shim does not load, loupe
  finds the container again and launches once more (the app is restarted up
  to four times in all: two container lookups, two launches, fewer when the
  container is already known, more when a launch answers 10004 and is
  retried), and the answer is `noCameraShim` with the app running without
  the shim. The shim looks for a phone app's bundle
  under `/private/var/containers/`, in lower case, as well as a simulator's
  `Containers/`.
- **Launch extensions** load into a development-signed app as they do on a
  simulator, with their files copied into the app's container and libraries
  signed for the app's team. Loupe takes the team from its own install of
  the app, or else finds the container and the team with two launches
  before it asks the extensions anything. So the first launch with
  extensions of an app loupe didn't install starts it three times. When a
  marker comes back without the app's pid, loupe finds the container and
  the team again and launches once more, up to three starts more. A launch
  that leaves out `with` carries every launch extension when the app isn't
  running and can take them, and otherwise launches without them. See
  Launch-time injection in `docs/extensions.md`.
- **App files** are `PUT` and `GET /api/app-file`: one file in an app's data
  container. PUT and one-off reads use devicectl. Repeated reads of small
  files can reuse a connection to the app's container (`docs/agent-api.md`).
- **`/api/ui`** reads the frontmost app's tree over a cable through
  `simcap-bridge`, which `make simcap` builds beside simcap (Rust, from
  simcap's `bridge` target). Over Wi-Fi it
  answers that the tree comes over USB. CoreDevice refuses the phone's AX
  service to the Mac, so the bridge opens a tunnel of its own; how that was
  found follows. The simulator's web page search does not run here, and
  whether the phone's dump carries a page has not been measured.

#### CoreDevice refuses the AX service

The phone's service for the tree,
`com.apple.accessibility.axAuditDaemon.remoteAXService`, is refused on the
Mac: remoted logs `Client lacks privilege to interact with service` for
CoreDeviceService, the process every CoreDevice client goes through. Tried
on 2026-11-03 (macOS 26B118, Xcode 27.1 beta, iOS 27.2 24B115) as a socket
(`fileHandle(toServiceNamed:)`, which Xcode's DeviceKit uses to feed
AccessibilityAudit's `AXAuditRemoteDevice`) and as a RemoteXPC connection
in both modes. Each answered CoreDevice error 4000, POSIX 83. The same
calls opened `com.apple.instruments.dtservicehub` and
`com.apple.coredevice.deviceinfo`, so the refusal belongs to this service,
not the transport. `axAuditDaemon.remoteserver.shim.remote`, the service
pymobiledevice3's accessibility client uses, is refused the same way. The
phone does not list `remoteAXServiceLarger`. Reaching either would take a
tunnel of our own, outside remoted. The probe is `simcap <coredevice id>
-phone-ax-probe <service>` on simcap's `feat/ios-remote-ax` branch.

#### A tunnel of our own was tried and is blocked too

The follow-up asked whether a tunnel we open ourselves, outside remoted,
reaches the AX service where the Mac's CoreDevice client could not. It does
not over Wi-Fi, the only transport reachable without plugging the phone in.
Tried on 2026-11-03 (macOS 26B118, iOS 27.2 24B115) against bmc-iphone at
192.168.1.108, using the open-source Rust crate `idevice-rs`
(github jkcoxson/idevice, MIT), the same crate Device MCP by Proxyman
vendors.

Their path, read from the crate and from the competitor's embedded strings,
needs no root and no Mac entitlement: usbmuxd hands any user the pair record
(`ReadPairRecord` over `/var/run/usbmuxd`, no root), lockdown opens the
CoreDeviceProxy service, a CDTunnel handshake brings up a tunnel, and a
userspace TCP stack (not a utun device) carries RSD and DTX over it. Every
step there is root-free. The catch is the transport: it is a cable path.

Over Wi-Fi lockdown the phone grants the service but never answers the
handshake behind it. `StartService` for
`com.apple.internal.devicecompute.CoreDeviceProxy` returns a port with
`EnableServiceSSL`, the TLS session comes up on that port, the client sends
the `CDTunnel` handshake request, and the phone sends nothing back. The same
silence follows `com.apple.dt.remotepairingdeviced.lockdown`: the port and
TLS come up, the client sends `attemptPairVerify`, and the reply never
arrives. Two independent clients (idevice-rs, and pymobiledevice3 driving
the same handshake) both completed TLS and both hung, so the silence is the
phone's, not one library's bug.

The silence is by design: these are USB-transport services. pymobiledevice3
documents the promptless pair route as "reached over the USB lockdown
transport" and the no-root tunnel as "reaching RSD over usbmux instead of
the NCM link" (`remote/tunnel_service.py`, `remote/utils.py`). So the
root-free path Device MCP uses is not a Wi-Fi bypass of the Mac's refusal;
it is the same path moved onto a cable, where usbmuxd carries the lockdown
service and CoreDeviceProxy answers. Without the cable we cannot run it.

Tried again on 2026-12-28 (iOS 27.3) with the same probe against bmc-iphone,
after phone-cli (lusor-ai/phone-cli, MIT) claimed iOS 27 control over USB or
Wi-Fi with no Xcode. Its source builds on the same crate (idevice 0.1.69).
The lockdown session and `StartService` for CoreDeviceProxy still succeeded,
and the client sent the `CDTunnel` handshake as before. The difference is that
the phone now closed the connection without a TLS `close_notify` instead of
staying silent. Over Wi-Fi lockdown, the result is the same on 27.2 and 27.3.

Fresh RemotePairing over `_remotepairing._tcp` was the one route left. On
2026-12-28 bmc-iphone was not advertising it (port 49152 closed over IPv4,
absent from the mDNS browse), so it ran against Brandon's iPhone (iOS 27.2.1,
also on a cable) at its IPv6 address, since IPv4 was dropped at once. The
phone answered `attemptPairVerify` and `verifyManualPairing`, and reported the
expected error for an unknown host. The client then reconnected and sent
`setupManualPairing`, the step that should show a six-digit code. The phone
closed the socket straight away, with no code on screen, twice. No trust record
was written. This used idevice's `remote_pairing` module from 27 October, and
no one has run it against iOS 27.3 or with the phone off a cable, so the
refusal could belong to that client or to the phone's state. What phone-cli
does for Wi-Fi was not run; reading its source found no Wi-Fi route beyond the
tunnel a caller supplies.

No root was needed for anything tried, and nothing tried needed a root-only
record: usbmuxd returned both phones' pair records to an ordinary user, and
the userspace TCP stack needs no utun device. `/var/db/lockdown` is
`Operation not permitted` to us, but we never had to read it; the Mac's own
RemotePairing record there is what makes a cable run promptless, and reading
it is not part of the no-root path. The cable path now ships as `simcap-bridge`
in the simcap repo (`bridge/`), a Rust binary that pins idevice-rs by git rev;
its MIT notice is in that repo's `THIRD_PARTY_NOTICES.md`. The original probe
remains as scratch on this machine (`~/dev/idevice-spike`). Opening our Wi-Fi
tunnel did
not disturb CoreDevice: the utun count and `devicectl list devices` were
unchanged before and after, because the tunnel never reached the stage that
creates an interface.

On a cable the tunnel comes up and the phone refuses the service itself.
Run on bmc-iphone (iOS 27.2, 24B115) through usbmuxd, with the pair record
read from file because idevice-rs's own `get_pair_record` hangs: CDTunnel up
in 69ms, RSD in 88ms with 85 services, no root. RSD lists
`com.apple.accessibility.axAuditDaemon.remoteAXService` with entitlement
`AppleInternal`, and `remoteserver.shim.remote` with
`com.apple.mobile.lockdown.remote.trusted`. `remoteAXServiceLarger`, the
service Device MCP names, is not listed. RSD flags it as RemoteXPC, but the service speaks DTX on the raw stream, the
way `dtservicehub` does. RSD's `xpc` flag is not the wire protocol: before
recording that the phone refuses a service, open it the way the nearest
working client does, with a control that speaks the same protocol. A RemoteXPC handshake makes the phone close the
channel. Over DTX it stays open: after `_notifyOfPublishedCapabilities:`
the phone sends its own capabilities and a `hostAPIVersion` request, and
`deviceAPIVersion` on the root channel answers `26`. The server object is
`AXAuditDevicesAppRemoteServer`. Other root-channel selectors that Xcode's
AccessibilityAudit framework names (`deviceCapabilities`,
`deviceInspectorSupportedEventTypes`, `deviceFetchSpecialElement:`) answer
"does not respond to the selector", so the inspector and tree calls sit
behind a channel or handshake step not found yet. The entitlement field does
not block a client on our own tunnel. The Mac-side refusal through remoted
still applies to CoreDevice clients.

The tree comes from `clientNeedsAccessibility:` (argument `true`) on the
root channel. Xcode 27.1's `AXAuditRemoteDevice` uses the same call, and
`deviceAPIVersion` is the only other root call it needs. The phone then
pushes `processDataFromRemoteDevice:` messages without being asked: an
NSKeyedArchive wrapping NSData, which holds an `AXPTranslatorResponse` with a
`treeDump`. The first full dump from bmc-iphone was 142 KB: 1592 archive
objects, with element frames and centers in points on a 402x874 screen
(1206x2622 pixels at 3x), roles such as `Static Text` and `Image`, and labels
from the screen, here the lock screen clock and a Live Activity. The phone
re-sends the dump on its own after a change.

#### The tree is decoded without Apple's framework

The dump is the same shape of data simcap reads for simulators, so the first
plan was to hand it back to the system `AccessibilityPlatformTranslation`
framework and read the rebuilt elements, the way the simulator path does.
That was tried offline on 2026-11-03 against the captured dumps and does not
work. The framework rebuilds the element tree, but every getter on a rebuilt
element (`accessibilityRole`, `accessibilityLabel`, children) returns empty.
The elements carry `_isRemoteElement`, which routes every read through
HIServices `_AXCurrentRequestCanAccessRemoteDeviceContent`. That reads a
process-global flag the AX runtime sets only while it is dispatching a request
for a registered remote-device host client, the role Xcode's
`AXAuditRemoteDevice` and VoiceOver play. A plain signed helper does not
satisfy it, and simcap's entitlements carry only camera. The simulator path is
unaffected because simulator elements are local, not remote, so that gate is
never consulted.

So the phone tree is decoded directly from the archive, with no Apple
accessibility framework and no entitlement in play. The archive carries
everything the `ui` output needs as plain data. Its layout: the outer
NSKeyedArchive's root is an NSData whose bytes are a second archive, whose root
is the `AXPTranslatorResponse`; `resultData.treeDump` is an array of
per-element responses; the entries with `associatedRequestType == 5` each
describe one element. An element's key is its
`associatedTranslationObject.objectID`; its attributes are a dictionary keyed
by integer `AXPAttributeType` codes, of which `ui` uses `78` (the role word
and traits), `33` (label or value, sometimes an attributed string with the
text under `NS.string`), `48` (the frame, an `NSValue` rect in points), and
`8`/`9` (the ordered child object IDs). The role word (`Button`, `Static
Text`, `Image`, `Header`) maps to the matching macOS `AX` role constant so the
rest of loupe's view-hierarchy handling is unchanged. The phone sends two
dumps: an InitialDump with geometry and labels but no roles, then an
AdditionalData dump that adds the roles, so the decoder merges dumps by object
ID. The decoder and its tests live in loupe `internal/target/ios/iosdeviceax.go`.

### Sign simcap with a team

Streaming a phone over a cable asks for camera access (macOS treats the
screen-capture device as a camera). Signed ad hoc, simcap is a new program
to macOS after every rebuild, so it asks again and the phone streams nothing
while the prompt sits unanswered on the Mac.

```sh
make simcap TEAM=<team id>
```

signs simcap with that team's Apple Development identity under the
identifier `dev.bmcreations.loupe.simcap`, so the grant should survive a
rebuild. That has not been watched across one yet.

A stream waiting on the prompt says so on stderr at once and gives up after
8s, inside the server's 10s open, so the viewer's error names the prompt. A
denied grant fails the same way. Every simcap's stderr is echoed to the
server's, so `make agent-log` shows the wait as `simcap <id>: ...`.

### Touch below iOS 27

CoreDevice's digitizer answers `ok` for every touch on iOS 26.6 and none
land. Below iOS 27 on a cable, `tap`, `swipe` and `touch` go to a UI test
that runs on the phone and applies each one. Buttons and keys stay on
CoreDevice.

```sh
make xcrunner TEAM=<team id>
```

builds and signs it into `.build/xcrunner`. The team is a parameter, never
in the repo. The server finds it on each touch, so a rebuild needs no
restart.

- The first touch starts the runner. Until it answers, every touch is a 503
  `runnerStarting`, never an `ok`. It takes about 5s.
- A drag is recorded and lands when the finger lifts. A second finger is
  refused.
- A tap through the server takes about 1.7s.
- On Wi-Fi a touch answers that it needs a cable.

### Wi-Fi latency, and a route not taken

- Over Wi-Fi, the decode and re-encode adds about 8ms at the median over the
  HEVC passthrough, measured on one iOS 27.2 phone over one 20s run. From an
  access unit's arrival in simcap to a decoded picture in LoupeClient's
  VideoToolbox decoder on the same Mac, HEVC took p50 5.4ms and p90 6.7ms
  (n=238), and H.264 took p50 about 13.4ms: 5.0ms from arrival to the start of
  the re-encode, and 8.4ms (p90 10.2ms, n=187) from there to the decoded
  picture. Neither number includes the Wi-Fi leg from the phone, which both
  share, or the display. The H.264 track was 496x1080, the HEVC track the
  phone's own 1216x2656.

  Method: run a spare loupe with `SIMCAP_LATENCY=1`, so simcap logs t0 as wall
  time and, every 5s, the arrival-to-encode wait. An HEVC frame's PTS is its
  arrival after t0, and an H.264 frame's PTS is the start of its encode. Run
  two `nativeprobe -t0wall <us>` at once on the same session, one with
  `&decode=h265`; each turns PTS into wall time and reports PTS to decoded,
  skipping the first 60 pictures. The H.264 figure is the probe's plus
  simcap's wait.
- iPhone Mirroring's window is another Wi-Fi route and was not taken.
