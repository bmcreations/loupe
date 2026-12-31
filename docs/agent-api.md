# Agent API

The `/api/*` routes an agent drives, and how claims and the human hold share
a device between agents and a person. Request and response shapes are in
`docs/api.schema.json`; the session wire protocol the viewers speak is in
`docs/protocol.md`. Command-line and MCP wrappers are in [cli.md](cli.md) and
[mcp.md](mcp.md).

## Conventions

- Authenticate with a paired session or the shared token (`Authorization: Bearer`, cookie or
  `?token=`).
- A route that touches a device takes `?target=<id>`. A process can drive
  a target while a person watches the same session.
- Coordinates are device pixels, as `/api/ui` reports them.
- An agent names itself with `X-Loupe-Agent: <name>` (64 printable bytes at
  most) and, to tell two sessions of one agent apart, `X-Loupe-Session: <id>`.
  Both show in the trace and on the viewer's agent pill. The viewer sends
  `X-Loupe-Viewer`; agents never should (see Claims and the human hold).
- A target that cannot do something answers 501. A target that is shut down
  answers 502 "open it in the viewer to boot it" to routes that need it
  running, except where a route says otherwise.
- Errors are JSON with `error` and, where a caller can branch on it, `code`.

Common refusals on routes that change a device:

| Status | `code` | Meaning |
|---|---|---|
| 409 | `humanHeld` | A person is touching the target. Has `retryAfterMs` and a `Retry-After` header. |
| 409 | `claimedBy` | Another agent holds a claim. The holder is in `claim`, and agents waiting for it in `claim.waiters`. |
| 409 | `claimLapsed` | The caller's own claim ran out (no call for 10 minutes) and nobody has claimed since. Claim again. |
| 409 | `handsOff` | The target is marked off limits. No retry time. |
| 409 | `interrupted` | A person sent an interrupt flag the agent has not read ([flags.md](flags.md)). |
| 409 | `promptBlocked` | A system permission prompt covers the app, so the input would not reach it. `prompt` describes it. Without `prompt`, a physical phone could not be checked for one: retry, then ask a person to look at it. See [Permission prompts](#permission-prompts). |
| 503 | `claimLockBusy` | `POST` or `DELETE /api/claims`, the holder's boot, or a shutdown, reset or delete: another loupe server on the Mac held the claims lock for 5 seconds. Nothing changed. Has a `Retry-After` header. Retry. |
| 503 | none | A tree read (`/api/ui`, `match`, `expect`, `scroll`) on a simulator found no app in front for 3 seconds: an app is still launching or SpringBoard is restarting. A dump already underway is allowed to finish. `Retry-After: 2`. Retry. |

## Routes

| Route | Purpose |
|---|---|
| `GET /api/ui` | View hierarchy |
| `GET`, `PUT /api/prompts/policy` | [Who answers permission prompts](#permission-prompt-policy) |
| `GET /api/prompts/questions` | [What waits for a person](#answering-from-a-paired-phone) |
| `POST /api/prompts/answer` | [Answer it from a paired phone](#answering-from-a-paired-phone) |
| `GET /api/screenshot` | One PNG |
| `POST /api/input` | Tap, swipe, text, keys, buttons, launch, open URL, wait |
| `GET /api/app` | The foreground app, or a named app's process ID |
| `GET /api/apps` | The apps installed on an apksim simulator |
| `PUT`, `GET /api/app-file` | Write or read one file in a physical iPhone app's data container |
| `GET /api/files` | Read a file or folder off the device: what `adb pull` reads on Android plus a debuggable app's private data, an app container on iOS. `list=1` lists one level of an Android folder as JSON |
| `POST /api/sequence` | Several input steps in one request |
| `POST /api/drop` | Paste an image into a simulator text field |
| `POST /api/push` | Deliver a push notification to an app on a simulator |
| `POST /api/install` | Install an APK, a split set or an App Bundle (`.aab`), or an iOS app |
| `DELETE /api/install` | Uninstall an Android app |
| `POST /api/media` | Add a photo or video to the device library |
| `GET`, `POST /api/hardware` | Discover and share a live viewer’s hardware with a test device |
| `POST`, `DELETE /api/camera` | Feed the back camera an image, or an AVD one of the Mac's cameras |
| `GET /api/camera/sources` | The Mac cameras an AVD can use as its back camera |
| `DELETE /api/camera/feed` | Blank Handset Camera's live feed and keep it as the AVD's camera |
| `POST /api/camera/helper` | Handset registers its `loupe-camfeed` for the live feed (`DELETE` forgets it); loupe's own token as a Bearer only |
| `POST /api/devices/boot`, `shutdown`, `reset`, `DELETE /api/devices` | Device lifecycle |
| `POST /api/preview/start`, `POST`, `GET /api/preview` | Install a new build on an apksim simulator on a fresh engine and wait until it is drawn ([previews](#previews-on-apksim)) |
| `GET`, `POST /api/android/cli` | Install the android CLI and adb on a Mac with no SDK, and read their versions ([targets](targets.md#without-an-sdk)) |
| `POST /api/android/cli/upgrade` | Upgrade the installed android CLI and the SDK's platform-tools |
| `GET`, `POST`, `DELETE /api/revyl`, `/api/revyl/account`, `GET /api/revyl/targets`, `GET /api/revyl/billing`, `POST /api/revyl/cli` | Revyl cloud devices on the user's account (legacy routes; also exposed under `/api/cloud/revyl/*`) |
| `GET /api/cloud/providers`, `/api/cloud/{provider}/sessions`, `sessions/extend`, `catalog`, `account`, `cli`, `billing` | Unified routes for every cloud device provider registered on this server (see `GET /api/cloud/providers`) |
| `GET /api/logcat` | Device log |
| `GET /api/crashes` | Crash reports |
| `GET`, `PUT /api/settings` | Device settings: dark mode, text size, reduce motion, posture, hinge angle, app language, location, a simulator's pinned status bar |
| `GET`, `PUT`, `DELETE /api/presets`, `POST /api/presets/apply` | Named groups of device settings |
| `GET`, `POST /api/clipboard` | Device clipboard |
| `GET`, `POST /api/clipboard/shared` | Shared clipboard |
| `GET`, `POST`, `DELETE /api/record` and `/api/record/{id}` | Screen recording to MP4 ([recording.md](recording.md)) |
| `GET /api/follow` | [The device a view should show](#get-apifollowmodeactivesessionidafterrevwaitmsms), as a long poll |
| `GET /api/handoff` | Link that moves a session to another browser |
| `GET /api/lan` | Addresses on the local network, and the key to check there |
| `GET /api/version` | The server's version, API protocol and capabilities |
| `GET /api/agents` | How loupe draws an agent: the name its cursor shows and its colour |
| `GET`, `POST /api/feedback` | An agent's report on loupe itself |
| `DELETE /api/flags` | Delete one flag by `?id=`, or every flag on a `?target=` |
| `GET`, `POST`, `DELETE /api/overlays` | Images and boxes over the video |
| `GET`, `POST /api/extensions` | Extension registry and proxy |
| `POST`, `DELETE /api/extensions/managed` | Add or remove an extension loupe runs itself |
| `GET`, `POST /api/borrow`, `POST /api/return` | [Borrow and return](#borrow-and-return) |
| `GET`, `POST`, `DELETE /api/claims` | Claims |
| `POST /api/arbitrate` | Whether the calling agent may act on a target now, for extensions ([arbitration](#arbitration-for-extensions)) |
| `GET`, `POST`, `DELETE /api/transactions` | Say what an agent is in the middle of on a target, and wait for it to change ([transactions](#agent-transactions)) |
| `POST /api/devices/handsoff` | Hands-off marker |
| `GET`, `POST /api/shares`, `DELETE /api/shares/{id}`, `POST /api/shares/{id}/codes` | One-device shares, master token only ([shares](#shares-and-scoped-sessions)) |
| `POST /api/control/release` | A viewer hands the target back before its hold runs out |

## Read the screen

### `GET /api/ui?target=<id>`

Returns the view hierarchy. Each node has a `center`, so a caller taps a node
without computing it.

On Android a scrollable node also has `scrollBackward` and `scrollForward`:
whether the list can still move toward its start (up, or left) and toward its
end. A list at its top has `"scrollBackward": false`, so there is no need to
swipe to find out. When lists are nested, read the outermost scrollable under
the point: an inner RecyclerView can offer an action its parent ScrollView is
the one to carry out. iOS trees carry neither field; its accessibility tree
has no scroll state.

| Param | Effect |
|---|---|
| `interactive=1` | Prunes layout containers. |
| `compose=1` | Names nodes after the composables that drew them. |
| `react=1` | Names nodes after the React Native components that rendered them. Takes `page=`, `pageIdentity=` and `metro=` too. |

An Android dump takes about 250ms. It comes from loupe's own reader
(`internal/a11ydump`), which writes `uiautomator dump`'s XML from the same
accessibility tree, leaving out the status bar and keyboard windows as
uiautomator does. If that reader fails, loupe falls back to `uiautomator dump`
(about 2 seconds, and no scroll fields). `LOUPE_A11Y_DUMP=0` in the server's
environment makes it always use `uiautomator dump`. Android allows one
UiAutomation client at a time, so while Maestro or an instrumentation test
holds it the dump answers 409 either way. The tree is not cached.

`compose=1` works on a debuggable Android app only. Nodes inside a
`ComposeView` gain `composable` (`MessageRow`) and `source`
(`MessageList.kt:661`), and the response adds `composables`, the full
composable tree with bounds, including wrappers that have no node. A node is
named only when a composable's bounds equal its own, so empty full-screen
overlays and nodes clipped by another stay unnamed. The first call per app
version downloads the Compose inspector for that version from Google's Maven
into `~/Library/Caches/loupe/compose-inspector/<version>/`. A failure never
fails the request: the plain tree comes back with `composeError` saying why
(`app is not debuggable`). It combines with `interactive=1`.

`react=1` works on a React Native development build, through the
[Metro extension](extensions.md#metro-react-native-logs), which has to be
registered and to serve `sources`. Nodes gain `component` (`TipCard`) and `source`
(`src/components/TipCard.tsx:12`), the line where that component is defined,
not the JSX that uses it.

```sh
curl -H "Authorization: Bearer $TOKEN" "$URL/api/ui?target=sim:$UDID&react=1"
curl -H "Authorization: Bearer $TOKEN" "$URL/api/ui?target=avd:Pixel_10&react=1&page=$PAGE_ID&pageIdentity=$PAGE_IDENTITY"
```

An iOS simulator is matched to its app by name. Any other device needs `page=`,
the `id` of one of its apps in `GET /api/ext/metro/pages`. Check the app and
device before choosing. Two Android devices can have the same name. Pass
`metro=` to both requests if Metro listens on a port other than 8081.

Metro can reuse an id for another app. To keep reading the app you chose,
send the same entry's `identity` as `pageIdentity=` on every read. If the
page disappears, changes or has no identity, Loupe returns the plain tree
with a `reactError`. Choose again from a fresh list. Omitting `pageIdentity`
keeps the original lookup by id and can attach to whichever app has it now.

- **Reading attaches a debugger to the app**, so ask for it when you need it
  rather than on every read. An app that allows one debugger at a time answers
  with an error instead.
- A node is named when a component's bounds are within 2 px of its own on every
  edge. Read once the screen is still: mid-scroll the two sets of bounds are
  taken at different positions.
- When two different components fit a node equally, it stays unnamed. A node
  that `compose=1` already named keeps that name.
- With `interactive=1`, a component whose view is pruned goes with it. Read the
  full tree to find a container such as a card.

As with Compose, a failure returns the plain tree, with `reactError` saying why
(`the metro extension is not registered`). A malformed `page`, `pageIdentity` or
`metro` is a 400. Share links can't read React sources. For a device that
another loupe server owns, ask that server.

When a system permission prompt covers the app, the response adds `prompt`,
whatever the parameters:

```json
{"prompt": {
  "id": "p_1a2b3c4d",
  "app": "com.example.app",
  "permission": "contacts",
  "message": "Allow Example to access your contacts?",
  "choices": ["allow", "deny"],
  "answeredBy": "agent"
}}
```

| Field | Meaning |
|---|---|
| `id` | Names this prompt for `answer`. The same prompt keeps its id from read to read, and the next prompt gets a new one. |
| `app` | The package name on Android. On iOS, the app's name as the prompt shows it, because the prompt carries no bundle ID. Absent when it could not be read. |
| `permission` | What is asked, by the same name on both platforms: `contacts`, `location`, `notifications`, `camera` and so on. `unknown` when loupe recognises the prompt but not the permission. |
| `message` | The title as shown, in the device's language. |
| `choices` | The buttons, in the order drawn. Their names don't depend on the language: `allow`, `deny`, `allowOnce`, `allowWhileUsing`, `allowAlways`, `allowLimited`, `continue` and a few more. A button loupe has no name for goes by its label. On iOS, `continue` on a contacts prompt leads to a second one, with `allowLimited` and `allow` and no `deny`. Answering `continue` waits up to 3 s for it and returns it as the next `prompt`. |
| `answeredBy` | `agent`, `person` or `rule`. [Permission prompts](#permission-prompts) describes what to do next. |

Android phones, emulators and iOS simulators report `prompt`. Loupe doesn't
look for prompts on an iPhone or a cloud device.

### `GET /api/screenshot?target=<id>`

Returns one PNG of the framebuffer at the device's own resolution. It needs no
open session. A target with no screenshot support (synthetic) answers 501.

## Input

### `POST /api/input?target=<id>`

Body: `{"action": "...", ...}`. Field shapes are in `docs/api.schema.json`.

| Action | Fields | Notes |
|---|---|---|
| `tap` | `x`, `y` or `match`; `expect?` with `x`, `y`; `prompt?` with `match` or `expect` | See Tap by selector, Tap a point with expect and Permission prompts. |
| `swipe` | `x`, `y`, `x2`, `y2`, `ms` | |
| `longPress` | `x`, `y` or `match`, `ms?` | See Long press. |
| `scroll` | `direction`, `until?`, `find?`, `x?`, `y?`, `max?`, `ms?` | See Scroll. |
| `text` | `text` | |
| `key` | `keycode`, `modifiers?` | `modifiers` is a list of `shift`, `ctrl`, `alt`, `meta` (aliases `control`, `option`, `cmd`, `command`). See Keys with modifiers. |
| `button` | `button` | `back`, `home`, `lock` or `recents`. |
| `pinch`, `rotate`, `reclaim`, `hardwareKeyboard` | see schema | |
| `launch` | `package`, `activity?`, `with?`, `relaunch?`, `args?`, `env?` | See Launch. |
| `terminate` | `package` | See Terminate. |
| `openURL` | `url` | See Open a URL. |
| `answer` | `prompt`, `choice` | See Permission prompts. |
| `move` | `x`, `y` | Touches nothing. |
| `wait` | `ms` or `match` | Touches nothing. |

An action a person's hold, a claim or hands-off refuses answers 409 as in
Conventions. `move`, `wait`, `hardwareKeyboard` and reads are never refused by
the human hold.

An Android `tap` or `swipe` the input dispatcher threw away answers 409
`code: "touchRejected"` with its reason, because `input` itself exits 0 either
way.

A `key` or `button` the target has no way to press, such as `recents` on a
Revyl device, answers 501 with the reason, as an action the target lacks
entirely does.

#### Keys with modifiers

`{"action":"key","keycode":66,"modifiers":["shift"]}` presses Return with
Shift held, which a chat composer reads as a line break where plain Return
sends. An unknown modifier name is 400, and `modifiers` on any other action
is 400. A target that cannot hold a modifier answers 501 rather than pressing
the plain key. iOS holds all four. Android sets the key event's meta state on
a live session; without one it runs `input keycombination`; a device whose
`input` lacks that command answers an error. A named button (`home`, `lock`) takes no modifiers on iOS.
A Revyl device takes none.

#### Cursor

`move` (`{"x": ..., "y": ...}`) sends the agent's cursor to a point on every
viewer, so a person sees where the agent is about to act. It is live only: not
in the event log or `/api/events`, it passes the human hold and leaves the
viewer's pill alone. Another agent's claim still refuses it. `loupe mcp`'s `tap` and
`swipe` send one first. After 2.5 seconds without input the cursor dims and
pulses where it last acted for 20 seconds more, then fades.

#### Tap by selector

`{"action":"tap","match":{"text":"Sign in"}}` taps a node instead of a point.

| `match` field | Meaning |
|---|---|
| `id` | Resource id on Android, accessibility identifier on iOS. A bare Android name (`send`) matches any package's `:id/send`. On a simulator, a Flutter id on a `Semantics` around a button needs more than `identifier` (see below). |
| `text` | The node's text, or the label of a node that has no text (see below). On a simulator a button's label is its `text`. |
| `desc` | The content description. |
| `textOnly` | `true` matches `text` against node text only, never a `desc`. Without `text` it does nothing. |
| `contains` | `true` makes `text` and `desc` case-insensitive substring matches. Otherwise they match exactly. |

A node has to satisfy every field given. Flutter and React Native put a
control's label in `desc` on Android and leave its `text` empty, while iOS
reports the same label as `text`. So when no node a tap can reach has matching
`text`, `text` is tried against the `desc` of nodes with no `text`, and
`text=Send` finds the button on both platforms. A node whose `text` matched
always wins, with or without `contains`: a TextView reading "Search" is picked
over an icon whose `desc` is "Search", and a node with text "Archive" and
`desc` "Delete" never matches `text=Delete`. `desc` stays a match on `desc`
alone. `"textOnly":true` turns the fallback off, in `match`, `find` and
`expect`: `text` then finds a node's text or nothing.

A Flutter id can match on Android and not on an iOS simulator.
`Semantics(identifier: 'send', child: IconButton(...))` gives Android a `View`
with `id: "send"` (#134). On a simulator `/api/ui` shows only the Button, with
no id, and `tap id=send` answers `noMatch`. `tap id=` works when the same
`Semantics` also sets `label` and `button: true` and its child's semantics are
excluded, when it wraps a `TextField`, or when `MergeSemantics` wraps it.
`text=Send` finds the button without an id.
The layouts that were checked are in [ios.md](ios.md).

The fallback is decided on each dump, which matters to the calls that dump
more than once:

- A tap with `waitMs`, or a `wait` with a match, answers with a single node
  found by its `desc` on the dump that finds it, even when a node with that
  `text` would have appeared on a later one. Several found that way don't end
  it: it keeps looking, as it does for no match, because the screen on its
  way out can carry the label on icons. If the time runs out first, it answers
  409 `ambiguous` with them, as a single look does. A `wait` also keeps
  looking past one such node while the last input was a tap, less than 1
  second ago, on a point inside that node: it is the icon just tapped, on the
  screen being left. It answers with the node once the second is up, or when
  its `waitMs` runs out, so a control that only ever carries its label in
  `desc` still answers. This does not apply to a `tap`, which would wait up
  to a second on every repeated tap, or to a node found by its `text`. An icon
  on a screen that stays more than a second, or one the tap did not touch,
  still ends the wait: pass `textOnly` or an `id` there.
- A scroll `find` falls back only to nodes centred in the list it scrolls.
  Until the row scrolls into view no node has its `text`, and a toolbar icon
  carrying the label as its `desc` would otherwise stop the scroll before the
  first stroke.

Other body fields:

| Field | Effect |
|---|---|
| `index` | Picks the nth match in tree order. |
| `waitMs` | Dumps again every 50ms, up to this many ms (at most 20000), until the node appears. Replaces a sleep-and-retry after a navigation. |

The server taps the node's `center`, moves the cursor there first, and answers
`{"ok":true,"matched":{...}}` with the node (no children). Nodes with no area
and nodes a simulator marks `occluded` never match. Matches with identical
bounds count once.

| Status | `code` | Meaning |
|---|---|---|
| 404 | `noMatch` | No node matched. |
| 409 | `ambiguous` | More than one matched. `candidates` lists them and nothing was touched. Add `index`. |
| 400 | | A body with both `match` and `x`/`y`. |

The lookup runs before arbitration, so a missing node is a 404 even while a
person holds the target. Each match tap costs a full dump.

A match that acts (any action but `wait`) first waits for the screen to hold
still when the target took input in the last 1s, or a `wait` before it, or its
own first dump, had to wait for the node to appear. It dumps until the tree has
not changed for 150ms, at most 1.5s, and taps where the node ends up. A tap
sent while a push or pop is still animating answers 200 and does nothing, and
the node is already in the tree at its final place, so nothing else catches it.
Right after a push, a tap takes about 0.7s on a simulator and 1s on an
emulator instead of being lost. On a screen that is not moving, the wait adds
about 0.2s on a simulator and 0.25s on an emulator.

#### Tap a point with expect

`{"action":"tap","x":540,"y":1210,"expect":{"text":"Cancel"}}` taps the point
only if the tap would reach a node `expect` names. A point read from an earlier
dump or screenshot goes stale when the screen moves on, and a plain tap then
lands on whatever is there now. With `expect` that tap is refused instead.

The node a tap reaches is the deepest node holding the point that has an
`id`, `text` or `desc` (the deepest of any kind when none has one); of
overlapping siblings, the last in tree order, which is drawn on top. `expect`
passes when that node or one of the nodes containing it matches, so a point on
a cell's value label still passes an `expect` naming the cell. The root never
counts: it holds every point, and on iOS it is the app, named after itself, so
a stale point inside Settings would otherwise pass `{"text":"Settings"}`. A
node holds the point when the point is inside its bounds, right and bottom
edges excluded. Nodes with no area and nodes a simulator marks `occluded`
never hold it.

`expect` takes the `match` fields above (`id`, `text`, `textOnly`, `desc`,
`contains`, with the `text` to `desc` fallback applied to the nodes on that
path unless `textOnly` is set) and
`waitMs`, but no `index`, since it names the node under the point rather than
picking one of several.

| Status | `code` | Meaning |
|---|---|---|
| 409 | `expectMismatch` | The tap would reach no node `expect` names. `at` is the node it would reach (no children); when that is only the screen's root, the error says so. It is absent when nothing holds the point. Nothing was touched. |
| 400 | | `expect` with `match`, on an action other than `tap`, with no `id`, `text` or `desc`, or with `index`. |
| 501 | | The target has no view hierarchy to check it in. |

The check runs before arbitration, as a match lookup does, and costs a full
dump, or one every 50ms while `waitMs` lasts. When the target took input in the
last 1s it first waits for the tree to hold still, on the terms a match that
acts waits. The screen can still change between the check and the tap.

#### Scroll

`{"action":"scroll","direction":"up","until":"edge"}` scrolls a list to its
top and says when it got there. `direction` is the way to go, as a person says
it: `down` shows what is below, so the finger moves up.

The server dumps the tree, picks the list, and swipes inside it. After each
stroke it dumps again and compares what the list shows (every node centred in
it, with its labels and bounds). A stroke that changed nothing means the list
was already at its edge, and the scroll stops there.

| Field | Effect |
|---|---|
| `until` | `edge` keeps going until a stroke moves nothing. On a simulator strokes are flings (120ms) unless `ms` says otherwise; on Android they stay at 300ms, because a short `input swipe` moved the list no further and can land as a tap. |
| `find` | A `match` (see Tap by selector). Keeps going until the node is on screen and answers with it in `matched`. Already on screen: no stroke at all. Strokes are the 300ms swipe default, so a fling cannot carry the node past unseen. |
| `x`, `y` | A point in the list to scroll: the innermost scrollable node under it. Without one, the largest scrollable node on screen. A screen that marks nothing scrollable (many iOS views) uses the screen less its top and bottom tenth. |
| `max` | At most this many strokes, up to 30. Default 1, or 20 with `until` or `find`. |

Each stroke covers 60% of the list on its centre line, kept out of the outer
8% of the screen, where a drag opens the notification shade, goes back or
goes home. On a simulator the tree is dumped until two dumps agree before
comparing, because a list still coasts or bounces after the stroke;
uiautomator already waits for the window to go idle.

It answers `{"ok":true,"swipes":N,"atEdge":true,"region":[x1,y1,x2,y2]}`.
`atEdge` is absent when the last stroke still moved the list. A `find` that
reaches the edge or `max` first answers 404 `noMatch`.

Each stroke is a `swipe` sent through `/api/input` with a `move` first: it is
arbitrated, logged and shown on viewers like one sent alone, so a person who
takes the device back stops the scroll at the next stroke with that stroke's
409. Rows identical in every label that land exactly one row apart would read
as no movement.

#### Wait

`{"action":"wait","ms":1500}` pauses (at most 20000).
`{"action":"wait","match":{"text":"Inbox"}}` dumps until the node appears and
answers with it, for 10 seconds unless the match sets `waitMs`. It is not
arbitrated and not logged, so a held target does not refuse it. In a sequence
it holds the next step until a screen has loaded. After a tap, a wait for
`text` does not pass on the `desc` of the icon just tapped. The hold lasts until
one second after the tap or long press, or until `waitMs` expires, whichever
comes first (see Tap by selector). `"textOnly":true` waits for node text alone.

#### Long press

`{"action":"longPress","x":540,"y":1200,"ms":1000}` puts one finger down,
holds it still for `ms` (1000 when left out, at most 10000) and lifts it, in
one request. It takes a `match` in place of `x` and `y`, as `tap` does. The
request's timeout grows by the hold, so a long hold is not cut off.

On a simulator the finger goes down and up through simcap, and the lift is
sent even when the request is cancelled mid-hold, so no finger is left down.
On Android it is `input swipe x y x y ms`.

| Status | Meaning |
|---|---|
| 400 | `ms` is below 0 or above 10000. Checked before arbitration. |
| 501 | The target has no way to hold a finger down. Checked before arbitration. |

The event log draws it as a long press, the same kind a viewer's held finger
makes. A screenshot or `/api/ui` from a second request during the hold sees
the screen with the finger still down.

#### Terminate

`{"action":"terminate","package":"com.android.settings"}` stops an app. On a
simulator `package` is the bundle ID and it runs `simctl terminate`; on
Android it is `am force-stop`. An app that is installed and not running is a
success, so a terminate before a clean launch never has to check first.

| Status | `code` | Meaning |
|---|---|---|
| 400 | | The name fails launch's pattern check. Checked before arbitration. |
| 404 | `notInstalled` | The app is not on the device. |
| 501 | | The target cannot stop an app, such as a physical iPhone. Checked before arbitration. |
| 502 | | Any other failure. |

It is held like `launch`, since it takes the app off the screen, and like
`launch` it is traced but not drawn on the event log.

#### Launch

`{"action":"launch","package":"com.android.settings"}` opens an installed app.
`activity` names a specific one (qualified, or starting with `.`); otherwise
the launcher activity is used. On a simulator `package` is the bundle ID and
`activity` is a 400. An app already in front is a success. The answer comes when the launcher
returns; `ready` waits for the app itself
([Waiting for a launched app](#waiting-for-a-launched-app)).

| Status | `code` | Meaning |
|---|---|---|
| 400 | | Package or activity name fails the pattern check. Checked before arbitration, so it is a 400 even under a hold. |
| 404 | `notInstalled` | The package is not on the device. |
| 422 | `noLaunchActivity` | Installed, with no launcher activity. |
| 404 | `noSuchActivity` | The named activity does not exist. |
| 422 | `noCameraShim` | A camera image is staged and the app could not load the camera shim (see Camera). On a physical iPhone this includes a Mac with no Apple Development identity for the app's team, or none at all, and an App Store or other build that is not development-signed. A failed copy of the shim or image into a development-signed app answers with the copy's error instead, and the app keeps running. A team loupe already knows (it installed the app, or probed it before) with no shim copy for it is refused before the app is touched, on every call until the app's bundle URL in the phone's app list moves (a reinstall) or the app leaves the list (404 `notInstalled` instead). Otherwise a mismatch can only be found by launching: the app has been restarted up to four times (two container lookups, two launches; fewer when the container is known, more when a launch answers 10004 and is retried) when this comes back, and is left running without the shim. |
| 502 | | Any other failure. On a physical iPhone, devicectl's CoreDeviceError 10004 on a launch with `args`, `env`, extensions or a staged image is tried once more with the same arguments before it is a 502. A shim that could not be built, or that codesign refused to sign, has an error starting "camera shim:". |

A 200 carries `pid`, the app's process ID on the target, when the target can
tell it: from `simctl launch` on a simulator, from `pidof` straight after the
start on Android. It is left out rather than guessed when that lookup fails.

The trace record has `package`, `tookMs`, `activity` when named, `pid` when
known, and `started`, the component the device reports. For a trampoline that
is not the one asked for.

`with` picks the launch extensions, those registered with `"launch": true`,
whose part the launch carries:

| `with` | Extensions |
|---|---|
| left out | Every launch extension that can serve this launch; the rest are listed with `skipped`. |
| `[]` or `["none"]` | None. |
| names | Exactly those, and the launch fails if one can't load. |

```
POST /api/input?target=avd:Pixel_8
{"action":"launch","package":"com.example.app","with":["myext"]}

{"ok":true,"with":[{"name":"myext","pid":4321,"attached":true}]}
```

Left out, a launch skips every extension when the target can't load them,
when it has `args` or `env`, when the app is running and `relaunch` isn't set,
when an Android app isn't debuggable, or when a physical iPhone app is one
loupe can't inject into, the 400 below. It skips one extension whose answer is
204, fails or fails a check. Each skip is an entry with `skipped`, the reason:

```
{"ok":true,"pid":4242,"with":[{"name":"myext","skipped":"app is running; relaunch to load it"}]}
```

Loupe asks each extension, at its `/launch-spec`, what to launch with, and
launches nothing until every answer has passed its checks. On an iOS simulator
that is environment for the app, and the app is always started again:
`"relaunched": true` says it was running. A physical iPhone takes environment
too, plus files loupe copies into the app's container. Before asking, it
finds the team that signed the app, which can launch the app twice when loupe
didn't install it. An extension that names a marker gets `"loaded"`: true
when its code wrote the launched pid there. On Android it is a JVMTI agent
attached once the process is up, and an `adb reverse`; with `relaunch`, loupe
stops a running app first. `attached` is `"already"` when loupe had attached
that agent to the same process before. What an extension answers, and what
loupe checks, is in Launch-time injection in [extensions.md](extensions.md).

| Status | Meaning |
|---|---|
| 400 | `with` is on another action, names an extension twice, mixes `none` with names, or names one that is not registered or did not register with `launch`. Checked before arbitration. |
| 400 | A physical iPhone app that loupe can't inject into: `<package> is not development-signed`, or this Mac has no Apple Development identity for the team that signed it, or none at all. When loupe has to find the team, this comes before any extension is asked. |
| 400 | `<package> is not debuggable`: `with` names an extension and `run-as` refuses the app. Nothing was launched. |
| 501 | The target cannot launch with extensions, such as a peer's. |
| 502 | `extension <name>: ...`: the extension did not answer with a 2xx or 204, its answer failed a check, or its reverse, push or attach failed. |

The other launch statuses above apply as well. The trace record adds `with`,
the extensions carried, `skipped`, each skipped one's reason by name, and
`relaunched` when it is true.

`relaunch`, `args` and `env` start a new process rather than bringing a
running one to the front:

```
POST /api/input?target=sim:<udid>
{"action":"launch","package":"com.example.app","args":["-flag","1"],"env":{"APP_MODE":"bench"}}

{"ok":true,"pid":4242,"relaunched":true}
```

- `relaunch: true` stops the app first if it is running. On a simulator that
  is `simctl launch --terminate-running-process`, on a physical iPhone
  `devicectl device process launch --terminate-existing`, on Android
  `am start -S`.
- `args` are the app's process arguments, each its own argv entry, at most 64
  of 1 KiB each. iOS only. On a phone they follow a `--`, so an argument such
  as `-j` reaches the app, not devicectl.
- `env` is set in the app's environment by the rules an extension's env
  follows (Launch-time injection in [extensions.md](extensions.md)): keys in
  capitals and no `LOUPE_CAMERA_FILE`. On a simulator `DYLD_INSERT_LIBRARIES`
  joins the camera shim's; a physical iPhone refuses it, since dyld there
  loads only a library signed by the app's team, which a launch extension
  carries. iOS only.

Either of `args` and `env` implies `relaunch`, since a running process never
sees them. `"relaunched": true` says a running process was stopped.

| Status | Meaning |
|---|---|
| 400 | `args` or `env` on Android, an arg or env key that fails its check, or `args` or `env` with names in `with`. Checked before arbitration. |
| 501 | The target cannot launch with them. |

The trace record adds `args` (the count), `envKeys`, `relaunch` and
`relaunched`, never an arg or an env value.

#### Waiting for a launched app

A launcher can return before the app has drawn anything. `ready` makes loupe
hold the answer until the launched app is in front and its view tree has
stopped changing. It is opt-in: without it, a launch or an install answers as
soon as the launch does.

Launch an app and wait for its sign-in screen:

```sh
curl -H "Authorization: Bearer $TOKEN" "$URL/api/input?target=$ID" \
  -d '{"action":"launch","package":"com.example.app","ready":{"expect":"Sign in"}}'
```

```
{"ok":true,"pid":4242,"ready":{"readiness":"text",
  "signals":{"alive":true,"foreground":true,"tree":true,"settled":true,"text":true},
  "samples":6,"tookMs":912,"foregroundMs":140,"settledMs":912,"expectMs":412}}
```

Install a build, launch it and wait, in one request:

```sh
curl -H "Authorization: Bearer $TOKEN" --data-binary @app.apk \
  "$URL/api/install?target=$ID&launch=1&expect=Sign%20in"
```

The answer is the install's, with `launch` and `ready` beside each other.
**Check for `ready`, not only the status.** A launch that fails or is refused
leaves the install's 200, with `launch.ok` false and no `ready`.

##### What the answer tells you

Use the signals in a successful `ready` response to check what Loupe observed.

| Evidence | In the answer | What it says | What it does not say |
|---|---|---|---|
| Settled | `signals.settled` | The process was alive, its app was in front and one unchanging view tree was read for 250 ms. | What is on the screen. A splash screen that holds still settles. An animation that changes pixels and not the tree can settle too. |
| Drawn (Android) | `signals.drawn` | A frame of the app's window completed after the launch was sent. | What the frame shows. It may be a blank window or a splash. |
| Expected content | `signals.text` | Some node's text, description or value held your `expect`, matched case-sensitively as a substring. | That the node is visible: one that is covered or off screen counts. |

On failure, `signals.settled` stays false. Read the error code to distinguish
`expectMissing` (the tree held still but the text never appeared) from
`unsettled` (the full condition did not hold long enough).

Only `expect` tells one screen from another. Send it when you know a string
the screen you want has and the splash does not. A tree that keeps changing,
such as one with a running clock in its text, never settles, with or without
`expect`.

##### Parameters

| `/api/input` `ready` | `/api/install` query | Default | Meaning |
|---|---|---|---|
| `{}` | `ready=1` | no wait | Wait for the app. |
| `ready.expect` | `expect=` | none | Also require this text, 1 to 256 bytes. |
| `ready.ms` | `readyMs=` | 10000 | Deadline in milliseconds, 1 to 120000, counted from the launcher's return. |

On `/api/install`, `expect` or `readyMs` implies `ready=1`, and all three need
`launch=1`. A launch step of `/api/sequence` takes the same `ready` object.
The CLI and MCP names are in [cli.md](cli.md) and [mcp.md](mcp.md).

`readiness` is `auto`, or `text` when `expect` was sent. `foregroundMs`,
`drawnMs`, `settledMs` and `expectMs` are milliseconds from the launcher's
return to the first sample that had the signal, or to the settling one.
`tookMs` covers the wait; `launch.tookMs` does not include it. A signal the
target cannot report is left out, never `true`.

The wait only reads. It sends no input, opens no URL, answers no prompt and
never launches again.

##### When the wait fails

A failed wait answers with its own status, on an install too. The launch was
sent and the app is left as it is. **Read the screen instead of launching
again:** `GET /api/ui`, or a `wait` action for the node you expect (see
[Wait](#wait)). After a failed install wait the app is installed, though the
answer does not carry the install's fields.

```
{"error":"the app was not in front within 10000 ms of the launch",
 "code":"notForeground","stage":"ready","launched":true,"launch":{"ok":true,"pid":4242},
 "signals":{"alive":true,"foreground":false,"tree":true,"settled":false},
 "front":"com.apple.springboard","samples":21,"tookMs":10004}
```

`stage: "ready"` with `launched: true` marks this kind of failure. `launch` is
the launch's own answer.

| Status | `code` | Meaning | What to do |
|---|---|---|---|
| 504 | `exited` | The app's process ended during the wait. | Read [crashes](#get-apicrashestargetid) or the log. |
| 409 | `promptBlocked` | A permission prompt covers the app; `prompt` describes it. | Answer it ([Permission prompts](#permission-prompts)), then read the screen. |
| 409 | `canceled` | The request was canceled during the wait. | Read the screen. |
| 504 | `notForeground` | The app was not in front in the last sample. `front` names what was, where the platform says. | Read the screen: a browser, a dialog or the home screen may be there. |
| 504 | `noTree` | No sample returned a visible tree attributable to the app. | Take a screenshot. Raise `ms` if the target reads trees slowly. |
| 504 | `notDrawn` | Loupe could not confirm a new Android frame. This also covers a failed baseline read before launch. | Take a screenshot (see [What each target proves](#what-each-target-proves)). |
| 504 | `expectMissing` | The app held still and its tree never held the text. | Read the tree and check the string and its case. |
| 504 | `unsettled` | Anything else: the signals did not hold together over one unchanging tree for 250 ms. | Read the screen; raise `ms` if it was still loading. |

These are answered before anything waits:

| Status | `code` | Meaning |
|---|---|---|
| 400 | `expectInvalid` | `expect` is empty or over 256 bytes. |
| 400 | | `ms` or `readyMs` is out of range, `ready` is on an action other than `launch`, the install's `ready` is not `1` or `0`, or it has no `launch=1`. |
| 501 | `readyUnsupported` | The target cannot wait, or the peer that owns it is too old. Nothing was installed or launched. |

For a peer target, the hub checks the owner's `launch-ready` capability before
forwarding the request. If the owner then reports success with missing or
inconsistent readiness evidence, the hub returns 502. The launch may have
run. Inspect the device before repeating the request, especially after a
sequence whose later steps may already have run.

A launch that fails, or that a hold or a claim refuses, answers as it does
without `ready`, and nothing is waited for. The trace record of the launch
carries `ready`, or the failure's `code`, `signals`, `front`, `samples` and
`tookMs`.

##### What each target proves

| Target | Signals | `ready` proves | It does not prove |
|---|---|---|---|
| Android emulator or device | `alive`, `foreground`, `tree`, `settled`, and `drawn` where it applies | The launched package is top-resumed and its tree held still. With `drawn` true, a frame of its window completed after the launch was sent. | Which screen, unless you sent `expect`. With `drawn` absent, that any frame followed the launch. |
| iOS simulator | `alive`, `foreground`, `tree`, `settled` | The launched bundle is frontmost and its tree held still. | That a frame was drawn, or which screen, unless you sent `expect`. |
| iPhone over USB | `alive`, `foreground`, `tree`, `settled` | The launched app is running and frontmost, and its tree held still. | That a frame was drawn, which screen unless you sent `expect`, or that it is the same process the launch started. A system permission prompt is not detected. |
| iPhone over Wi-Fi | none | Nothing: `readyUnsupported`. | |
| Any other target, such as an apksim or `glos:` row | none | Nothing: `readyUnsupported`. | |

`foreground` is required on every target that answers `ready`. A tree read
returns whatever app is in front, so without it another app's still screen
would pass.

On Android every node in the tree must belong to the launched package.
If a dialog or overlay adds nodes from another package, the
sample cannot settle even if the expected text is present. Loupe still
checks the tree for permission prompts.

On Android API 23 and later, a cold start or a launch that reports
`relaunched` requires `drawn`. Loupe samples the device clock immediately
before `am start` and accounts for clock rounding. A frame close to that
boundary may be too early to confirm. An app that was already running may have nothing new to draw, so the
wait succeeds without it and says why in `drawnOmitted`: `alreadyRunning`.
Below API 23, Loupe reports `noFrameSource`. A failed baseline read
keeps the frame requirement in force even for a running app. Loupe reads frames from Android's
own view renderer, so an app that draws outside it (a `SurfaceView` or a
`NativeActivity`, as games and some frameworks use) may draw and still answer
`notDrawn`.

On a USB iPhone each sample reads the process list twice and the
accessibility tree once. Loupe matches the tree's root process to an
installed app by executable path. If the match is missing or ambiguous,
the sample cannot establish which app is in front. Allow time for at least
two samples.

##### Older servers and peers

`/api/version` lists `launch-ready` on a server that knows `ready`. It does
not say that a given target can wait.

- An older server ignores the parameters and answers without waiting. Over
  HTTP, check `launch-ready` first, or treat a success with no `ready` as not
  waited for.
- The CLI and MCP tools check for `launch-ready` before sending a launch that
  asks for a wait, and fail if the answer comes back without a valid `ready`.
  In the second case the launch has been sent.
- A peer's target is waited on by the loupe that owns it, and its answer comes
  back as it gave it. An owner without `launch-ready` is refused with 501
  before anything is uploaded or launched. An owner that answers a launch
  without `ready` anyway is a 502.

#### Open a URL

`{"action":"openURL","url":"https://example.com/x"}` hands a URL to whatever the
device registered for it: a deep link, a universal link or a web page.

- The URL needs a scheme and a host (`mailto:` has none), no whitespace or
  control bytes, and at most 2048 bytes. Otherwise 400, checked before
  arbitration.
- Nothing handles it: 422 `noHandler`.
- On a simulator, an http or https URL an installed app claims opens in that
  app, and `started` is its bundle ID (see "Universal links on a simulator" in
  `docs/ios.md`). Any other URL goes to `simctl openurl`.
- A physical iPhone opens http and https URLs in Safari, and `started` is
  `com.apple.mobilesafari`. devicectl opens a URL only as the payload of
  launching a named app, so a universal link opens as a page in Safari rather
  than in the app that claims it, and any other scheme is a 400.
- A timeout waiting for the handler to draw still counts as success when the
  device named an activity. The trace carries `timedOut`.

The URL's path and query never reach the trace or an error, because a deep
link can carry a token. The trace has `scheme`, `host` and `urlLen`, and errors
name the URL as `scheme://host/…`.

#### Permission prompts

On an Android phone, an emulator or an iOS simulator, check
`prompt.answeredBy` before acting.
`GET /api/ui` reports the prompt without pressing a button. Loupe checks
again before an agent's `tap`, `swipe`, `scroll`, `pinch`, `longPress`, `text`,
`key`, `button` or `/api/drop`. Hands off, another agent's claim and the human
hold still take precedence. A person can answer in the
viewer, on the device or [from a paired phone](#answering-from-a-paired-phone).

| `answeredBy` | What the agent can do |
|---|---|
| `agent` | Send `answer` or tap a button by `match` or `expect`. Other input gets 409 `promptBlocked` with the prompt. |
| `person` | Do other work and check back. Even `answer` and taps that name a button get 409 `promptBlocked`. Loupe never answers on a timeout. |
| `rule` | Send the intended app input. Loupe answers first and checks the screen again. An explicit `answer` can choose only the rule's choice or `deny`. |

For example, send `{"action":"answer","prompt":"p_1a2b3c4d","choice":"deny"}`
to `POST /api/input?target=<id>`. Answers take turns on each target. Loupe
reads the screen again, checks the ID, taps the named button and waits up to
3 seconds for the prompt to close. A tap by `match` or `expect` alone returns
as soon as the touch goes out. iOS can drop a touch during an animation, so
use `answer` when you need to know whether the prompt closed.

If another prompt follows, loupe checks its policy too. It answers up to
four prompts in one pass, including the first. When the screen clears,
ordinary input proceeds and a selector hidden behind the prompt gets a
fresh lookup. If the next prompt needs an agent or a person, `answer`
returns it in `prompt` and ordinary input gets 409 `promptBlocked`.

A tap can include `prompt` alongside `match` or `expect` to name the prompt
it was planned on. A rule that answers that prompt consumes the tap. The
caller gets `promptGone` even if the app or the next prompt has an identical
button. A bare `x`, `y` never counts as an answer.

| Status | `code` | Meaning |
|---|---|---|
| 409 | `promptGone` | The named prompt is gone. Loupe did not send the requested tap. |
| 409 | `promptBlocked` | A prompt blocks input, the answer is disallowed, a rule failed, or the limit was reached. Check `error` and `prompt` before retrying. |
| 400 | | An agent answering its own prompt named a choice it does not offer. |
| 501 | `notSupported` | Loupe cannot answer prompts on this target. |

A `wait` that misses keeps `noMatch` and adds `prompt`. `launch`, `terminate`,
`openURL` and `rotate` still work under a prompt.

The policy covers only recognised system permission prompts. Loupe doesn't
check input to an iPhone or a cloud device. It does not answer password, Apple Account
or payment sheets, or alerts drawn by the app. If the initial screen check
fails or exceeds 3 seconds, ordinary input can still go through on a simulator
or emulator. A physical phone refuses it with 409 `promptBlocked` and no
`prompt`. The second
screen after `continue` on iOS contacts is missing from the accessibility
tree. Loupe finds it with hit tests and guards it like any other prompt.

#### Permission prompt policy

`GET /api/prompts/policy` returns the defaults and target overrides on this
Mac. Add `?target=<id>` to get just the effective `mode` and `rules` for that
device. For a peer target the hub forwards reads and writes to the Mac
that owns it. Only that Mac applies its policy. Older peers keep their
existing prompt handling.

The file is `prompt-policy.json` beside `config.json`. A missing file means
`auto` with no rules. Loupe reads hand edits on the next check. If the file
is unreadable or invalid, every prompt needs a person. GET returns
`"mode":"ask"` and an `error`. PUT returns 409 until you fix the file.

This example asks a person about most permissions, denies contacts and
grants location only on one emulator.

```json
{
  "mode": "ask",
  "rules": {"contacts": "deny"},
  "targets": {"avd:Pixel_7": {"rules": {"location": "allow"}}}
}
```

Loupe checks the device rule, the all-devices rule, the device mode and
the all-devices mode, in that order. The first match wins. Mode `ask`
requires a person. Both `auto` and `full` let the agent answer on simulators
and emulators. An `unknown` permission always follows the mode.

A physical Android phone is stricter. The all-devices rules don't apply to
it, so only a rule under its own serial in `targets` can let the agent or loupe
answer. Without one a person answers in every mode, on the phone or in a
viewer, and GET with its `?target=` returns `"mode":"ask"`. The exception is
`full` set for that serial, by hand, by a paired phone or by a granted request:
the agent then answers as on an emulator. `full` for all devices does not
reach a physical phone.

Rules are `ask`, `agent`, `deny` or `allow`. A deny rule needs a `deny` button.
Allow tries `allowOnce`, then `allowWhileUsing`, then `allow`. It never picks
`allowAlways` or `continue`. If none of those three grants is offered, the
mode decides. On iOS, an `allow` rule for contacts therefore answers the
second contacts prompt, with all contacts, but not the first.

Rules accept `bluetooth`, `calendar`, `callLog`, `camera`, `contacts`,
`criticalAlerts`, `faceID`, `focusStatus`, `home`, `location`, `mediaLibrary`,
`microphone`, `motion`, `nearbyDevices`, `nearbyInteraction`, `notifications`,
`phone`, `photos`, `photosAdd`, `reminders`, `sensors`, `siri`, `sms`,
`speechRecognition`, `storage` and `tracking`. Other iOS service names
follow the mode.

`PUT /api/prompts/policy` changes one default. Add `?target=<id>` to change
one override. The response has the same shape as GET.

| Body | Change |
|---|---|
| `{"mode":"ask"}` | Ask a person unless a rule applies. |
| `{"permission":"contacts","rule":"deny"}` | Deny contacts. |
| `{"clear":"contacts"}` | Remove the contacts rule at this scope. |
| `{"clear":"mode"}` | Inherit the all-devices mode, or restore `auto` at the top level. |

Any authorised caller outside a share can tighten the policy. Shares cannot
read or change it. Loupe checks the effect of a change, including a clear,
on every permission and target. From tightest to loosest the order is
`deny`, `ask`, `agent`, `allow`. A change that makes any result looser needs a
person: it goes through from a paired phone, or by editing the file on the
owning Mac. From anyone else it gets 403 `promptPolicyLoosening`, unless it is
a request.

The `prompt_policy` MCP tool and `loupe prompt-policy` call this route.

##### Asking for a looser policy

An agent can ask a person to loosen the policy on one device it has claimed.
Send the change with `?target=`, `X-Loupe-Agent` and a `reason` of one line,
up to 200 characters:

```json
{"mode":"auto","reason":"The onboarding test opens 12 permission prompts"}
```

The answer is 202 with the policy still in force and a `request` in state
`waiting`. Do other work and read the policy with `?target=` again. Each
read renews the claim and carries the caller's latest request:

| `state` | Meaning |
|---|---|
| `waiting` | Nobody has answered. Nothing has changed, and nothing changes on a timeout. |
| `granted` | In force until the claim ends, by release or by lapsing. It is not written to the file. |
| `saved` | Saved for this device. It outlasts the claim. |
| `denied` | A person said no. The same change gets 403 for the rest of the claim. |

One request waits per claim. A new one replaces it. A request and its grant
belong to that claim, so claiming the device again starts over. A change the
policy already covers answers 200 with no request: `full` on a simulator in
`auto`, for example, gives nothing more. Without a claim the call gets 409.

A person's later change to the same setting ends the grant for it.

#### Answering from a paired phone

`GET /api/prompts/questions` lists what waits for a person, oldest first, on
this Mac and its peers. A prompt is listed once it stops an agent's input, and
leaves when it closes, even if the agent has released the device by then. A
request leaves when it is answered or the claim ends.

```json
{"seq":7,"questions":[
  {"target":"avd:Pixel_7","label":"Pixel 7","agent":"claude","since":"2026-12-29T10:04:00Z",
   "canAnswer":true,"prompt":{"id":"p_1a2b3c4d","permission":"camera","answeredBy":"person",
   "choices":["allowWhileUsing","allowOnce","deny"]}}
]}
```

A question has a `prompt` or a `request`, and `server` when the device is on a
peer. Pass `seq` back as `?after=` to wait for the list to change, for up to
`?wait=`. `canAnswer` says whether this caller may answer.

`POST /api/prompts/answer?target=<id>` takes one of two bodies:

| Body | Effect |
|---|---|
| `{"prompt":"p_1a2b3c4d","choice":"deny"}` | Presses that button. `"always":true` also saves an `allow` or `deny` rule for the permission on this device. |
| `{"request":"<id>","choice":"grant"}` | `grant` lasts until the claim ends, `always` saves the change for this device, `deny` refuses it. |

The answer has `ok`, `next` when another prompt follows, and `ruleSaved`. If
the button was pressed but the rule was not saved, `ruleError` says why.

| Status | `code` | Meaning |
|---|---|---|
| 403 | `pairedPhoneRequired` | The caller is not a paired phone. |
| 409 | `promptGone` | The prompt closed first. |
| 409 | `promptBlocked` | Another prompt has taken its place. It is in `prompt`; nothing was pressed. |
| 409 | `requestGone` | The request was answered or replaced, or the claim ended. |

Only a phone's own paired session can answer. Loupe refuses the server token,
agent sessions, shares and browser pages. For a device on a peer, the hub
checks the phone and passes the answer to `/api/prompts/relay` on the Mac that
owns it, which accepts it only from a paired hub.

This keeps an agent from approving itself by accident. It is not a boundary
against a program that runs as your user on the Mac: that program can read the
server token, pair itself as a phone, or edit `prompt-policy.json`.

### `POST /api/sequence?target=<id>`

Runs 1 to 50 `/api/input` bodies in order:

```json
{"steps":[
  {"action":"tap","match":{"text":"Email"}},
  {"action":"text","text":"a@b.co"},
  {"action":"tap","match":{"text":"Sign in"}},
  {"action":"wait","match":{"text":"Inbox"}}
]}
```

One round trip replaces one model turn per step, and the cursor moves from step
to step without a pause. Each step is validated, arbitrated, logged and traced
as if sent alone, so a person who takes the device back stops the sequence at
the next action step. A coordinate `tap` or `swipe` is preceded by a `move`.

A hold is checked once per step, just before the step acts. It does not
interrupt a step already running, and it never undoes earlier ones: the steps
before the refused one stay done, the refused step and the ones after it do
not reach the device, and the response is that step's 409 `humanHeld` with
`retryAfterMs`, `"failed"` set to its index and `steps` ending at it. The
sequence is not queued or resumed; once the hold lapses, send the rest as a
new sequence, starting from the failed step after reading the screen again.
`wait` steps and a match's lookup only read, so a hold never refuses them.

If every step answers 200, the response is `{"ok":true,"steps":[...]}`. The first
step that answers anything else stops the rest. The response then carries that
step's status, `"failed": <index>`, its `error` (prefixed `step N:`) and `code`
at the top level, where a single input would put them, and `steps` with each
step's `status` and `body` up to and including it.
A step refused with `promptBlocked` also puts its `prompt` at the top level, so
the next call can answer it.

A step that depends on an earlier step's screen should look for its node with
a `wait`, or with `waitMs` on its own `match`. A coordinate `tap` can carry
`expect` instead, so the sequence stops at 409 `expectMismatch` rather than
tapping the wrong screen.

### `POST /api/drop?target=<id>&x=<px>&y=<px>`

Pastes the request body, an image, into the text field at x, y. iOS simulators
only. Answers 200 `{target, ok, tookMs}`. MCP tool `drop` takes a path on
disk. Timing and limits are under Clipboard in `docs/targets.md`.

| Status | `code` | Meaning |
|---|---|---|
| 400 | | Not PNG, JPEG, GIF, WebP or HEIC (a video included), or `x`/`y` missing or not integers. |
| 413 | | Over 50 MiB. |
| 422 | `noPaste` | No Paste appeared at the point. It is not a field that takes an image. Fall back to `/api/media`. |
| 422 | `pasteFailed` | Paste was tapped, then tried once more, and the field's value still did not change. A field that exposes no value is taken on trust. |
| 501 | `unsupported` | Not an iOS simulator. |
| 501 | `simcapOutdated` | The simcap helper predates image paste. Run `make simcap`. |

It is input: claims, hands-off and the human hold apply as to a tap, and
`X-Loupe-Viewer` makes it a person's. Viewers see the cursor move to x, y and
a `tap` event there. The image is never traced.

### `POST /api/push?target=<id>&package=<bundle-id>`

Delivers the request body, an APNs payload, to the app with that bundle ID, as
`xcrun simctl push` does. iOS simulators only; a physical iPhone needs real
APNs, and a peer server's simulator answers 501, as with `/api/drop`. The body
is forwarded as sent, so keep it to JSON with an `aps` object, 4096 bytes at
most. Answers 200 `{target, ok, package, bytes, tookMs}`; `ok` means simctl
accepted the push, not that a banner appeared. MCP tool `push` takes the payload
as an object. Notification extensions, permission and the foreground case are
under Push notifications in `docs/ios.md`.

```sh
curl -X POST -H 'Content-Type: application/json' \
  -d '{"aps":{"alert":{"title":"Hi","body":"Hello"}}}' \
  "$LOUPE/api/push?target=sim:<udid>&package=com.example.app"
```

| Status | `code` | Meaning |
|---|---|---|
| 400 | | `package` missing or not a bundle ID, an empty body, a body that is not a JSON object, or no `aps` object in it. Checked before arbitration. |
| 404 | `notInstalled` | The simulator has no app with that bundle ID. |
| 413 | | Over 4096 bytes. |
| 501 | `unsupported` | Not an iOS simulator. |
| 502 | | The simulator is shut down, simctl failed (its reason line is the `error`), or it did not finish in 10 s (the `error` names the step that was running: `app lookup` or `simctl push`). |

It is input: claims, hands-off and the human hold apply as to a tap. The
payload is never traced, only its size.

## Apps and files

### `GET /api/app?target=<id>`

The foreground app on an Android target: package, resumed activity, and best
effort `versionName`, `versionCode`, `pid` and `apkPath`. A simulator answers
501 here.

An apksim simulator answers with `package` and `activity` only, from the
engine's shown window or else the last launch Loupe sent. Running with no app
started (no engine yet), it answers 200 `{"package":"","activity":""}`.
Stopped, it answers 502, as a stopped emulator does. The read does not count
as use, so polling it does not hold off the idle stop.

`?package=<name>` asks for one app's process ID instead, in front or not:

```
GET /api/app?target=sim:<udid>&package=com.apple.Preferences

{"package":"com.apple.Preferences","pid":4242}
```

If two simulators run the same app, each returns its own process ID.
Loupe checks the processes started by that simulator's `launchd_sim` and
falls back to `launchctl list` inside the simulator if it can't identify
them all. On Android it runs `pidof` on the device. This read needs no claim.

| Status | `code` | Meaning |
|---|---|---|
| 400 | | `package` fails the package or bundle ID pattern check. Nothing is sent to the target. |
| 409 | `appNotRunning` | The app has no process, including when it isn't installed. Launching it changes the answer. |
| 501 | | The target cannot look one up: a physical iPhone, Revyl, synthetic, or a target on another Mac. |
| 502 | | The lookup itself failed. |

### `GET /api/apps?target=<id>`

The apps installed on an apksim simulator, sorted by package, read from its
sandbox's `data/system/packages.json`, so it answers with the simulator
stopped too. The framework package `android` is left out. `launchable` is
true when the app has a MAIN activity, which a launch with only `package`
starts. It is a read and needs no claim.

```
GET /api/apps?target=apksim:phone

{"apps":[{"package":"run.handset.porchlight","label":"Porchlight","versionName":"1.0","versionCode":1,"launchable":true}]}
```

With nothing installed, `apps` is `[]`. Other targets answer 501; 502 means
the list could not be read.

### `PUT /api/app-file?target=<id>&package=<bundle>&path=<path>`, `GET` the same

Writes the request body to one file in a physical iPhone app's data
container, or reads one back. `path` is relative to the container, such as
`Library/myext/state.json`. It follows the same rules as an extension's
[`files[].dst`](extensions.md#what-loupe-checks), so loupe's camera files
are off limits. The app can be running or not.

```
PUT /api/app-file?target=ios:<udid>&package=com.example.app&path=Library/myext/state.json
<bytes>

{"path":"Library/myext/state.json","bytes":2048}
```

`GET` returns the file's bytes as `application/octet-stream` with no size
cap. A one-off read uses `devicectl device copy`. If you poll the same app,
loupe can reuse a connection to its container for regular files up to 4 MiB.
Each GET reads the file again. Larger files and failed direct reads go
through devicectl.

A PUT body is at most 64 MiB. PUT uses devicectl, which makes the folders
`path` names. The route needs the token but no claim, since it doesn't drive
the screen. The trace records `app-file-put` or `app-file-get` with the package,
path, size and time, never the bytes, and with the error for every refusal
once the target is found. Loupe neither signs what it writes nor deletes
anything.

GET can repeat two errors for up to five seconds, even if the phone has
since come back or the app was installed outside loupe. A 404 for an
uninstalled app applies to that bundle on that phone. A 502 for an
unreachable phone applies to all its bundles. The trace marks repeated
answers with `cached: true`.

Loupe clears both errors when it sees the phone return or a devicectl
call on that phone succeeds, including an install or PUT. PUT bypasses
the cache. GET always retries a missing file.

| Status | Meaning |
|---|---|
| 400 | `package` or `path` fails its check, the target isn't a physical iPhone (`app files are not supported on <kind>`), or a GET's `path` is a folder. |
| 404 | The app isn't installed, or a GET's file isn't there. |
| 413 | The body is over 64 MiB. |
| 502 | devicectl failed. |

### `GET /api/files?target=<id>&path=<path>[&package=<app>]`

Reads a file or folder a test left on the device, so an agent can fetch
Macrobenchmark traces without `adb pull`. It never writes to the device. A
file comes back as its bytes (`application/octet-stream`, with
`Content-Length`). A folder comes back as a tar (`application/x-tar`) of the
folders and regular files in it, each named under the folder's own name.
Symlinks, hard links and anything else are left out, except that a hard
link in an app's data folder comes through as a file. `X-Loupe-Path` names
the path that was read, after links are resolved.

Where a pull may read depends on the target:

- **Android**: what `adb pull` reads. Any absolute path the adb shell user
  can read: all of shared storage (`/sdcard`, `/storage/emulated/<user>`,
  `Android/data` and `Android/media` included), `/data/local/tmp` and the
  rest. Macrobenchmark and the AndroidX test runner's
  `additionalTestOutputDir` write to `/sdcard/Android/media/<package>/`. An
  app's private data, `/data/data/<package>/` or `/data/user/<n>/<package>/`
  (`user_de` too), is read as the app through `run-as`, which Android allows
  only for a debuggable build: a release build's data answers 403. Pull an
  app's `databases` folder rather than one `.db` file to get its `-wal` and
  `-shm` files with it. The path is resolved on the device with
  `readlink -f`, and the resolved path is what is read. A folder's files the
  shell user can't read are missing from the tar. An app's data folder is
  read one file at a time, each checked once it is open, at roughly 10 ms
  a file: an entry the app can't read, one swapped or removed during the
  pull, and one with a newline in its name are left out. A file that
  changes size while it is read is cut or padded with zeros to the size it
  had when it was opened. An entry dated before 1970 or after the year
  9999 is pulled with the date 1970-01-01. A read through `run-as`
  must resolve inside that app's data folder: a symlink in `files/` that
  points at `/sdcard` or another app's data answers 403, even where the
  shell user could read the target by its own path, or the app can't
  search the folders on the way to it. `/data/data/<package>` and
  `/data/user/0/<package>` count as the same folder: on API 37 the second
  is a bind mount that `readlink -f` doesn't fold, and a link the app made
  from `getFilesDir()` resolves under it. With `package`, `path`
  is relative to the app's data folder (`files/trace.log`, or left out for
  the folder itself), so `package=com.example.debug&path=files` reads the
  same folder as `path=/data/data/com.example.debug/files`. An absolute
  `path` beside `package` is a 400.
- **iOS simulator and physical iPhone**: a development app's data container,
  named by `package` (the bundle ID). `path` is relative to the container,
  such as `Documents/run.json`. Each part of it is letters, digits, `.`,
  `_` and `-`, so a folder with a space in its name is pulled as part of
  its parent. Unlike `/api/app-file`, loupe's own camera files can be read.
  Leave `path` out to pull the whole container, which holds everything the
  app keeps, an account's data included. A simulator
  is read from its folder on the Mac, and a symlink that resolves outside the
  container is refused. A physical iPhone is copied to the Mac with
  `devicectl device copy from` first.

```
GET /api/files?target=<serial>&path=/sdcard/Android/media/com.example.benchmark/

<tar: com.example.benchmark/, com.example.benchmark/Startup_iter000.perfetto-trace, ...>
```

A path with a `.` or `..` segment, a quote, `$` or another character outside
the allowed set is refused before anything reaches the device. Unlike the other reads, a pull is refused on a target
marked hands off or claimed by another agent, since it reaches into the
device's storage, not only its screen. A person at the phone doesn't hold it
off. The trace records `pull` with the package, path, bytes, entries left out
(`skipped`) and time.

#### Listing a folder: `list=1`

On Android, `list=1` answers one level of a folder as JSON instead of a tar,
so an agent can find a file before pulling it. It reads where a pull reads,
under the same checks, claims and trace action (`pull`, with `list: true`
and `entries`, the same count as `total`). `limit` caps the entries returned: 500 by default,
5000 at most.

```
GET /api/files?target=<serial>&package=com.example.debug&path=files&list=1

{"path":"/data/data/com.example.debug/files",
 "entries":[{"name":"logs","type":"dir","size":4096,"modified":1765375320},
            {"name":"trace.log","type":"file","size":18234,"modified":1765375320}],
 "total":2,"truncated":false,"skipped":0}
```

`path` is the folder after links are resolved. `entries` are sorted by name,
each with `type` (`file`, `dir`, `symlink` or `other`), `size` in bytes and
`modified` in Unix seconds. A symlink is listed, not followed. `total` counts
the entries before `limit`, so `total` minus the entries returned is how many
`limit` cut, and `truncated` says it cut some. `skipped` counts names left
out because no `path` could name them (a quote, `$` or another character
outside the allowed set); they are not in `total`. There is no paging: a
folder past 5000 entries answers its first 5000 by name. If the folder
changes while it is listed, so the names and their details don't add up,
loupe lists it once more and then answers 502.

| Status | Meaning |
|---|---|
| 400 | `path` is missing or fails its check, `limit` is outside 1 to 5000, or `list=1` names a file. |
| 403 | The path resolves outside where the target allows pulls (an iOS container, or an Android app's data folder for a read through `run-as`), names an Android app's private data and the app isn't debuggable, or resolves to something that is neither a file nor a folder. |
| 404 | The path or the app isn't there. |
| 409 | `handsOff`, or `claimedBy` another agent. |
| 501 | The target can't pull files (a peer server's target), or `list=1` on a target that isn't Android. |
| 502 | The device failed before the first byte. Once bytes have gone out, a failure cuts the connection, so a short body never looks whole. |

### `POST /api/install?target=<id>`

Installs the request body as an APK, or as the APKs built from an App Bundle
(below). A `multipart/form-data` body installs a base and its splits together:

```sh
curl -F apk=@base.apk -F apk=@split.apk "$URL/api/install?target=$ID"
```

Up to 64 file parts, any field name. **Splits are the normal case**: anything
built from an App Bundle is a base plus config splits, and the base alone is
refused with `INSTALL_FAILED_MISSING_SPLIT`.

**An App Bundle (`.aab`)**, as `flutter build appbundle` and EAS build by
default, goes as the whole body or as the only file part. loupe knows it by
the `BundleConfig.pb` at its root, not by its name. bundletool reads the
device's spec over adb, builds the APKs that spec takes, and those install as
a base and splits would; `splits` in the response names them, base first.
This needs bundletool on the Mac running loupe: `brew install bundletool`, or
`-bundletool` pointing at a bundletool script or `bundletool-all.jar` (a jar
also needs a Java runtime). It is looked up on each install, so installing it
needs no restart.

bundletool signs what it builds with `~/.android/debug.keystore`, the key
Gradle debug builds create, not with the bundle's own key. Without that file
it builds unsigned APKs, which no device installs, so loupe stops there with
a 501 `noDebugKeystore` and nothing reaches the device. A release `.aab`
installs debug-signed too.

| Param | Effect |
|---|---|
| `allowTest=1` | Allows `android:testOnly` APKs, which is what Android Studio's Run produces. Without it: `INSTALL_FAILED_TEST_ONLY`. |
| `downgrade=1` | Passes `-d`, so an APK with a lower `versionCode` replaces the installed one. The package manager allows it only for a debuggable app; a release build is still refused, and the 422 `hint` says to uninstall first. Android only. |
| `launch=1` | Launches the installed package afterwards. |
| `ready=1`, `expect=`, `readyMs=` | With `launch=1`, waits until the app is ready ([Waiting for a launched app](#waiting-for-a-launched-app)). |
| `package=` | Names the package when `aapt2` is not available. |

| Status | Meaning |
|---|---|
| 400 | A part is not a zip (the error names it), or an `.aab` came with other files. |
| 413 | Upload over 1 GiB. |
| 422 | The package manager refused. The response has adb's output and the `INSTALL_FAILED_*` code split out. `INSTALL_FAILED_VERSION_DOWNGRADE` adds a `hint`: retry with `downgrade=1` (debuggable app) or uninstall first. |
| 422 | `code: "BUNDLETOOL_FAILED"`: bundletool refused the `.aab` itself: a config or manifest it cannot parse, an entry path it rejects, an entry whose compressed data ends early. `reason` is its error line and `output` all it printed. |
| 501 | `code: "noBundletool"`: an `.aab`, and no bundletool on this Mac. `code: "noJava"`: bundletool is a jar and no Java runtime was found. `code: "noDebugKeystore"`: no `~/.android/debug.keystore` to sign the APKs with. The error says what to install or create. |
| 502 | adb or the device failed. For an `.aab`, also: no adb for bundletool to run, bundletool failing to read the device's spec, its JVM exiting before bundletool reported an error, a file error on this Mac while bundletool ran (a missing temp directory, a full disk), and `extract-apks` writing no APKs for the device or more than 64. The error says which. |

Any `Failure [...]` line fails the install whatever adb's exit status, and so
does a zero exit with no `Success` line.

A successful install names its `package`, read from the APK. If `aapt2` is
missing, `?package=` stands in. If `aapt2` reads a different name than
`?package=`, the response carries `packageError` and nothing is launched.

`launch=1` arbitrates like `/api/input` (a held target is
`launch.code: "humanHeld"`). The outcome is a nested `launch` object (`ok`,
`activity`, `pid`, `with`, `error`, `code`, `retryAfterMs`, `tookMs`). It
carries every launch extension that can serve it, like a launch that leaves
out `with`, and `with` lists each one loaded or skipped. **The response status
stays the install's**: the APK is on the device whatever the launch says. The
exception is a `ready` wait that fails
([Waiting for a launched app](#waiting-for-a-launched-app)).

Request `timings=1` to see where an install spent time without waiting for
readiness. A readiness request includes timings automatically. In either
case, a 200 or an installer refusal (422) includes `spans` in milliseconds.
The fields are `stage` (reading and writing the upload), `unpack`
(an iOS archive, or an `.aab`'s APKs), `install`, `gap` (from the install to
the launch) and `launch`. They are consecutive from the start of the request,
and the server's log names any over 2 seconds. For a successful wait, add
`ready.tookMs` separately. The launch span ends before the wait starts.
The trace also gets a `request`
record for every `/api/*` call that is not a stream, with `path`, `method`,
`start`, `status` and a `tookMs` that covers the whole handler, so writing the
response and removing the staged upload show as what `spans` do not account
for.

**On an iPhone or a simulator** the body is one `.ipa`, or a zipped `.app`
(Finder's Compress, or `ditto -c -k --keepParent Name.app Name.zip`). Two file
parts are a 400. `package` is the bundle ID from the app's `Info.plist`, so
`launch=1` works the same way; `allowTest` and `package=` do nothing, and
`downgrade=1` is a 400 `code: "unsupported"`, answered before the body is read.
The MCP `install` tool and `loupe install` take the `.app` directory and zip
it themselves ([mcp.md](mcp.md)).

```sh
curl --data-binary @Name.ipa "$URL/api/install?target=ios:$UDID&launch=1"
```

- A phone installs through `devicectl device install app`, over a cable or
  Wi-Fi. The app must be signed for that phone. A refusal is a 422 whose
  `code` is CoreDevice's innermost error, such as
  `com.apple.dt.CoreDeviceError 3000` for a bundle that is not valid, with
  each level's description in `reason`. A 22 MB debug build took 8s on an
  iPhone 16 Pro on iOS 27.
- A simulator installs through `simctl install` and takes a simulator build.
  A phone's `.ipa` is refused with "Needs to Be Updated"; a simulator that is
  not booted, with "Unable to lookup in current state: Shutdown". Both are a
  422 with `code: "simctlInstall"`.
- An archive with no `.app`, two of them, or an entry or link that leaves the
  bundle is a 400. So is one that stores a file under a link, gives a file and
  a link the same name, or has a link target over 1023 bytes. Links that stay
  in the bundle are kept, including ones to files listed after them or to
  nothing.
- An app that unpacks to over 4 GiB is a 413. It is refused up front, before
  anything is written, when the sizes the zip declares add up to over 4 GiB,
  and the bytes written are counted as well, since a header can lie. An upload
  over 1 GiB is a 413 too; `error` says which. A refused archive leaves
  nothing on disk.
- macOS's own entries are skipped when the archive is unpacked: `__MACOSX/`,
  and the AppleDouble `._*` files plain `ditto` writes beside each file with
  extended attributes. Installed as they were, a `PlugIns/._Name.appex` failed
  a simulator install with "Failed to create app extension placeholder". If
  a refusal still names a `._` file, `reason` says so and gives the zip that
  leaves them out: `ditto -c -k --norsrc --noextattr --noqtn --keepParent`.

### `DELETE /api/install?target=<id>&package=<name>`

Removes an Android app and its data (`pm uninstall`). This is the way past an
`INSTALL_FAILED_VERSION_DOWNGRADE` that `downgrade=1` cannot fix. It reuses
`/api/install` rather than adding `/api/uninstall`: one resource, and the
install route's package and target parameters already mean the same thing.

Unlike an install it destroys state, so it is claimed and held like `/api/input`: another
agent's claim, hands off and a person using the device are each a 409 before
anything reaches the device. It is recorded in the event trace as
`action: "uninstall"` with the package and outcome.

| Status | Meaning |
|---|---|
| 200 | `{target, ok, package, output, tookMs}` |
| 400 | `package` is not a package name, or the target is an iOS simulator or iPhone (`code: "unsupported"`; remove the app on the device). |
| 404 | `code: "notInstalled"`. |
| 409 | Claimed by another agent, hands off, or held by a person. |
| 422 | The package manager refused (a device-policy app, say). `code` is the `DELETE_FAILED_*` reason. |
| 501 | The target is an apksim simulator, which has no uninstall. |

### `POST /api/media?target=<id>`

Adds the request body, a photo or a video, to the device's library so it shows
in Photos or Google Photos. Answers 200 `{target, ok, name, kind, bytes, tookMs}`.

- The type comes from the file's leading bytes: PNG, JPEG, GIF, WebP, HEIC,
  MP4 or MOV. Anything else is 400, before anything is pushed.
- Over 1 GiB is 413.
- Android and iOS simulators only (a simulator must be booted). Physical iOS
  devices and synthetic answer 501.
- Not arbitrated, because it changes no screen.

The MCP tool is `add_media`, which takes a path on the machine running it.

Dropping a file on the viewer page routes it by type (`web/drop.js`). A picture
goes into a simulator text field through `/api/drop`, not here.

### `GET /api/hardware?target=<id>` and `POST /api/hardware?target=<id>`

Use the bearer session that opened the device in Handset. A paired session
can only send input as a viewer it opened. Another session’s viewer gets
403 on POST and 409 on the camera WebSocket. Shares cannot use this route. GET lists the selected device’s inputs. Omitted fields
are unavailable.
A simulator can return `apps` (installed user bundle IDs), `app` (the active
test app), `camera`, `location`, `biometric`, `motion`, `microphone` and
`audio`. A target without an adapter returns 501. Cloud targets do not
forward hardware.

For a peer target, send the live session’s `X-Loupe-Viewer` on GET, POST
and the camera WebSocket upgrade. Use the same Handset pairing that opened
the viewer. The hub checks the viewer and forwards the request through its
own paired connection to the owner. Both Macs must support the relay.
See [Working on a peer target](remote-targets.md#working-on-a-peer-target).

A physical iPhone returns `camera: "development"`. Its `apps` list contains
developer bundle IDs with accessible data containers, excluding test runners.
The signing team is checked at launch. Once a JPEG has been accepted, send
`launch` to `/api/input` with the selected bundle ID as `package` and
`with: []`. This can restart the app. Keep sending frames during launch so
the camera lease stays active. The next frame reports `applies: "live"`
while a camera-enabled app is running on the phone.

If a JPEG reply includes `cameraGeneration`, send subsequent JPEGs with
`X-Loupe-Camera-Frame: <generation>:<sequence>`. Start at 1 and increase
the sequence for each frame. If the reply also sets `cameraAVC` to true,
Handset can upgrade a GET on the same URL to a WebSocket. Send the viewer
header and `X-Loupe-Camera-Generation` with that generation. Omit `Origin`.
Wait for the binary `avc1` greeting before sending video.

Each binary message is a 13-byte header followed by one `LAV1` access unit
of at most 512 KiB. Bytes 0 to 7 hold the big-endian frame sequence, which
must increase. Bytes 8 to 12 carry Handset’s timing code, which Loupe
ignores. Every access unit must be an IDR frame. The reply is the 8-byte
sequence. With `X-Loupe-Camera-Preview: 1` on the upgrade, the reply can add
the normalized edges of the picture on screen, as four big-endian uint16
values.

POST requires `X-Loupe-Viewer` from the live session. For the camera, send
`image/jpeg` with a raw JPEG up to 2 MiB and 1920 pixels on each side.
For other inputs, send `application/json` with `action` and the fields
below. The JSON body can be up to 16 KiB.

| Action | Payload |
|---|---|
| `location` | `values` holds latitude and longitude in degrees |
| `motion` | `values` holds x, y and z acceleration in m/s² |
| `microphone` | `pcm` holds up to 8192 bytes of base64-encoded signed little-endian 16 kHz mono PCM16 |
| `audio` | The reply’s `pcm` contains the next playback block in the same format |
| `match`, `nomatch` | Simulate a biometric prompt result. Android uses fingerprints 1 and 2147483647 |
| `enroll`, `unenroll` | Change simulated biometric enrollment on an iOS simulator |
| `launchTest`, `endTest` | Reopen the selected `app` with or without test support |
| `biometricStatus` | Read the active test `app`’s pending `requestID`, if any |
| `confirmBiometric` | Send a simulated result for the selected `app` and current `requestID` |
| `watchBiometric` | Register an `activityToken` for the selected `app`. Omit the token to stop alerts |

`biometryPush: true` means this server can send Live Activity updates for
`watchBiometric`. It needs APNs credentials on the Mac paired with Handset.
A watch lasts up to 15 minutes. It ends early if the pairing is revoked,
another viewer takes control, the test app stops answering or APNs rejects
the token. While a physical iPhone is still launching a test app, other test
actions on it get 409.

When `automaticRequests` is true, a paired Handset viewer can follow the
RequestCheck checkout build after a normal launch. Set `automatic` to true
on `biometricStatus`, `watchBiometric` and `confirmBiometric` for this mode.
A pending request includes a `requestID` and a `requestKind`. For `login`,
the only valid decision is `login`. For `checkout`, use `approve`, `decline`
or `cancel`. Loupe checks the pairing, process, launch, request kind and
deadline before writing a reply, then checks the app’s receipt.

When `checkoutConfirmation` is true, Handset can use `launchTest` with
`dev.bmcreations.loupe.requestcheck.checkout` on iOS or Android. This
requires a paired Handset viewer and the debug checkout fixture. Read its
current `requestID` with `biometricStatus`. Only this app accepts a
`decision` on `confirmBiometric` and requires one of `approve`, `decline`
or `cancel`. These results apply only to the sample order. They carry no
payment credentials. The viewer can opt into `watchBiometric` for alerts.
On a simulator or Android, `endTest` does not apply to this app. Launch it
normally instead.

A paired Handset session can see `debugBiometry` on a
physical iPhone. The list of development apps describes container access.
Only a cooperating debug app can acknowledge a test launch. The same pairing
then sees `app` and `automaticBiometry`. A physical iPhone rejects `match`,
`nomatch` and enrollment actions. No action answers a system biometric prompt
on a physical device.

“Paired” here means a bearer session from a pairing code that is not marked
as an agent’s. The master token itself, share links and `loupe pair -bearer`
tokens get 403 for a physical biometric test. A `-bearer` token minted by an
older loupe carries no agent mark and still passes, so revoke it with
`loupe sessions revoke <id>` and mint a new one. This is a guard against
accidents, not a boundary: the master token can mint and redeem an unmarked
pairing. On simulators and emulators, `match`, `nomatch` and enrollment need
no pairing. See [RequestCheck](ios.md#test-a-simulated-match-on-a-physical-iphone).

For simulator audio and motion, include the active `app` bundle ID. Prefix a
continuous action with `stop.` to release it, including `stop.camera` for
the JPEG feed. A second writer or detached viewer gets 409. Abandoned
inputs expire after six seconds, or 30 seconds for location. The simulator
clears its simulated location. Android keeps the last GPS fix. Camera
sharing replaces the target’s staged image and clears it when sharing ends.

### `POST /api/camera?target=<id>`, `DELETE /api/camera?target=<id>`

`POST` points the device's back camera at the request body, a PNG or JPEG sent
raw. `DELETE` gives the camera back. Both answer 200 `{target, ok, applies,
tookMs}`; `POST` adds the image's `width` and `height`. When an AVD is running
on Handset Camera the frame goes to that live feed instead of being staged, and
the answer adds `live: true` — so a client streaming frames can tell a fed frame
from a staged still, which both otherwise report as `applies: boot`. A fed
frame gives way to the camera's placeholder once no frame has come for a
minute; add `hold=1` to keep a still image up until the next frame or
`DELETE /api/camera/feed`.

An AVD can instead use one of the Mac's cameras: `POST` with
`Content-Type: application/json` and `{"hostCamera": "<name>"}`, a name from
`GET /api/camera/sources` (answers 200 `{target, ok, applies, hostCamera,
tookMs}`). Anything else is read as an image. Staging an image drops a staged
Mac camera and the reverse, and `DELETE` clears either. Simulators and
physical iPhones answer 501 to `hostCamera`.

Supported on AVDs, iOS simulators and physical iPhones. Physical Android
devices, `emulator-` serials and synthetic answer 501. Not arbitrated.

| Status | Meaning |
|---|---|
| 400 | Not a PNG or JPEG, or over 8192px a side. |
| 400 | A JSON body without `hostCamera`. |
| 404 | `hostCamera` names a camera the emulator does not list. |
| 413 | Over 32 MiB. |
| 501 | `hostCamera` on anything but an AVD. |
| 503 | Handset Camera's live feed is set up but unreachable: not installed on the Mac, no helper (Handset has not registered one, see `POST /api/camera/helper`), or another feeder on the Mac holds it. |

`applies` says when an app sees the image:

| Value | Meaning |
|---|---|
| `cameraOpen` | AVD booted with the camera flag. The next time an app opens the camera. A preview already showing keeps the old image until the app closes and reopens the camera. |
| `boot` | AVD running without the flag, or not running. Shut it down and boot it through loupe. |
| `live` | iOS: an app with the shim is running and follows swaps. AVD with a Mac camera: the emulator already runs with `-camera-back` for that camera, so there is nothing to do. |
| `launch` | iOS: no such app is running. The next launch picks the image up. |

**AVDs.** The emulator takes an image only as a boot flag, so loupe passes it
on any boot it starts while an image is staged. Turning the image on or off
therefore costs one cold boot (about 14 to 15 seconds against 3.4 from the
snapshot, measured on one AVD). A new image at the same path loads warm.
`DELETE` on an AVD running with the flag stages black. The image is fitted
whole and centered so the app sees all of it.

A Mac camera is staged by name and looked up on each boot loupe starts:
loupe runs `emulator -webcam-list` and passes `-camera-back webcamN` with the
camera's current label, since labels shift as cameras come and go and the
emulator takes no device id. If the camera is not connected at that boot, the
AVD boots with its own camera and the reason goes to the server log; the name
stays staged. Switching the camera source (none, an image, a Mac camera,
another Mac camera) changes the boot config, and the emulator refuses a
snapshot saved under another camera, so that boot cannot load `loupe-warm` and
is a cold one.

### `DELETE /api/camera/feed?target=<id>`

Stops the live feed of an AVD on Handset Camera. The camera shows its
placeholder at once instead of repeating the last frame for up to a minute,
and stays staged, so the next frame posted plays with no restart. The feed is
the Mac's, so every AVD on Handset Camera goes blank. Answers 200 `{target,
ok, applies: "live", live: true, hostCamera}`; 409 when the AVD is not on
Handset Camera; 501 on other targets.

### `POST /api/camera/helper`, `DELETE /api/camera/helper`

Handset Camera's live feed runs through `loupe-camfeed`, a helper that stays
in Handset.app. A loupe outside Handset has no helper beside it, so Handset
posts where its copy is each time it connects:

```json
{"path": "/Applications/Handset.app/Contents/Helpers/loupe-camfeed"}
```

loupe takes the path only when it is an absolute path to a regular executable
file named `loupe-camfeed`, not a symlink, and `codesign` finds it signed with
the identifier `dev.bmcreations.loupe.camfeed` by Handset's team
(`2X56L589EV`), both fixed in loupe. It checks the signature again before each
start of the helper, on the copy that start picked, even when Handset
registered another copy while the start was under way. While the registered file is gone, the lookup skips it.
A registered file that fails the check before a start is dropped: the frame
that started it is already accepted, and the next one goes on down the lookup
below, answering 503 with no helper when nothing else is found. Handset
registers again on its next connect.

`DELETE` forgets the helper, so no later start runs it. A helper already
running is not stopped: it exits once no frame has reached it for a minute,
and while a still is held (`POST /api/camera?hold=1`) that wait starts only
when the feed is stopped (`DELETE /api/camera/feed`, or unstaging the camera).

Both methods take loupe's own token as `Authorization: Bearer` and no other
credential: not a paired session, the `loupe_token` or `loupe_session`
cookie, `?token=`, or a share. The helper is a program loupe runs, so the
route asks for what only the user's own processes can read from loupe's
token file. A loupe run with `-no-auth` has no token, so it refuses both
methods. A caller reads loupe's token file and sends its contents as the
header.

The registration is held in memory, so a restarted loupe has none until
Handset posts again.

Both answer 200 `{ok, path}` (`path` absent after `DELETE`). Not tied to a
target and not arbitrated.

The helper is looked up in this order: `$LOUPE_CAMFEED`, the registered
helper, the file beside the loupe binary, then `.build/loupe-camfeed` in the
working directory.

| Status | Meaning |
|---|---|
| 400 | No `path`, or the path is not a `loupe-camfeed` file as above. |
| 401 | No credential the API takes. |
| 403 | A credential other than loupe's own token as a Bearer, or a loupe run with `-no-auth`. Nothing is registered or forgotten. |
| 422 | The file's signature does not carry the identifier and team, or this is not a Mac. |

### `GET /api/camera/sources?target=<id>`

The Mac's cameras as the AVD's emulator lists them:
`{target, cameras: [{name, label}]}`. `name` is what `hostCamera` takes;
`label` is the emulator's current `webcamN`, which changes between boots.
Other targets answer 501. The MCP tool is `camera_sources`.

**iOS simulators.** The simulator has no camera, so loupe builds a shim on the
first `POST` (about 4 seconds) and `launch` (the `/api/input` action and the
MCP tool) starts the app with it, **relaunching it** if it is running without
the shim. An app that already has the shim is only brought to the front.

While an image is staged, loupe also sets the shim in the simulator's launchd
environment, so an app started any other way, from its icon or by
`simctl launch`, gets it too. An app started with its own
`DYLD_INSERT_LIBRARIES`, as Xcode's Run does with Main Thread Checker on,
replaces that value and has no camera until loupe's `launch` relaunches it.
The shim does nothing in a process that is not an installed app, or when no
image is staged.

The shim supplies one back camera, 1920x1080 frames at 30 per second, QR
metadata detection and a preview layer. It differs from a phone in these
ways: `videoRotationAngle` is kept but not applied, QR bounds are in the
landscape frame's coordinates, metadata is QR only (asking for another type
throws), and there is no photo or movie output. `DELETE` makes apps with the
shim see black, clears the simulator's environment, and makes later launches plain.

**Physical iPhones.** The same shim, for **development-signed** apps only:
dyld ignores the launch environment in an App Store, TestFlight or enterprise
build. The app must be signed by a team this Mac has an Apple Development
identity for, which holds when it was built and installed from this Mac. The
phone must be unlocked. Otherwise `launch` answers 422 `noCameraShim`, except
that an ad hoc or enterprise build whose first copy into the app fails answers
that copy's error and keeps running. A launch copies the shim and the image
into the app before it restarts it, so a launch that cannot copy them leaves a
running app as it was. Signed copies that are gone from the Mac's cache are
signed again on the next camera call or launch, with no restart. Each
devicectl call takes 1 to 5 seconds, and a launch has a 2 minute budget while
an image is staged.

An app that needs something the shim does not fake can read the staged image
itself in a debug build. `LOUPE_CAMERA_FILE` names the file (relative to the
app's home on a phone). Feed the scanner from it, skip `AVCaptureDevice`, and
re-read it when its modification date changes:

```swift
#if DEBUG
/// Frames from the image loupe stages, for a build loupe launched.
final class LoupeCameraFrames {
    let url: URL
    init?() {
        guard let path = ProcessInfo.processInfo.environment["LOUPE_CAMERA_FILE"] else { return nil }
        url = URL(fileURLWithPath: path, relativeTo: URL(fileURLWithPath: NSHomeDirectory(), isDirectory: true))
    }
    /// The current image, or nil when it is cleared: treat as a covered lens.
    func image() -> CGImage? {
        guard let src = CGImageSourceCreateWithURL(url as CFURL, nil) else { return nil }
        return CGImageSourceCreateImageAtIndex(src, 0, nil)
    }
}
#endif
```

This is a sketch and has not been exercised in an app.

## Borrow and return

Use a borrow to get a free simulator or AVD, boot it and release it
after a task. Send both `X-Loupe-Agent` and `X-Loupe-Session` on every call.
The session owns the borrow. Each call that reaches the owner renews the
session's ready devices for ten minutes.

```http
POST /api/borrow?wait=10m

{"match":{"platform":"ios","os":"27.1","device":"iPhone 17 Pro"}}
```

Choose one selector.

- `target` names one local `sim:<udid>` or `avd:<name>`.
- `match` requires `platform` (`ios` or `android`). Optionally give the iOS
  version and model, or the Android API level and AVD device id. Running
  devices come first. A claim, hands-off mark or human hold excludes a device.
- `create` requires `platform`, `os` and `device`. Use a compatible pair of
  ids from `GET /api/devices/options`. iOS also accepts the version and
  model name. The device is disposable.

To use a [paired server](remote-targets.md#borrowing), add
`"server":"mini"` to the body. Omit it to borrow on this Mac. A named
target may include the matching prefix, as in `mini/sim:<udid>`.
The owner handles the queue and cleanup. Use the returned ids unchanged,
including the prefix, for example `GET /api/borrow?id=mini/bor_…&wait=25s`
and `POST /api/return` with `{"target":"mini/sim:…"}`. To list this
session's jobs on that server, use `GET /api/borrow?server=mini`.

An optional `link` is the claim's HTTPS link. **Only supply `snapshot` if
you want to replace the current state.** Loupe loads it before handover
and never takes a backup snapshot.

The response is 202, for example
`{"id":"bor_…","state":"queued","target":"","disposable":false,"position":1}`.
The wait for an existing device defaults to zero and can be up to one
hour. Four disposable devices can be in use on a Mac. The fifth queues.
A job waiting for the create slot stays in `creating`. Boot can take up to
15 minutes.

Poll `GET /api/borrow?id=bor_…&wait=25s` for a change. Omit `id` for the
session's list. Each poll waits at most 25 seconds. After `queued`, a job
can pass through `creating`, `booting` and `restoring`. Wait for `ready`
before using `target`. `slim` reports the server's boot setting.
`failed` and `expired` include `code` and `error`.

`POST /api/return` takes `{"id":"bor_…"}` or `{"target":"sim:…"}`.
Loupe stops this session's recording and keeps the file, restores
claim-scoped settings and releases the device. A device already running
stays up. One the borrow booted shuts down. A disposable is deleted
unless its identity or name changed. A successful return reports
`state: "returned"`, `kept` and any settings `notRestored`. A 502
`cleanupPending` leaves the job in `returning`. Loupe retries once a
minute and reports a warning after ten failed attempts. A claim lapse
also triggers cleanup.

## Device lifecycle

These routes take an `avd:`, `sim:` or `apksim:` target that is available and not
`creating`. An `apksim:` simulator has no saved state, so `save=1` and reset
are 422 on it, and a shutdown is accepted while it boots. Anything else (a `device`, `iosDevice`, `revyl`, `synthetic`,
`sim-new:` or bare `emulator-NNNN` row, or an unknown id) is 422 `notSupported` with the
reason. They are arbitrated like `launch`, so `humanHeld`, `claimedBy` and
`handsOff` apply.

| Route | Effect | Answer |
|---|---|---|
| `POST /api/devices/boot?target=[&wait=]` | Boots without opening a stream. A running target answers 200 at once. `wait` is how long to hold the request: a duration (`90s`, `10m`) or seconds, default 4 minutes, at most 15 minutes. `wait=0` starts the boot in the background and answers at once. A simulator whose earlier boot outran its `wait` is not running yet, though simctl may list it `Booted`: the boot waits for it again. On a simulator the 504 names the simctl state and the time waited. | 200 `TargetInfo` once up; 202 `BootStatus` for `wait=0`; 504 when `wait` ran out first |
| `GET /api/devices/boot?target=avd:<name>` or `sim:<udid>` | How a boot is going, without waking or arbitrating anything. It is for watching: on a simulator, start driving on the 200 from `POST`, not on `up` here, because loupe's own setup after a boot (the input helper, the Device Hub check) runs inside `POST`. | 200 `BootStatus` |
| `POST /api/devices/shutdown?target=[&save=1]` | Stops the target. Refused if it is already `bootsOnOpen`, unless an emulator process for the AVD is still booting; a simulator is refused until the listing reads it `Booted`, which can come before its boot has finished, so `POST /api/devices/boot` again and wait for its 200 first; stopping a boot that never came up saves no snapshot. `save=1` (an AVD only) first saves its state over `loupe-warm`, even with `emulatorKeepState` off, so every later boot starts from it, and the listing then carries `startSavedAt`. With `save=1`, a stream that has not let go is 409 `busy`, a failed save is 502 and the AVD stays up, and a simulator or an AVD still booting is 422 `notSupported`. | 200 `TargetInfo` |
| `DELETE /api/devices?target=` | Stops it if running, then deletes it. | 204 |
| `POST /api/devices/reset?target=avd:<name>` | Stops the AVD without saving, discards `loupe-warm` and any saved start state, and wipes its data on the next boot. Works on a stopped AVD. A simulator is 422 `notSupported`. | 200 `TargetInfo` |

Other errors:

| Status | `code` | Meaning |
|---|---|---|
| 409 | `busy` | A shutdown or delete of that target is already running, through this or another loupe server on the Mac, or a claim on the target was made and released again while this one began. Try again. |
| 409 | `recording` | A recording is in progress (response has its `id`). It is never ended as a side effect. |
| 400 | | `wait` is not a duration or is out of range. |
| 502 | | The boot, stop or delete failed. |
| 504 | | The boot outran `wait`; the emulator is still tracked (see below). |

`BootStatus` has `target` (the id asked about), `state` (`up`, `booting`,
`stopped`), and `elapsedMs`. For an AVD it also has `avd`, `processAlive` and
`pid` (an emulator process for that AVD, whoever started it), `serial`,
`adbState` (adb's word, such as `offline`; `absent` when adb answered without
listing the serial; left out when adb did not answer), `unreadyForSec` (how
long this process has been alive with adb listing it as not ready, present
once that passes 2 minutes and only while adb still lists it so), `bootCompleted`
(`sys.boot_completed`, read only while adb says `device` and the VM is not
paused) and `logPath`, the file the emulator's stdout and stderr go to
(`~/Library/Caches/loupe/emulator-<name>.log`). For a simulator it has
`simState` (simctl's word: `Shutdown`, `Booting`, `Booted`, `Shutting Down`),
`processAlive` (simctl says `Booting` or `Booted`), `bootCompleted` (`state`
is `up`) and `paused` (frozen; see below); it has no `avd`, `pid`, `serial`, `adbState` or `logPath`. A
simulator is `up` once simctl lists it `Booted` and `simctl bootstatus`
returns within 1s, `booting` while it is `Booting`, `Booted` without that, or a
boot loupe started is in flight, and `stopped` otherwise. A frozen simulator
reads `up` with `paused: true`, without running `bootstatus` or thawing it. `elapsedMs` counts
from the boot loupe started, while it is `booting`. A target that is neither
an AVD nor a simulator answers 422 `notSupported`.

An attached AVD is `up` while its process is alive and adb lists its serial as
`device`. It also reads `up` while loupe has the VM paused, and when adb gives
no listing at all, since the attachment is then all there is to go on. Once
adb lists the serial as `offline`, or answers without listing it, the state is
`booting` even though the target is still attached.

If the emulator exits while `POST /api/devices/boot` is waiting for it to
boot, loupe checks for a QEMU process still running that AVD. If none
remains, the request returns 502 without waiting for `wait` to expire.
The error includes the emulator log path and its last lines when available.

A boot that runs past `wait` (or past the emulator's own 3-minute budget when
no `wait` bounds it) does not kill the emulator. loupe keeps tracking the
process: the 504 or 502 error names its pid, the log path and the log's last
lines, a later `boot` waits on the same process, and `POST
/api/devices/shutdown` stops it. A boot that leaves adb showing `offline` with
the process alive is a hung emulator, not a slow one; read `logPath`, then shut
it down. `wait` bounds only the HTTP call. After a server restart the emulator is found
by name, as for any AVD loupe did not start.

A boot holds its caller's claim on the target until the boot ends, `wait=0`'s
background boot included, so a `wait` longer than the 10-minute lease does not
lose the device to another agent. `idleMs` reads 0 while it holds, and the
lease starts again when the boot returns. Other loupe servers on the Mac see
the hold as lasting at most 15 minutes, the longest `wait`, so a server stopped
mid-boot keeps the device from other agents no longer than that. A boot from
an agent with no claim holds nothing. When the hold cannot be saved because
another server keeps the claims lock (see Claims), the boot answers 503
`claimLockBusy` before it starts anything.

Viewers get `MsgEnded` before the session closes. An AVD booted this way is
paused and shut down by the idle clock like any other. With
`emulatorKeepState` on, shutdown saves the AVD's state first. A boot lifts the
reopen guard that a shutdown set, as `start=1` does.

### apksim limitations

An `apksim:` row in `GET /api/targets` carries `profile`, the device profile
it was created with, and `limitations`, fixed codes an agent can read before
it claims one. Both are omitted on every other kind.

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

A call an apksim simulator cannot make answers 501: long press, pinch,
rotate, terminate, open URL, clipboard, a key with modifiers, and uninstall.

A launch runs `am start -n <package>/<activity>`, so the result names the
component and carries no pid. With no `activity`, Loupe takes the app's MAIN
LAUNCHER activity, else its first MAIN one, from the simulator's
`packages.json`: 404 `notInstalled` when the package is not listed, 422
`noLaunchActivity` when it has no MAIN activity. It goes through adb while the
simulator's engine is not running, and over the engine's control connection
once it is. It answers 501, with the reason in `error`, when making it could
start a second engine for the simulator;
[targets.md](targets.md#calls-that-differ-on-apksim) lists the cases.

`GET /api/logcat` on an apksim simulator is a dump of the engine's log buffer:
the last 500 lines by default, at most 20000 with `lines`. `since`, `tag` and
`text` apply on the host. `follow`, `pid`, `package`, `foreground` and
`format=ndjson` answer 422 `notSupported`, not 501.

`wm size` and `wm density` report 1080 × 2400 at 420 dpi on all six profiles
(Android CLI `1.1.17205650`). The app-visible window, the screenshots and
`densityDpi` matched each profile's size and density in
[targets.md](targets.md#apksim-simulators) for all six, measured through
Loupe `a9666ac7`; read a simulator's size from a screenshot or the app
instead of `wm`. [Setting up apksim](targets.md#setting-up-apksim) covers the
opt-in, the engine pack download and the video helpers.

### `glos:` targets (aglose apksim)

A `glos:<name>` row is aglose's apksim, not Google's, and shares only the
kind `apksim` with the rows above. An agent tells them apart by the id prefix.
It appears only while the `apksimGlos` setting is on; see
[targets.md](targets.md#apksim-aglose-apps) for turning it on and adding an APK.

Its `limitations` are `singleApp`, `noInstall`, `noUninstall`, `noLogcat`,
`singleTouch` and `noLiveResize`. Read them from `GET /api/targets` before
claiming. Claim, boot (`POST /api/devices/boot`, or the first open) and
shut down work as for any target; there is no delete.

These work, with the same bodies as everywhere else: `/api/ui`,
`/api/screenshot`, `/api/record` and the viewer stream, and `/api/input` with
`tap` (by `match` or coordinates), `swipe`, `scroll`, `longPress`, `pinch`,
`text`, `key` (a numeric keycode, with modifiers), `button` (`home`, `back`,
`recents`), `rotate` and `openURL`. `rotate` takes `to` 0, 1 or 3; 2 answers
502, and only `/api/input` offers it, not the CLI or MCP tools.

The CLI commands that wrap those routes (`targets`, `boot`, `ui`, `tap`,
`type`, `key`, `button`, `screenshot`, `open`, `release`, `shutdown`) were run
against a `glos:` row; the MCP tools are the same code. `install`, `uninstall` and `logcat`
answer 501, and so does `/api/apps`; the preview routes are for Google's
`apksim:` simulators. To change the app, replace the APK in `apksim-apps/` and
shut the row down so the next open launches the new file. A refused action
comes back as a 502 with apksim's own sentence in `error`, for example
`apksim: open: no activity in dev.apksim.composeapp handles https://...`.

## Previews on apksim

A preview puts a new build on an apksim simulator and answers once Loupe has
seen the app drawn and answering in a fresh engine. Only `apksim:` targets
take the three routes; any other target answers 501 `previewUnsupported`.

| Route | Effect | Answer |
|---|---|---|
| `POST /api/preview/start?target=` | Call it when the build starts. Boots a stopped simulator in the background, as `boot` with `wait=0` does, and issues the target's newest ticket. | 200 `{"ticket","start","prewarm"}` |
| `POST /api/preview?target=&ticket=` | Call it after the build succeeded, with the APKs as the body `/api/install` takes. | 200 `PreviewReady`; `PreviewFailed` with the failing stage's status |
| `GET /api/preview?target=` | The target's preview state. Claims nothing. | 200 `PreviewStatus` |

`prewarm` is `running` when the simulator is already up, `booting` when the
call started a boot, and `skipped` while another preview is preparing. A
target being shut down or deleted answers 409 `busy`. Both POSTs are
arbitrated like `launch`, so `humanHeld`, `claimedBy` and `handsOff` answer
409 before anything changes. Over HTTP neither POST takes a claim; claim the
target first. The `preview_start` and `preview` MCP tools claim it for you.

Loupe never runs or fetches a build. The caller knows when its build
succeeded and posts the APKs then:

```sh
ticket=$(loupe preview-start apksim:demo) &&
./gradlew :app:assembleDebug &&
loupe preview apksim:demo app/build/outputs/apk/debug/app-debug.apk --ticket "$ticket"
```

### Tickets

Each target numbers its start calls, and only the newest ticket may change
the simulator. A start call cancels every older preview still in flight, even
if its own build later fails. A POST whose ticket was overtaken answers 409
`superseded`, before its body is read when it can, however many starts ago it
was issued: the ticket carries its start number, signed. An overtaken preview that
had already stopped the old build leaves the record `failed` with code
`superseded`, and the simulator has no verified build until a newer POST
reaches `ready`. A `ready` build stays `ready` under a newer ticket until that
ticket's POST begins its restart.

A ticket stands for a build's start only if it is taken before the build
begins. A caller that builds first and takes a ticket afterwards outranks
builds that started later. Nothing enforces the order.

Without `ticket` the POST answers 400 `ticketRequired`. A ticket from another
target, from before a server restart or never issued answers 409
`ticketUnknown`; take a new one.

### `POST /api/preview`

The body is what `/api/install` takes: one APK, or a multipart base and its
splits. An `.aab` answers 400. `allowTest=1` and `downgrade=1` work as they
do there. The package is read from every part with aapt2, and all parts must
name the same one; `package=` must match it. Only without aapt2 does
`package=` stand in for the read.

| Param | Effect |
|---|---|
| `ticket=` | Required: the ticket from the start call. |
| `expect=` | 1 to 256 bytes of text the view tree must hold before the build counts as ready. Anything else is 400 `expectInvalid`. |
| `readyMs=` | How long the app gets to become ready after launch. Default 10000, at most 120000. |

A POST stages the upload and reads its SHA-256 and package. When the
target's `ready` build has the same hash on the same run of the simulator and
one full sample still passes, it answers `reused: true` and touches nothing.
Otherwise it stops the old engine, boots a fresh one, installs, launches and
samples until the build is ready. Viewers' sessions end with reason
`preview`; see [targets.md](targets.md#previews).

Before every step that changes the simulator, and again before it writes
`ready`, the run checks that its ticket is still the newest, that the caller
may still act, and that nobody else stopped or restarted the simulator. A
failed check ends the run there. A run never reports `ready` after a failure
at any step.

`PreviewReady` has `state: "ready"`, `readiness` (`auto`, or `text` when
this call sent `expect`), `sha256`, `package`, `start`, `reused`, `restarted`,
`samples` and `tookMs` per stage. `PreviewFailed` has `state: "failed"`, the
`stage` it stopped at (`ticket`, `stage`, `reuse`, `stop`, `boot`, `install`,
`launch`, `ready`), `code`, `error`, `start` and `latestStart`, and at stage
`ready` the `signals` of the last sample.

`restarted` is true when this run's engine replaces an earlier one: an engine
the run stopped, or the engine the last record named that has since exited.
After Back exits the app, its engine exits with it, `GET` answers
`unconfirmed`, and a POST of the same hash boots a fresh engine and answers
`restarted: true, reused: false`. It is false when no engine ran before, such
as the first build on a simulator the start call booted, and after a failed
run, whose record names no engine.

| Status | `code` | Meaning |
|---|---|---|
| 409 | `claimedBy`, `handsOff`, `humanHeld` | The target is held, as on the other driving routes. The engine is left alone. A share guest gets 403 instead. |
| 409 | `superseded` | A newer start call was made. |
| 409 | `shutdown` | Someone else stopped, restarted or deleted the simulator mid-run. |
| 409 | `canceled` | The request was canceled. |
| 409 | `stale` | An install or launch through `/api/install` or `/api/input` ran on the target during the run, from the engine stop on, or was still running when the run reached it. |
| 400, 413, 422 | empty | At stage `stage`: the body is no APK set (an `.aab` included), is over the size limit, or names no readable package. A truncated APK answers 422. |
| 422 | the package manager's | The install was refused, as on `/api/install`. |
| 502 | empty, or the launch's | Reading the process table, stopping the old engine, booting, installing or launching failed. |
| 502 | `engineExited` | The engine went away while the simulator stayed up. |
| 502 | `crashed` | `AndroidRuntime` logged a `FATAL EXCEPTION`. |
| 504 | `notReady` | The deadline passed without the rule holding. |
| 504 | `expectMissing` | The rest of the rule held for the last 250 ms, but not the expected text. |

A crash does not always answer `crashed`. In the verify run, a build that
threw in its launch activity's `onCreate` ended as 504 `notReady` after
11.8 s, and a build that blocked its main thread before it drew anything
answered 502 `engineExited` after 5.8 s.

### How readiness is decided

Loupe samples every 25 ms. A sample passes when all of these hold:

1. The engine accepts commands, and exactly one engine process is running, the
   same one since the first sample.
2. `windows` and `dump-views` both answer.
3. A window of the installed package is shown and has finished at least one
   draw (`drawsFinished` above 0). Only a window whose activity belongs to the
   package counts.
4. The view tree holds at least one shown node.
5. With `expect`, the tree's text, description or value holds it.

Samples that pass for 250 ms with none failing in between make the build
`ready`, if that is by the deadline. The 250 ms count from when the first
passing sample's reads completed, so a slow read is not part of the hold. The log buffer is read for a fatal line about once a second until the
first pass, even while the engine or tree reads fail, and again as the hold
completes. The build is `ready` only once that last read succeeds; while it
fails, the hold goes on to the next sample. Loupe sends the app no input and
adds nothing to the APK.

`ready` with `readiness: "auto"` says the new build's own window drew in an
engine that has run only that app, and the engine kept answering for 250 ms.
It does not prove:

- **Which screen.** An app that draws its own loading, sign-in or error
  screen is `ready` on it. In the verify run, an app that answers on its
  loading screen was `ready` 252 ms in, still on that screen. A caller that
  needs a given screen sends `expect` with text that is on that screen and
  nowhere earlier.
- **That the main thread is free.** Whether `windows` or `dump-views` wait on
  the app's main thread is not known. If they do not, a build that draws once
  and then blocks passes. In the verify run, a build that blocked its main
  thread after its first draw was `ready` in 268 ms, was then killed
  by an ANR, and `GET` answered `unconfirmed`.
- **A crash the engine hides.** A crash that leaves the engine up with its
  last window and no fatal line passes.

### `GET /api/preview`

`state` is `none`, `preparing`, `ready`, `failed`, `stale` or `unconfirmed`,
with `sha256`, `package`, `readiness`, `start`, `latestStart` and `seq`. The
record's `readiness` stays `text` across a reuse without `expect`. A
failed record keeps its `stage`, `code` and `error`. `sha256=` adds `match`.
`HEAD` is the same read with no body; only `POST` prepares.

A `ready` record is checked live on each call: one tree read and a test that
the engine pid is alive, not a full sample. A dead pid or an empty tree reads
`unconfirmed`, and `expect=` must also be in that tree. So does a tree read
that overlapped an install or launch through another route. The record itself
is not changed by what the check finds.

A record goes `stale` when the simulator stops (`staleBy: "shutdown"`, idle
stops included), when `/api/install` installs on it outside a preview
(`"install"`), or when a different package is launched (`"launch"`). An app
installed straight to the simulator's adb serial, from Gradle's install task
or Android Studio, is not seen: the record says `ready` for the old hash until
the next stop. Records live in memory, so a server restart reads `none`, even
while the engine still runs the prepared build.

`seq` counts changes to the target's record and tickets. With `seq=<n>` and
`wait=` (at most 30s), the call holds until `seq` moves past `n`.

## Revyl cloud devices

Starts and stops Revyl devices on the user's own account through the `revyl`
CLI. How they behave as targets is in [targets.md](targets.md#revyl-cloud-devices).
Not yet run against a live account. Without `SetRevylDevices` every route
answers 404; with no CLI found, the routes that run it answer 503, except
`/api/revyl/billing`, which answers 409.

| Route | Effect | Answer |
|---|---|---|
| `GET /api/revyl[?sync=1]` | The devices loupe started or adopted. `sync=1` first reads the account's sessions with `revyl device list`. | 200 `{"devices":[RevylDevice]}` |
| `POST /api/revyl {"platform","model","osVersion"}` | Starts a device in the background. `platform` is `android` or `ios`; `model` and `osVersion` are optional names from `/api/revyl/targets`. | 202 `{"key"}`; 409 while another starts or at the `LOUPE_CLOUD_MAX_SESSIONS` cap; 400 for a bad body |
| `DELETE /api/revyl?key=` or `?target=revyl:<id>` | Runs `revyl device stop`; the device shows as `stopping` until it answers, then its target and sessions end. A failed row is forgotten. A device whose stop keeps failing can be dropped with `DELETE /api/cloud/revyl/sessions?key=…&force=1`. | 200 `{"devices":[…]}`; 409 while it is still starting or a stop is already running; 404 unknown (until loupe has read the account once, it runs `revyl device list` first, and answers 502 if that fails, or 409 while a start runs); 502 when Revyl did not confirm, leaving it `stopping` with `stopError`; loupe retries the stop (5 s, doubling up to 5 min) and a second `DELETE` retries at once |
| `GET /api/revyl/targets` | Models and OS versions per platform, from `revyl device targets`. | 200 `{"platforms":{"android":[{"model","runtime"}]}}` |
| `GET /api/revyl/billing[?fresh=1]` | The plan, the free minutes left and the price of a minute, from `revyl billing status --json`. One read answers for 30 s; `fresh=1` reads again, and a device starting or stopping, or a sign-in or sign-out through loupe, drops it. Nothing goes to the trace. | 200 `RevylBillingResponse`; 409 `{"error"}` with no CLI or signed out; 501 `{"error":"unsupported"}` from a CLI without `billing status`; 502 `{"error"}` when it fails |
| `GET /api/revyl/account` | Whether the CLI is installed and signed in, and how. | 200 `RevylAccountResponse` |
| `POST /api/revyl/account` | Runs `revyl auth login` and answers once it prints the approval URL and code (at most 15 s). Open `loginURL`, check `loginCode`, then poll `GET` until `signedIn`. The login waits up to 15 minutes. | 202 with `signingIn`, `loginURL`, `loginCode`, or `loginError` when the CLI exited first; 200 when already signed in; 502 when it could not run |
| `DELETE /api/revyl/account` | Cancels a login, then runs `revyl auth logout`. | 200; 409 while a device loupe started is running or starting |
| `POST /api/revyl/cli` | Runs Revyl's install script (`https://revyl.com/install.sh`) into `~/.revyl/bin` when no CLI is found or the one found is older than `minCLIVersion`, then checks the version it left. Does nothing when the CLI is current. | 202 `RevylAccountResponse` with `cliInstalling`; 501 when the server cannot install |

`RevylDevice` has `key`, `sessionId` and `target` once started, `platform`,
`model`, `osVersion`, `state` (`starting`, `active`, `stopping`, `failed`),
`error`, `stopError` (why the last stop failed; still billing and retried),
`adopted` (found on the account; left running at exit), `startedAt` and
`idleTimeoutSec`. `RevylAccountResponse` has `cliInstalled`, `canInstallCLI`,
`cliInstalling`, `cliInstallError`, `cliVersion`, `cliTooOld`,
`minCLIVersion`, `cliUpgrade`, `signedIn`, `email`, `org`, `authMethod`,
`signingIn`, `loginURL`, `loginCode` and `loginError`. Neither carries the API
key or the session's WHEP URL.

`minCLIVersion` is the oldest CLI loupe drives, 0.2.94. `cliVersion` is what
`revyl version` printed. `cliTooOld` is true when it is older, and then
`cliUpgrade` says how to upgrade: `POST /api/revyl/cli` when this server can
install, or the install script's command line.

`RevylBillingResponse` has `plan` (such as `free`), `planName`, `periodEnd`
(RFC 3339, when the free minutes reset), `freeMinutes`
(`{"android":{"left","total"},"ios":{…}}`; `left` is 0 once they are used up),
`usdPerMinute` (`{"android","ios"}`, the Android emulator and iOS simulator
rates) and `billingURL`. Any of them can be absent, so check for
`freeMinutes` itself rather than `plan`. It carries nothing about the card,
payments, prepaid balance, spending or the organization.

```json
{"plan":"free","planName":"Free","periodEnd":"2026-12-18T21:29:52Z",
 "freeMinutes":{"android":{"left":1191,"total":1200},"ios":{"left":1191,"total":1200}},
 "usdPerMinute":{"android":0.075,"ios":0.075},
 "billingURL":"https://app.revyl.ai/settings/billing"}
```

A Revyl target takes `/api/input` and `/api/sequence` while it has an open
session, and answers 409 without one. `tap`, `swipe` (without its `ms`),
`text` after a tap, `key` 3, 4, 66 and 67, `button` `home` and `back`, `move`
and `wait` with `ms` work; `back` only on Android. Other keycodes, the
`recents` and `lock` buttons and the other actions answer 501. `/api/ui`
reads `revyl device hierarchy`, and `match` and `expect` resolve against it;
its bounds are stream pixels while the session is open, the space `tap` takes.
`/api/screenshot` reads `revyl device screenshot` and answers PNG. See
[targets.md](targets.md#agent-input).

## Cloud device providers

Unified routes covering every cloud device provider registered on this server
(see `GET /api/cloud/providers`). Active cloud targets carry `"transport": "cloud"` and a `cloud`
object (`provider`, `key`, `sessionId`, `expiresAt`, `canExtend`, `viewerUrl`,
`scope`) on `GET /api/targets`. Custom cloud targets report `"kind": "cloud"`
(Revyl keeps `"kind": "revyl"` for backwards compatibility), while ADB-tunneled
providers keep their underlying Android `"device"` or `"emulator"` kind.

Experimental providers are off by default. To enable one built into your
server, start loupe with `-experimental-cloud=<provider>` or set
`LOUPE_EXPERIMENTAL_CLOUD`. Both take comma-separated IDs or `all`. Enabled
experiments report `"experimental": true` in `GET /api/cloud/providers`.

`loupe cloud probe <provider>` checks registration, account status and the
catalog, then prints a redacted Markdown report. Use `--scope` for a project
or lab. **Adding `--live` can incur charges.** It starts the first available
device matching `--platform` and `--device` (ID or model), checks the target,
screenshot, UI and Home button, then requests release. `--timeout` defaults
to 5 minutes. Even after Ctrl-C or a timeout, the probe spends up to 6 more
minutes trying to release the session. Some providers refuse release until
startup finishes. If the probe can't confirm release, check the provider
console and stop any running session.

| Route | Effect | Answer |
|---|---|---|
| `GET /api/cloud/providers` | Registered providers and their capabilities (`kind`, `platforms`, `authModes`, `canInstallCLI`, `supportsExtend`, `supportsBilling`, `supportsAdopt`, `scopeLabel`, `regions`). | 200 `{"providers":[ProviderMeta]}` |
| `GET /api/cloud/{provider}/sessions[?sync=1]` | Sessions started or adopted by loupe. `sync=1` refreshes from the provider when supported. | 200 `{"sessions":[Session]}` |
| `POST /api/cloud/{provider}/sessions` | Starts or reserves a cloud device asynchronously (`platform`, `model`, `osVersion`, `deviceId`, `api`, `scope`). | 202 `{"key"}`; 400 when the provider rejects the request before starting; 409 while busy, at the session cap, while credentials are being changed, when not signed in, or when the provider's state file was unreadable; 503 if the CLI is missing or the provider cannot be reached |
| `DELETE /api/cloud/{provider}/sessions?key=\|target=[&force=1]` | Stops or releases a session and removes its target. `force=1` (or `force=true`; any other value, `0` included, is an ordinary stop) is for a session stuck in `stopping` because its release keeps failing (a rotated key, say): it makes one more release attempt and, if that fails too, drops the record and its target anyway and returns a `warning` that the remote session may still be running and billed. Revyl and the providers run by the generic ADB-tunnel manager support it, as do the others listed under [Providers](#providers); Firebase does not. A `DELETE`, forced or not, is detached from the request and runs up to 60 s to the provider's answer even if the client disconnects. | 200 `{"sessions":[…],"warning"?}`; 404 unknown; 400 with no `key` or `target`; 409 while starting or while a stop or release is in flight (with `force`: not `stopping`, or a release already in flight); 501 with `force` on a provider that cannot drop one (Firebase); 502 upstream failure |
| `POST /api/cloud/{provider}/sessions/extend` | Extends a timed reservation (`key`, `minutes`). | 200 `{"sessions":[…]}`; 501 if unsupported |
| `GET /api/cloud/{provider}/catalog[?scope=]` | Available device models and OS versions. | 200 `{"platforms":{…},"models":[…]}` |
| `GET /api/cloud/{provider}/account` | CLI and authentication status. Secrets never appear here. | 200 `AccountStatus` |
| `POST /api/cloud/{provider}/account` | Signs in (browser/device-code flow or API credentials saved to `cloud-credentials.json` with mode `0600`; env vars take precedence). | 200 or 202 `AccountStatus`; 409 while a loupe-owned session is starting or active; 501 if unsupported |
| `DELETE /api/cloud/{provider}/account` | Signs out and removes stored credentials. | 200 `AccountStatus`; 409 while a loupe-owned session is starting, active or still releasing |
| `POST /api/cloud/{provider}/cli` | Installs or upgrades the provider CLI when supported. | 202 `AccountStatus`; 501 if unsupported |
| `GET /api/cloud/{provider}/billing[?fresh=1]` | Plan, free minutes, and per-minute rates when supported. | 200 `BillingStatus`; 501 if unsupported |

Each provider, Firebase and Revyl included, holds at most
`LOUPE_CLOUD_MAX_SESSIONS` (default 3) sessions that are starting, active or
still releasing, unless it sets a limit of its own (see
[Providers](#providers)); a start past that is 409 and says how many are held. Revyl
sessions adopted from the account do not count. An ADB-tunneled provider
whose driver checks prerequisites up front (sign-in, the request, the
provider's API) does so before answering, so those failures come back as the
status above instead of a 202 followed by a `failed` row.

A session whose release or stop failed stays `stopping` (Firebase's own
`/api/remote` rows call it `releasing`) and keeps counting toward the cap,
since it may still bill. loupe retries it, waiting 5 s after the first
failure and doubling up to 5 min, and a plain `DELETE` on it between attempts
retries at once. What that does to the account and what an operator can do
depends on the provider:

- **Sign-out is refused** (409) while a session is pending release, because a
  release runs as the signed-in account and signing out first would leave the
  device running. The same 409 covers a session that is starting or active.
  Firebase and Revyl count only sessions loupe started (Revyl ignores adopted
  ones); the ADB-tunnel manager counts every session it holds.
- **A new key** can be saved with `POST …/account` while a release is pending,
  so the retry can succeed. Only the ADB-tunnel manager's API-key providers
  save a key; there a sign-in is refused (409) just while a session is starting
  or active. Firebase and Revyl sign in through the browser, so there is no key
  to replace. Firebase allows a sign-in at any time; Revyl's does nothing while
  signed in.
- **`DELETE …/sessions?key=…&force=1`** gives up on the session: one more
  release attempt, then the record and target are dropped even if it fails,
  with a `warning`. The slot is free at once. Revyl and the ADB-tunnel
  manager have it. A Revyl session the account still lists comes back as an
  adopted row, which does not count toward the cap. Revyl's last release
  attempt is detached from the request and bounded at 45 s, so a client that
  disconnects does not cut it short. Firebase has none (501):
  its releasing row is kept in the state file, retried until Google confirms
  it and again at the next start, and signing out stays refused until then.

An ADB-tunneled provider run by the generic manager (not Firebase or Revyl)
also holds new starts at 409 while a sign-in or sign-out runs, lists only the
newest 20 failed sessions, and, if its state file cannot be read, moves it
aside as `<file>.corrupt` and refuses new starts until loupe restarts. If a
tunnel reconnect is under way when its session is stopped or the server
exits, the reconnect is cancelled and any replacement session it reserved is
released.

### Providers

What differs per provider. Provider authors: see [cloud.md](cloud.md).

- [Sauce Labs Real Device Cloud](cloud.md#providers) is experimental and
  disabled by default. It holds one session at a time, whatever
  `LOUPE_CLOUD_MAX_SESSIONS` says. The 409 gives the limit without naming the
  variable.
- **AWS Device Farm**: `devicefarm-connect` stops the local adb server and
  runs its own bridge on 127.0.0.1:5037. While a provider has registered such
  a bridge as active, loupe's adb recovery skips its server restart and traces
  `{"kind":"adb","action":"restart-skipped"}`. Without a registration it
  still skips the restart when `lsof` shows the port held by a process not
  named adb.
- [BrowserStack Custom Device Lab](cloud.md#browserstack-custom-device-lab)
  is experimental and disabled by default. It requires dedicated or private devices.
  The public App Automate and Live device clouds are not reachable.
- **Limrun** and **Argent** are drafts. Argent devices have no live video, so
  their viewer does not open; Limrun's iOS simulators do not handle rotation
  fully. Both save an API key with `POST …/account`: a new key is accepted
  while a session is stopping, so its retried release can use it, and refused
  (409) while one is starting or active. Sign-out is refused while one is
  starting, active or stopping. Limrun also accepts `lim login` in place of a
  key. Both support `force=1`; the `warning` names the Limrun instance or
  Argent lease that may still be billing.

With `-no-auth`, `/api/cloud/*` answers 403 to a request whose `Origin` is
present and is not this server, and 415 to a `POST` or `DELETE` whose
`Content-Type` is not `application/json`, a bodiless `DELETE` included. With
a token these routes behave as every other route.

## Logs and crashes

### `GET /api/logcat?target=<id>`

Returns the device log as plain text.

| Param | Effect |
|---|---|
| `lines` | Last N lines. Default 500. |
| `since` | Everything since a duration back from now (`5m`) or an RFC 3339 time, trimmed to its newest `lines`. |
| `pid`, `package`, `foreground=1` | At most one of these narrows the log to a process. `foreground` uses the foreground app. |
| `tag` | Only entries with this tag. Exact, ignoring case. See the table below for what a tag is on each target. |
| `text` | Only entries whose message holds this text on any of its lines, ignoring case. The header (time, pid, tag) is not searched. |
| `follow=1` | Keeps the response open and flushes each read. |
| `format=ndjson` | iOS simulators only. One JSON object per entry (`application/x-ndjson`). |

An apksim simulator takes only `lines`, `since`, `tag` and `text`, and answers
a dump; see [apksim limitations](#apksim-limitations).

The pid used and the package, when there is one, come back in `X-Loupe-Pid`
and `X-Loupe-Package`. A package with no process is 409. A follow fixes the pid
when it opens, so it keeps reading the old process after an app restart.

`tag` and `text` are for apps that share a process with their host. In Expo
Go, `package` narrows the log to Expo Go, and `tag=ReactNativeJS` narrows it
to the app's JavaScript. They combine with each other and with a process: an
entry has to match all of them. Each is printable text up to 256 bytes. Loupe
matches them on the Mac against what the device prints, so neither reaches
the device's shell or the unified log's predicate.

On an iOS simulator or iPhone an entry is kept or dropped whole. Its tag
comes from its first line, and a `text` found on any of its lines, such as
inside a multi-line dictionary, keeps all of them. Android prints each line
of a multi-line message with a header of its own, so each line is matched
alone there and `text` keeps only the lines that hold it: a match on the
first line of a React Native error drops its `componentStack` lines.

`lines` counts the lines kept, not the entries, so `lines=50&tag=flutter` is
the last 50 lines of `flutter` entries. A compact entry over several lines
counts each of them, and the cut can fall partway through the oldest one.

| Target | `tag` matches | Example |
|---|---|---|
| Android | The logcat tag | `ReactNativeJS`, `flutter` |
| iOS simulator | The subsystem or `subsystem:category`. An entry with no subsystem matches its sender's image, which compact prints in parentheses, or the process when the sender is the process's own binary and compact prints nothing there. | `com.facebook.react.log`, `com.facebook.react.log:javascript`, `Flutter`, `launchd_sim` |
| Physical iPhone | The sender in parentheses, or the process when the line has none | `WiFiPolicy` in `wifid(WiFiPolicy)[56]` |

In compact, a message from the process's own binary that starts with
`[a:b]` or `(x)` reads as that tag. `format=ndjson` takes the tag from its
own fields.

A filtered dump only finds what it reads, inside the 15 second dump limit.
On Android it reads the newest 10000 lines first, or `lines` when that is
more, and widens until it has `lines` matching lines, has read the whole
buffer, or has read back past `since`, sizing each wider read to finish
inside the limit. With `since`, when a read falls short of it and the lines
back to `since` look like they fit in the next, the next read is every line
from `since` on, which logcat stops at `since` itself, and that read answers
the dump. A phone with large log buffers can take longer than
the limit to send the whole buffer: one with 16 MiB main and system buffers
took 33 s. There a match older than the widest read that fits is missed.
With `package`, `pid` or `foreground`, logcat reads only that process's
lines, and the whole buffer, or the whole `since` window, is tried first.
That try gets half the limit, so for a busy process such as `system_server`
it can leave the dump reaching less far back than the same filter without a
process. On a simulator the dump widens its window from a minute to 10
minutes to an hour until it has `lines` matching lines. On either, it stops
widening when the next read looks unable to finish inside the limit, or the
limit cuts one, and answers with what the last finished read kept, which
can be nothing. Only a first read the limit cuts is 502. A rare tag with no
`package` can take most of the limit, and a short `since` stops it sooner.

A follow with a filter starts from the last `lines` lines on Android and keeps
those that match, so it can start with fewer. On a simulator a follow starts
live either way.

A dump holds at most 32 MiB, and keeps the newest part. When that leaves
fewer lines than asked for, `X-Loupe-Log-Truncated` is `size`. A simulator
dump, filtered or not and `since` included, and an Android dump with a filter
or `since`, read back from now in the widening windows above, and when the
15 second limit stops them widening before they have `lines` lines, the
header is `time`. Either way the lines are
the newest. The MCP `logcat` tool adds a note after the log when the header
is set, and `loupe logcat` prints that note to stderr, so a piped log stays as
sent.

An unfiltered Android `since` dump is one read of the newest `lines` lines,
with those logged before `since` dropped, so a `since` far back costs no more
than a near one.

Per platform:

| Target | Source | Limits |
|---|---|---|
| Android | `logcat -v threadtime` | `format=ndjson` is 422. |
| iOS simulator | Unified log at Default and Info, with errors and faults. `package` is a bundle ID. | No Debug lines. `since` with `follow` is 422 `notSupported`. |
| Physical iPhone | The device's syslog relay, over USB or Wi-Fi | Text only. `format=ndjson`, `since`, `package` and `foreground` are 422 `notSupported`. A dump waits for the backlog to go quiet, up to 3 seconds. An unlisted phone is 502. |
| apksim simulator | The engine's log buffer, dumped over its control connection | Dump only; see [apksim limitations](#apksim-limitations). |
| Synthetic | | 501 |

A shut-down AVD answers 502 "open it in the viewer to boot it".

On a simulator, Info carries React Native's `console.log`. Debug is left out:
the store keeps almost none of it, so it would mostly add to a follow. On one
React Native dev build's pid over 20 seconds it took a follow from 1,788
entries to 4,591, every added one from Apple's frameworks. An app's Info lines leave the store sooner than its
Default lines, so a `since` hours back can miss them: a `console.log` line was
still there after 15 minutes, but one from 7 hours earlier was gone while the
app's Default lines from that minute were not.

### `GET /api/crashes?target=<id>`

Lists crash reports, newest first, on iOS simulators, physical iPhones and
Android.

| Param | Effect |
|---|---|
| `limit` | The newest N crash reports, and the newest N JS and Dart errors. Default 20. |
| `since` | Reports since then. Takes what logcat's `since` does. |

`limit` applies to the crash reports and to the JS and Dart errors each, so
a listing holds up to twice `limit` rows. An app that logs an error in a loop
cannot push a crash report out of the listing.

Each row has `id`, `kind`, `time`, `process`, `bundleID` (empty for a daemon),
`version`, `build`, `pid` and `summary` (`EXC_CRASH (SIGABRT), Abort trap: 6`).

The answer is `{"target", "crashes"}`. When the device log cannot be read
for JS and Dart errors, it is still 200 with the crash reports, and a
`warning` says the log's rows are missing and why:
`"warning": "JS and Dart errors not listed: logcat: ..."`. That covers a
logcat that fails, one that refuses an option and prints no log line, and a
simulator log read that takes over 10 s. A listing without `warning` is
whole. Any other failure is 502 `{"error"}`.

`GET /api/crashes/<id>?target=<id>` returns one report as `text/plain`. An id
that belongs to another target, or does not exist, is 404. An iOS report's id
is a UUID, an Android one's is its dropbox tag and millis
(`data_app_crash-1795524584382`), and a JS or Dart error's is its kind and
epoch micros (`jsError-1795524584382140`).

| Platform | Reports | `kind` |
|---|---|---|
| iOS simulator | Host crash reports for that simulator. Works on a shut-down simulator. JS and Dart errors from its log while it is booted. | `crash`, `jsError`, `dartError` |
| Physical iPhone | Copied off the device and cached under `~/Library/Caches/loupe/ios-crashes/<udid>`. Analytics, Jetsam and spindump files are skipped. | `crash` |
| Android | The device's dropbox: app and system crashes, native crashes and ANRs. JS and Dart errors from its log. | `crash`, `nativeCrash`, `anr`, `jsError`, `dartError` |

A report appears well after the crash, tens of seconds on a simulator.
SIGKILL leaves none. On Android, `time` is the entry's epoch time, `bundleID`
is the package, and `build` and `version` are its versionCode and versionName.
A call resumes a paused emulator. Dropbox lives under `/data`, so without
`emulatorKeepState` a boot from `loupe-warm` discards every report since it
was saved. Synthetic answers 501.

#### JS and Dart errors

A `jsError` or `dartError` row is an error the app reported in the device
log: a React Native redbox or uncaught JS error, or a Dart exception in
Flutter. In a dev build neither ends the process, so neither writes a crash
report. In a release build a fatal JS error ends the process and can log the
same line first. Its crash report is listed, and the `jsError` row is dropped
when a report with the same `pid` comes at most 5 s after it. A simulator's
report takes tens of seconds to appear, and until it does the `jsError` row
is listed on its own. loupe finds these rows in the device log when the call
is made, by what each runtime prints for one:

| `kind` | What matches |
|---|---|
| `jsError` | An error-level message that is one Error as React Native's console prints it: `[Error: message]` or `[TypeError: message]`, or, for an Error with properties of its own, `{ [Error: message] code: 'E_X' }`. Every error thrown while rendering has a `componentStack`, so it comes in that second form, and so does one with a custom `name`, whatever the name is. ReactNativeJS at `E` on Android, `com.facebook.react.log` `javascript` at Error or Fault on iOS. React Native's ExceptionsManager logs this line when it reports an uncaught Error and shows the redbox. |
| `dartError` | Flutter's `[ERROR:flutter/...] Unhandled Exception: ...`, the framework's `══╡ EXCEPTION CAUGHT BY ... ╞═` block up to its closing line, or `Another exception was thrown: ...`, which the framework prints in its place for each error after the first. |

`console.warn`, React's `Warning: ...` messages, and any other text logged at
error level are not listed. An app's own `console.error(err)` with an Error
object prints the same line as an uncaught error, and is listed the same way.

Most Dart errors in a Flutter debug build are not listed. An error the
framework catches, such as a throw in `onPressed` or in `build`, goes to the
Dart VM service as a `Flutter.Error` event, which `flutter run` and DevTools
show, and nothing reaches the device log. loupe does not read the VM service.
Only an uncaught async error, `[ERROR:flutter/...] Unhandled Exception: ...`,
is listed from a debug build. Building with
`--dart-define=flutter.inspector.structuredErrors=false` sends caught errors
to the log as the `EXCEPTION CAUGHT BY` block, which is listed. In a profile
or release build the first caught error prints as its message and stack with
no banner, which is not listed, and each later one prints
`Another exception was thrown: ...`, which is.

`summary` is at most 300 bytes: the error's first line, such as
`Error: message` or `Unhandled Exception: Bad state: message`, or for
Flutter's block its header and the error's first line,
`EXCEPTION CAUGHT BY GESTURE: Bad state: message`. `version` and `build` are empty.
`bundleID` stays after the app quits: on Android it is the package that owns
the line's uid, and on a simulator it is read from the app's `Info.plist`. On
Android, `process` is empty once that process has exited. The report is the
error's lines as the log printed them, with the Dart stack where Flutter
logged one. React Native logs no stack on this line.

The rows last only as long as the log does. Android reads the main buffer,
256 KiB on an emulator, so how far back it reaches depends on how much the
device logs, and `logcat -c` empties it. A simulator reads the last hour, or
from `since`. A read that takes over 10 s lists the crash reports with a
`warning`; pass a later `since`.

## Device settings and presets

### `GET /api/settings?target=<id>`, `PUT /api/settings?target=<id>`

`GET` answers `{"settings": [...]}`, one row per setting: `id`, `type`
(`bool`, `range`, `enum` or `point`), `value`, `supported`, `applies`, and `min`, `max`
and `step` on a `range` or `options` on an `enum`. A client should draw only
the rows it is given. `PUT {"changes": {"<id>": <value>, ...}}` applies them and
answers the same shape as `GET`, read again after the write. A bad value is
400 and nothing is applied. A write the device refuses is 409
`{"error","failed","notRestored","settings"}`: the writes already made are
rolled back, `notRestored` names any that could not be, and `settings` is read
again after. That 409 has no `code`; it is told apart from a `humanHeld`,
`claimedBy`, `handsOff` or `interrupted` 409 by having one. A target with no settings is 501.
A `posture` or `hingeAngle` write the request stopped waiting on is 504: it
runs on and may still land, nothing is rolled back, and a `GET` says where the
hinge ended. For a superseded `PUT` only the newer write sent in its place can
land; its own value never goes to the device.

- `appLanguage` is the language of the app in front, named in `package`
  (Android 13 and later). `""` puts the app back on the system language. The
  system language itself can't be changed without a reboot, so it isn't
  offered. With no app in front it reports `supported: false`.
- `location` (emulators only) is a `point`, `{"lat": 37.42, "lng": -122.08}`,
  sent as the emulator's GPS fix. Android can't read the fix back, so
  `value` is the last one loupe set, or `null` before the first.

#### Simulator text size, appearance and status bar

A booted simulator has three rows. A shut-down one has no settings and is 501.

| `id` | Type | Values |
|---|---|---|
| `contentSize` | `enum` | `extra-small`, `small`, `medium`, `large` (the default), `extra-large`, `extra-extra-large`, `extra-extra-extra-large`, then `accessibility-medium` through `accessibility-extra-extra-extra-large` (AX1 to AX5) |
| `darkMode` | `bool` | `true` for the dark appearance |
| `pinnedStatusBar` | `bool` | `true` pins the status bar to 9:41, full Wi-Fi and cellular bars and a charged battery; `false` clears it |

- `contentSize` and `darkMode` are `simctl ui <udid> content_size` and
  `appearance`. A running app gets the change live, the way it would from
  Settings, so an app that follows Dynamic Type relays out without a relaunch.
- `pinnedStatusBar` is `simctl status_bar <udid> override` and `clear`. It
  reads `true` while any override is set, including one made outside loupe.
  Pin it before screenshots you mean to compare, so the clock and battery
  don't differ between them.
- All three last only as long as the claim of the agent that set them. When
  the claim ends (a release, a lapse, or another agent claiming after one),
  each row the agent changed goes back to what it was before its first
  change. A release and a new claim answer only once that's done, so the
  next holder never starts at the last one's AX5. loupe notices a lapse on
  the next call that names a target or lists claims, and the rows go back
  then. A row someone has changed
  since the agent last set it, in the viewer or the Simulator's own
  Settings, is left as it is, and so is a change made without the claim.
  The record is held in memory: a server restart while the claim is held
  forgets it, and the rows stay as they are.

#### Posture and hinge angle

A foldable emulator (one whose `cmd device_state print-states` lists two or
more of closed, half-opened and opened) and the iPhone Duo simulator have two rows that move the same hinge:

| `id` | Type | Values |
|---|---|---|
| `posture` | `enum` | `closed`, `halfOpened`, `opened` |
| `hingeAngle` | `range` | `0` (shut) to `180` (flat), `step` 1 |

- A `hingeAngle` write must be a whole number of degrees in range. 90.5 and
  `"90"` are 400, not rounded.
- A `PUT` that sets both `posture` and `hingeAngle` is 400: whichever ran
  second would win.
- A write to one shows on a read of the other. A `posture` write moves the
  hinge to that posture's angle (emulator: closed 0, halfOpened 90, opened
  180; Duo: closed 0, halfOpened 120, opened 180).
- A Duo reads its posture from the lit panel and the last angle this server
  sent: the inner panel lit below 160 degrees is `halfOpened`. Until this
  server has sent an angle, a half-open Duo reads `opened`.
- A `hingeAngle` write does not wait for the posture to follow, so a slider can
  send one per tick. Writes to one target are coalesced: while one is going to
  the device, only the newest write queued behind it is sent. A superseded
  `PUT`, `posture` included, waits for the write sent in its place and
  answers with it: 200 once it reached the device, or that write's error.
  Its full body is read after that write, so it can show a newer angle than
  the `PUT`'s own. A client should keep its own value rather than move its
  slider to that one.
- The server keeps the newest `PUT` to arrive, not the newest sent. A client
  should keep one `PUT` in flight and send only its latest angle when that one
  returns. Parallel `PUT`s on separate connections can arrive out of order and
  leave an older angle applied.
- A hinge-only `PUT` with `Prefer: return=minimal` answers
  `{"settings": [<hingeAngle row>]}` and skips reading every setting back,
  with `Preference-Applied: return=minimal`. The row's `value` is the angle
  that went to the device: the `PUT`'s own, or, for a superseded `PUT`, the
  angle of the write sent in its place.
  `posture` is not in it; `GET` for that. Without the
  header, or with any other setting in the `PUT`, the answer is the whole
  list. A client that replaces its list with the response, as the browser
  does, should not send it. Errors answer as any `PUT`'s do.

On an emulator, `hingeAngle` is the console's `sensor set hinge-angle0`, and a
`GET` reads it back with `sensor get hinge-angle0`, one console round trip
on top of the shell read every `GET` makes. Android's device state
follows the sensor: `posture` on the next `GET` is the band the angle falls in,
though at the edge of a band it can lag about half a second. A `PUT` takes
about 130 ms, most of it the read after the write, which
`Prefer: return=minimal` skips.

On a Duo, `hingeAngle` is simcap's `hinge <deg>`. simcap has no way to read the
hinge back, so a `GET` reports the last angle this server sent. Before any
angle is sent, or when the lit panel contradicts the last one (the panel reads
`closed` at 135 or more, or `opened` at 5 or less, 4 s after the write), it
reports the posture's angle instead. `posture` is the lit panel, so it only
reads `closed` or `opened`, and which one an angle between 5 and 135 gives
depends on the path the hinge took.

### `/api/presets`

A preset is a name and a `settings` object in the shape of `changes`. Presets
belong to the server, not to a device, and are kept in `presets.json` beside
the config.

- `GET /api/presets` lists them, sorted by name.
- `PUT /api/presets` with `{"name":"Large text","settings":{"fontScale":1.3}}`
  saves one, replacing a preset with the same name.
- `DELETE /api/presets?name=<name>` removes one.
- `POST /api/presets/apply?name=<name>&target=<id>` applies one the way
  `PUT /api/settings` does. Settings the device doesn't have or can't change
  are left out and named in `skipped`, so a preset with `posture` still
  applies its other settings on a phone. If nothing is left, the answer is 409.

The MCP tool is `apply_preset`, and `presets` lists them.

## Clipboard

### `GET /api/clipboard?target=<id>`, `POST /api/clipboard?target=<id>`

`GET` answers `{"target","text"}`. `POST` with `{"text": ..., "paste": true}`
sets the clipboard, and `paste` (optional) also puts the text into whatever has
focus. Text must be UTF-8 and at most 64 KiB: just over is 413, and a body more
than 1 KiB past the cap is 400.

| Target | Needs | Failure |
|---|---|---|
| Android | An open session (viewer, recording or other holder). | 409 with none. 502 if the device does not answer in 2 seconds. |
| iOS simulator | Booted. No session needed. | 502 if shut down. |
| Physical iPhone, synthetic | | 501 |

- A peer target's call goes to its owner, and the owner's refusal comes back
  unchanged.
- A set changes that target only, even with `sharedClipboard` on
  (`docs/targets.md`, Clipboard).
- A simulator's paste is typed, because iOS asks before an app reads what
  another process set.
- Neither claims nor the human hold gate this route, so an agent can set or
  paste while a person is driving.
- The text is never traced.

The MCP tool is `clipboard`: without `text` it reads, with it it sets.

### `GET /api/clipboard/shared`, `POST /api/clipboard/shared`

The shared clipboard (`sharedClipboard`, `docs/targets.md`, Clipboard).

`GET ?after=<seq>&waitMs=<ms>` long-polls. It answers
`200 {"seq","id","text","origin","at"}` once a value with a `seq` past `after`
exists (at once if one already does), and 204 if none arrives within `waitMs`
(default 25000, at most 30000). `after` absent or 0 returns the current value.

| Field | Meaning |
|---|---|
| `seq` | Counts values on this server only. |
| `id` | `<instance>-<n>`. The value's identity across servers. |
| `origin` | `target:<id>`, `mac`, `participant` or `peer:<name>`. |
| `at` | When this server accepted the value, in its clock's Unix ms. |

`POST {"text", "id", "at"}` offers text and answers 204. `id` and `at` are
optional. The server stamps its own `at`, and every POST is stored with origin
`participant`. A value whose `id` or text matches the current one is dropped,
still with 204. Empty or non-UTF-8 text is 400, over 64 KiB is 413.

With `sharedClipboard` off, both answer 409 `code: "disabled"`, and a GET already
waiting gets that 409 too. A server without the service answers 404.

A hub bridges the shared clipboard to each of its peers; two servers that hold
each other as peers settle without looping.

## Viewers and extensions

### `GET /api/follow?mode=active|session:<id>&after=<rev>&waitMs=<ms>`

Says which one device a view that follows the agents should show. It reads
what the server already knows, so it never boots, resumes or claims a device.
A share's session is refused.

`mode=active` considers every agent. `mode=session:<id>` considers only the
claim and the boot made with that `X-Loupe-Session`.

```json
{"rev":42,"mode":"active","target":"avd:Pixel_9","reason":"claim",
 "agent":"claude","session":"abc","since":"2026-01-02T15:04:05Z",
 "state":"up","readiness":"ready","paused":false}
```

| Field | Value |
|---|---|
| `rev` | A revision to send back as `after` |
| `target` | The device's id, or `null` when nothing matches |
| `reason` | `claim`, `driven` (an agent's recent input; `active` only), `boot`, or `none` |
| `agent`, `session` | Whose claim, input or boot it is. Empty when unknown; input has no session, and a person's boot has neither |
| `since` | When that claim, run of input or boot began, or `null` |
| `state` | `up`, `booting` or `stopped`; empty with no target |
| `readiness` | `ready`; `waiting` while booting or stopped; `blocked` when hands off or unavailable; `none` with no target |
| `paused` | Always `false`. The field is for the view's own use |

A claim wins over input, and input over a boot. Within one kind the newest
wins, and a tie goes to the id that sorts first. On `blocked`, the target's row
in `GET /api/targets` has `handsOff` or a `reason`, such as an iPhone on Wi-Fi
before iOS 27, which needs a cable to stream.

The call returns as soon as `rev` differs from `after`, so one without `after`
returns at once. Otherwise it waits `waitMs`, 25000 by default and at most
30000 (a larger value is cut to that); `0` doesn't wait. A timeout is a 200
with the current answer. A missing or unknown `mode`, or an `after` or `waitMs`
that isn't a non-negative whole number, is a 400.

Keep one request open per view, and apply every response:

- `rev` belongs to one server process and starts again when it restarts, so
  compare it only for equality.
- Not every change to the answer moves `rev`, so one can show only at the next
  timeout.
- `boot` covers a boot only while this server's call or `wait=0` worker for it
  runs. A boot that outlasts `?wait=`, or one a peer's device was sent with
  `wait=0`, drops out, as does one started outside loupe. A claim on the device
  still holds it.
- On iOS 27 and later, a `simcap` too old to stream over Wi-Fi is found only
  when the stream opens, so `readiness` can say `ready` for that phone.
- For a peer's device, the `since` of `driven` is when this server first saw
  the input, not when it began.

### `GET /api/handoff?target=<id>&target=<id>`

Returns `{"url"}`: the web client's link for up to four targets, the first one
focused, on the certificate's host. The Mac app's Continue in Browser opens it,
copies it or shows it as a QR code. What the link carries depends on the caller:

| Caller | Link |
| --- | --- |
| The master token | `/?target=…&token=…`, with the token |
| A session paired with `canPair` | `/pair?target=…#code=…`, with a one-use code good until `expiresAt`, which is also in the answer. A browser that redeems it gets a session that can't pair devices and ends when the caller's is revoked. One already signed in keeps its own session and leaves the code unused |
| Any other session | `/?target=…`, with no credential. The browser has to be signed in already |
| A share's session | 403 |

Each call from a `canPair` session mints a code, so ask when the link is needed.
A page on another origin can't mint one (403).
A server with no address another device can open (no TLS certificate) answers
404, and a fifth target is 400.

### `GET /api/lan`

Returns `{"urls", "spki"}`: `https://<address>:<port>` for each private IPv4
address the server has now (10/8, 172.16/12, 192.168/16; not Tailscale's
100.64/10), and the hex SHA-256 of its certificate's SubjectPublicKeyInfo.
A native client on the same network connects to one of these URLs instead of
the tunnel host. The certificate names the tunnel host, not the address, so the
client checks the key against `spki`, which it read over a connection that
verified. `urls` is empty when the server listens on loopback only, runs
without TLS, or has no private address.

### `GET /api/version`

What this server speaks, for a client deciding whether it can use the loupe
that answers on its port, whoever installed it:

```json
{"version": "0.12.0", "protocol": 1, "minProtocol": 1,
 "capabilities": ["apksim", "borrow", "camfeed", "claims", "ext-pages", "extensions",
                  "launch-inject", "launch-ready", "managed-extensions", "overlays",
                  "scoped-disposable", "scoped-tokens", "snapshots"],
 "distribution": "app"}
```

- `version` is what `loupe version` prints: a release tag, a `git describe`
  string, or `dev` for a plain `go build`. It is for display only. Do not
  order or compare it.
- `protocol` is an integer that goes up only when an existing route changes
  in a way an old client cannot follow. `minProtocol` is the oldest client
  protocol the server still serves. A client that speaks protocol `p` proceeds
  when `minProtocol <= p <= protocol`. It is unrelated to the session wire
  protocol in [protocol.md](protocol.md).
- `capabilities` is sorted, one name per feature a client may need to switch
  on. A name arrives with its feature and is never reused. The list is the
  same for every run of one build; whether a feature is usable right now is
  the feature's own route's answer.
- `distribution` is `app` (Loupe.app), `brew` (the Homebrew service) or `dev`
  (a checkout's `loupe-supervisor.sh`), from the `LOUPE_DISTRIBUTION`
  environment variable its launcher sets. It is absent when the launcher set
  none, or a value other than those three.

A server older than this contract returns only `version`. Read it as protocol
0 with no capabilities.

### `GET /api/agents[?agent=<id>...]`

How the viewer draws an agent, for a process that draws it too, such as an
extension's pill on the device. Loupe has no list of agents: `X-Loupe-Agent` is
any name, and the viewer's cursor shows it as it is and colours it by hashing
it into a four-colour palette. This route answers with that same result, so a
caller does not keep a copy of the palette or the hash.

```json
GET /api/agents?agent=claude&agent=gemini
{"agents": [{"id": "claude", "name": "claude", "accent": "#EC4899"},
            {"id": "gemini", "name": "gemini", "accent": "#8B5CF6"}],
 "fallback": {"id": "", "name": "agent", "accent": "#FFB020"},
 "palette": ["#FFB020", "#8B5CF6", "#EC4899", "#3B82F6"]}
```

- `agents` has one entry per `?agent=`, in the order asked. With none, it lists
  the agents that hold or wait for a claim on this server now, sorted by `id`.
- `id` is the `X-Loupe-Agent` value. `name` is what the cursor's pill says: `id`,
  cut to 23 characters and an ellipsis when it is longer than 24. `accent` is the
  cursor colour as `#RRGGBB`.
- `fallback` is the entry for a caller that sent no `X-Loupe-Agent`.
- `palette` is every colour the hash can give. Two names can share one: today
  `gemini` and `agent` are both `#8B5CF6`, and so are `claude` and `cursor`
  (`#EC4899`) and `codex` and `opencode` (`#3B82F6`).
- A `?agent=` that `X-Loupe-Agent` would not accept (empty, over 64 bytes, not
  printable ASCII, or with spaces at either end) answers 400.

An extension calls it with loupe's token like any route ([extensions.md](extensions.md#calling-loupe)).

### `POST /api/feedback`, `GET /api/feedback`

An agent reports a problem with loupe itself here, not with the app it is
testing. The body is `{title, problem, repro, proposedFix, tool, target}`;
`title`, `problem` and `proposedFix` are required, `title` is one line of at
most 200 characters, and each field is at most 8000. `target` is a target id
such as `avd:<name>`, `sim:<udid>` or an Android serial, not a description;
anything else gets a 400 that says so. Unknown fields are refused.

The server stamps the report with an `id`, the time `t`, `X-Loupe-Agent`,
`X-Loupe-Session` and its own version, and writes `report.json` and
`message.md` to `~/Library/Caches/loupe/feedback/<id>/`, keeping the newest
64. It then goes to the first of these that applies, and `delivery` moves
from `sending` to `sent` or `failed`:

1. The `feedback` entry in `destinations.json`
   ([flags.md](flags.md#sending-to-a-program-or-a-webhook)): a command, a
   webhook, or a T3 Code thread (`delivery.thread`).
2. With no entry and the relay on, loupe's maintainer's relay, which files
   it as a public issue on `bmcreations/loupe` (`delivery.output` is the
   issue's URL).
   It gets `{title, problem, repro, proposedFix, tool, version}` only.
3. Neither: `delivery` is absent, nothing leaves this Mac, and `notSent`
   says so with the reason and the report's folder, for the agent to pass on.

Whether the relay is on is decided, first to last, by:

1. The `feedbackRelay` setting, when the person set it: in `config.json`, by
   `PUT /api/config`, or with `-feedback-relay`. `PUT {"feedbackRelay": null}`
   unsets it. A `false` saved by an earlier loupe counts as set.
2. `LOUPE_FEEDBACK=1` or `0` in the server's environment. Any other value is
   off.
3. `LOUPE_INSTALL_SOURCE` in the server's environment: an app that bundles
   loupe, such as Handset, sets it to its name, and the relay is off.
4. On: you installed loupe yourself.

`GET /api/config` gives the relay's state in force as the `feedbackRelay`
field's `value`, a bool, with `fileValue` null while unset. Its `source` is
`flag`, `file`, `env`, `installSource` or `default`, and `reason` is one line
such as `off: installed by handset`.

`GET /api/feedback` lists the kept reports, oldest first; `?id=` reads one.
Its `sending` says where a report filed now would go: `to` is `destination`,
`relay` or `none`, and `relay` is `{on, source, reason}`. The server itself
acts on nothing a report says.

### `DELETE /api/flags?id=<n>`, `DELETE /api/flags?target=<id>`

Removes flags from the server's list, which otherwise only a restart clears
([flags.md](flags.md)). Give exactly one of:

- `?id=` deletes that flag. An id the server does not hold, including one
  already deleted, is 404 `no flag <n>; the server keeps the last 32`, as
  `GET /api/flags?id=` answers.
- `?target=` deletes every flag on that target. A target with no flags, or one
  loupe does not know, deletes none and still answers 200, so clearing can be
  repeated.

Both, neither, or an `id` that is not a number is 400; nothing is deleted.

An interrupt flag its agent has not read is 409 `code: "unreadInterrupt"`, with
the flag in `id`, and nothing is deleted. Deleting it would lift the person's
stop with nobody having read it. For `?target=`, one unread interrupt among the
target's flags refuses the whole call, and the other flags stay too. Read the
flag first with `GET /api/flags?id=`, as the agent it stops
([flags.md](flags.md#interrupts)); the read lifts it only once the interrupt
has ended and its end screen is in. The delete then goes through.

The body is `{"deleted": <count>}`. A watch still open is dropped without
capturing its end screen.
A long-poll on `GET /api/flags?waitMs=` is not woken by a delete and never
returns a deleted flag. Files already written to disk for a flag sent to a
program or T3 Code are not removed; they age out with the newest 32. The same
token as every other `/api/*` route is required.

### `/api/overlays?target=<id>`

Puts an extension's output in front of everyone watching the target: an image
over the video (a design to compare against), labelled boxes (where it
differs), or both. loupe neither makes nor reads them. It keeps the latest set
per target and sends it to every viewer. The web client and the Mac app compare
by fade, swipe or difference.

`POST` body, in device pixels:

```json
{"id": "...", "source": "...", "label": "?", "image": "base64 PNG or JPEG ?",
 "screen": [w, h], "bounds": [x1, y1, x2, y2], "opacity": 1,
 "boxes": [{"bounds": [x1, y1, x2, y2], "label": "?", "kind": "?"}]}
```

Posting an id again replaces it. Limits: 8 overlays per target, 200 boxes each,
12 MiB per post. `GET` lists them, `GET /api/overlays/image?target=&id=&v=`
serves an image, and `DELETE ?id=` or `?source=` removes some (neither
removes all).

### `/api/extensions`

`POST {name, url, label?, page?}` registers an extension that has something for
viewers to read. `url` must be http or https on `127.0.0.1`, `::1` or
`localhost`, otherwise 400. `page` is a path under `url`, such as `/`, that the
web client opens from its picker; the listed entry gives it as a loupe path,
`/api/ext/{name}/`. A registration lasts 90 seconds, so an extension
re-registers on a timer. `GET` lists them.

`/api/ext/{name}/...` passes through to the extension with the prefix, loupe's
`Authorization` and `Cookie` headers and the `token` query parameter removed,
so a client reads it with loupe's token alone. An extension that does not answer gets 502
and drops out of the list. [extensions.md](extensions.md) is the contract for
writing one. `X-Loupe-Cwd`, which `loupe ext call` sets to the directory it
runs in, passes through unchanged.

`GET` adds `managed` when loupe runs extensions itself: one entry per
extension with `name`, `official`, `url` (for an unofficial one), `ref`,
`commit`, `port`, `state` (`building`, `starting`, `running`, `restarting`
or `failed`), `pid`, `log`, `lastError` and `note`. A managed extension
registers like any other, so it is in the main list too while it runs.

### `/api/extensions/managed`

`POST {name?, url?, ref?, env?}` fetches, builds and starts an extension, and
answers once it has registered, which can take minutes on a first build.
`name` alone comes from loupe's index; `url` adds a repo the index doesn't
list. `env` takes only `JAVA_HOME`, `ANDROID_HOME`, `ANDROID_SDK_ROOT`,
`ANDROID_NDK_HOME` and `PATH`. `DELETE ?name=` stops one and deletes its
copy. Managed extensions in [extensions.md](extensions.md) has the rest.

Both take only the master token, from a loopback address.

| Status | When |
|---|---|
| 200 | `POST` answers the extension's status, as in `managed`; `DELETE` answers `{"ok": true}` |
| 400 | A bad body, name, URL or ref, or an `env` name outside the list |
| 403 | A session token, or the master token from another host |
| 404 | `POST`: a name the index doesn't list, with the ones it does in `names`. `DELETE`: a name loupe doesn't manage |
| 409 | `POST`: the name is registered from somewhere other than loupe's copy |
| 500 | `DELETE`: stopping it, updating loupe's record or deleting its directory failed |
| 502 | `POST`: the fetch, build or start failed |
| 503 | loupe is shutting down, or manages no extensions |

## Claims and the human hold

### The human hold

A person at a viewer holds the target against agents. Any viewer input (a
finger down, a key, text, a scroll, or the viewer's own `/api/input`) holds it
while a finger is down and for `humanHoldMs` (5000 by default, in the config
file) after the last input.

While held, an agent's `tap`, `swipe`, `longPress`, `pinch`, `text`, `key`,
`button`, `rotate`, `reclaim`, `launch`, `terminate`, `openURL` or `answer`
answers 409 `code: "humanHeld"` with
`retryAfterMs` and a `Retry-After` header, and nothing reaches the device.
There is no override. Reads, `hardwareKeyboard` and `move` are never refused,
and with no session open there is no hold.

An interrupt flag holds the target until the person sends it, then refuses the
interrupted agent with `code: "interrupted"` until it reads the flag
([flags.md](flags.md)).

The shared token cannot tell callers apart, so they say who they are. The
viewer sends `X-Loupe-Viewer` with its viewer id from init; a live id makes the
request the person's, and anything else is an agent's.

Viewers show a pill at the top of the device, under the island or status bar: "claude is driving" while an agent's input landed in the
last 10 seconds and its claim, if it had one, is not released, and "claude is
waiting for you" while one was refused and no
action of its has settled since. A viewer whose server has
`GET /api/transactions` also reads the target's agent transaction: the pill
reads "claude is editing" while one is open, then "Updated" for 1.5 s or
"Edit failed" for 3 s once it ends. Waiting outranks all three. A server
without that route answers a plain-text `404 page not found`, and the viewer
then stays on driving and waiting. On Android Chrome the viewer vibrates on
updated, failed and a new waiting, and on a Take over tap; the motion
and its durations are in
[the pill motion spec](superpowers/specs/2026-12-04-agent-pill-motion.md).

Sync input on docked desktop mirrors the focused pane's input onto the other
panes ([architecture.md](architecture.md#layout)). Each mirrored call carries
that pane's own `X-Loupe-Viewer`, so it is the person's input and holds that
target as any viewer input does. The viewer skips a target before sending
anything to it when another viewer holds it, an agent is driving or waiting,
an agent holds a claim on it, or it is marked hands off. Elsewhere a claim or
hands off never refuses a person; here the viewer holds back on its own,
because the person acted on a different device.

A viewer done with the target can hand it back without waiting out the hold:
`POST /api/control/release?target=<id>` with its `X-Loupe-Viewer` frees the
target at once, an interrupt's pin included, and answers the control state. A
waiting agent's next action then lands. A viewer that does not hold the target
gets the state unchanged; a missing viewer id is 400, and one not attached to
the target's session is 409. Agents have no use for it.

The control state, here and in the stream's control message, has `held`,
`holder`, `agent` and `agentName`, and while held, `holdMs` (the window each
input restarts, not what is left of it) and `pinnedUntil` (Unix milliseconds,
while an interrupt pins the hold).

### Claims

The hold keeps agents off a device a person is touching. A claim keeps two
agent sessions off one device. It is a lease:

| Route | Effect |
|---|---|
| `POST /api/claims?target=` | Claims the target for the caller (`X-Loupe-Agent`, `X-Loupe-Session`). A body `{"agent","session","link"}` may say the same. `link` is an https URL of at most 512 bytes. With `&wait=`, waits in line while another agent holds it (see Waiting for a claim). |
| `DELETE /api/claims?target=` | Releases it. Someone else's needs `?force=1`, which is what the picker's Release sends. Works on a target that is no longer listed; `DELETE /api/devices` releases the device's claim itself. |
| `GET /api/claims` | Lists claims. |

A new claim on a target that is being shut down, reset or deleted through any
loupe server on the Mac answers 409 `code: "busy"`, with or without `wait`, and
holds nothing: claim it again once that has ended. This covers
`POST /api/devices/shutdown`, `POST /api/devices/reset`, `DELETE /api/devices`,
the idle shutdown and the stop of an emulator stuck offline (see
`docs/targets.md`), for as long as each runs. The server doing the stop writes
it to `claims.json` before it stops anything, so every server refuses the same
claims, and refuses to open a new stream of the device. The holder renewing
its own claim is answered as usual. Agents already waiting in line keep their
place and are granted the claim when the stop ends; a delete answers 404 to
every agent waiting on the device, whichever server it is waiting through.

A stop does not start on a target someone else holds. A shutdown, reset or
delete from an agent that does not hold the claim answers 409 `claimedBy`,
whichever server the claim was made through, and the idle shutdown and the
offline stop leave a claimed emulator or simulator running. When the claims lock is busy
before the stop starts, a shutdown, reset or delete answers 503 `claimLockBusy`
with nothing changed, and the automatic stops wait for their next check. A
shutdown, reset or delete that takes more than 60 seconds to end the device's
sessions answers 409 `busy` with the device left running (viewers have already
been disconnected), since another server may have claimed it in the meantime;
one that ends them in time renews the reservation to a fresh 60 seconds. If the
claims lock is busy at that renewal, the stop still goes on when at least 50
seconds remain on the saved reservation, and otherwise answers 503
`claimLockBusy` with the device left running; a failed write to `claims.json`
with less than 50 seconds saved answers 409 `busy` the same way. A server that
dies during a stop leaves the target refused for at most 60 seconds, and other
servers drop the entry sooner once that server's process has exited.

A claim as any of these show it, and as `/api/targets` and a `claimedBy` 409
show it, carries `idleMs` and `leaseExpiresAt`: the earliest the lease lapses
if the holder makes no further call. While a boot holds the claim, `idleMs`
reads 0 and `leaseExpiresAt` stays 10 minutes from now. An agent about to
spend a while outside loupe, in `simctl`, raw `adb` or host-side work, can
renew before `leaseExpiresAt` by posting its claim again. That keeps `since`,
replaces `link` when the body has one, and answers with the new
`leaseExpiresAt`.

A claim also keeps an emulator awake. The idle pause and idle shutdown skip a
claimed AVD (a claim restarts its idle clock, so the pause comes one
`emulatorPauseSec` after the claim lapses), and taking a claim resumes an
emulator that is already paused. Raw `adb install` or `adb shell` against a
claimed emulator therefore does not hang. The lease lapses 10 minutes after
the holder's last call to loupe, so a longer raw-adb job should keep calling
(`GET /api/claims` renews nothing; any `?target=` call does). A boot the
holder is waiting on holds the claim until it ends (see Device lifecycle).
`/api/targets` reports `paused: true` on a paused emulator.

`/api/targets` gives an AVD whose process has run for 2 minutes with adb
listing it `offline`, `authorizing` or `unauthorized` a `reason` that says to
shut it down; the row stays available, and an attached one keeps Shut Down.
A detached one is listed like a shut-down AVD, so only the direct
`POST /api/devices/shutdown` stops it. A `lastError` on a row clears when a
boot or shutdown of that AVD succeeds and when the device list shows it attach or
stop; a boot canceled by its caller records none.

A claim keeps a simulator awake the same way when `simulatorPauseSec` or
`simulatorShutdownSec` is set: the freeze and the idle shutdown skip a
claimed simulator, and taking a claim thaws a frozen one. Raw `simctl` or
Xcode against a frozen simulator hangs, so claim it first. `/api/targets`
reports `paused: true` on a frozen simulator, and a call whose thaw fails
answers 502 `simulator did not thaw`. See
[ios.md](ios.md#idle-freeze-and-shutdown).

While a claim lasts, any other agent's input on the target answers 409
`code: "claimedBy"` with the holder in `claim`, before anything reaches the
device. Every call from the holder, `/api/ui` and `/api/screenshot` included,
renews the lease, and it lapses 10 minutes after the last call. If nobody
claims the target after a lapse, the former holder's input answers 409
`code: "claimLapsed"` instead of passing through unclaimed, and nothing reaches
the device. It repeats on every input until the holder claims the target again
(`POST /api/claims`), or an hour after the lapse. Another caller is unaffected,
and an agent that claims in between makes the former holder's input answer
`claimedBy`. Releasing a claim yourself leaves no such marker.

Every loupe server on the Mac shares claims, whatever its `-config`: the
launchd service, a dev server, and spare servers on other ports. A claim taken
through one refuses other agents' claims and input through all of them with
the same `claimedBy` 409, and the holder can renew it, release it and hear
`claimLapsed` through any of them. Claims and lapse markers are kept in
`claims.json` in loupe's cache directory (`~/Library/Caches/loupe` on macOS),
beside the token, and survive a restart unless the lease ran out while no
server was running. A claim on `synthetic`, which each server draws for itself,
stays with that server, in `claims.json` beside its config. A server built
before claims were shared keeps its own and does not see the others'.

A renewal is saved at most once a minute, so a restored lease can be up to a
minute short. So can the lease as a server other than the one the holder calls
reads it: the holder may hear `claimLapsed` up to a minute early, and claims
again. A claim ends only when it is released or its lease runs out, so a server
stopped with a claim held keeps that device from other agents on every server
until the 10-minute lease runs out from the holder's last saved call. Claims
are kept out of `handsoff.json`, which holds only what the person marked.

A server changes `claims.json` with a lock beside it (`claims.json.lock`)
held. A claim, a release, the holder's boot, a shutdown, a reset or a delete
waits up to 5 seconds for another server to let go, which only a server
stopped mid-change makes it do, and then answers 503 `code: "claimLockBusy"`
with nothing changed, so two servers never give one device to two agents.
While it waits, that server's other claim checks, input refusals and
`GET /api/claims` among them, wait with it. Reads on other servers do not
wait for the lock, and a renewal that cannot get it at once is saved on a
later call. When the cache directory
cannot be written, claims still work, kept in that server's memory as they
were before claims were shared, and other servers do not see them.

A server writes `claims.json` as a new file of its own, synced to disk before
it is renamed over the old one, so a crash leaves the old file or the new one.
If the file still cannot be parsed, as after a hand edit, each server goes on
with what it last read, and the next claim, release or lapse replaces the file
with that server's copy: a claim the file held that this server had not read
yet is lost, and its device is free to any agent.

### Waiting for a claim

`POST /api/claims?target=&wait=<duration>` waits while another agent holds the
target, and answers 200 with the claim the moment that agent's claim ends: a
release, the picker's Release, or a lapse. `wait` is a Go duration (`90s`,
`10m`) or seconds, at most `60m`, and the call needs `X-Loupe-Session`, which
keeps the caller's place in line. A free target is claimed at once, as without
`wait`.

The claim is handed over inside the same lock that ended the old one, so
nothing else can claim the target in between, a plain `POST /api/claims` that
notices a lapse first included. Waiters on one server are served in the order
they came. Waiters on different servers are not ordered against each other: a
release through another server reaches a waiter here when it next reads
`claims.json`, about once a second.

A wait that runs out, or whose client hangs up, keeps its place for 10
seconds, so a caller can wait again without losing its turn; a place being
kept that way is passed over when the target frees up. A second wait from the
same session takes the first one's place, and the first answers 409
`claimedBy`.

| Answer | When |
|---|---|
| 200, the claim | The target was free, or the holder's claim ended. |
| 409 `claimedBy` | The wait ran out, or a newer wait from the session replaced it. `claim` is the holder, with `claim.waiters`. |
| 409 `handsOff` | The target is marked hands off, before or during the wait. |
| 409 `busy` | The target was being shut down or deleted, through this or another loupe server, when the wait began. Claim again once that has ended. Nothing is held. |
| 404 | The device was deleted during the wait (through this or another loupe server). A shutdown keeps the line, and the claim is granted once it ends. |
| 503, `Retry-After` | The server is shutting down. Wait again once it is back. |
| 400 | No session, a bad `wait`, or a target on another loupe server: claim that through its own server. |

While anyone waits, a claim as `GET /api/claims`, `/api/targets` and a
`claimedBy` 409 show it carries `waiters [{agent, session, since}]`, oldest
first, so the holder can see that a long hold keeps someone out. The trace
records `claimWait`, `claimGranted` (with `waitedMs` and `after`: `release`,
`forced`, `lapse` or `elsewhere`) and `claimWaitEnded`, and every
`POST /api/claims` refused with `claimedBy`.

A session blocked in a wait makes no other calls, so a claim it holds on
another target can lapse meanwhile.

A flag names a holder (`claimedBy`, and `held_by_you` in `loupe mcp`) only on
the server the holder last claimed through, where its flag listener runs. A
flag raised on another server names nobody, and that server picks who gets it
as if nobody held the target ([flags.md](flags.md)).

### Hands off

`POST /api/devices/handsoff?target=&on=1|0` marks a target off limits to every
agent, a claim's holder included. Input answers 409 `code: "handsOff"` with no
retry time. The mark is saved to `handsoff.json` beside the config file and
survives a restart. Unlike a claim it is that server's own: another loupe
server on the Mac does not see it. On a simulator, marking it also counts as
a use on every server before the route answers, so no server freezes it or
shuts it down for idleness after the 200. A freeze or idle shutdown already
under way finishes first, and `warning` says so when the simulator froze
before the mark. The route never thaws a frozen simulator.

The shutdown, delete, uninstall and install `?launch=1` routes go through the same check
as `/api/input`. `GET /api/files` is refused on hands off and on another
agent's claim, but not by the human hold. Other reads are never refused.

When more than one applies, an agent is told hands off first, then another
agent's claim, then an [interrupt](flags.md#interrupts) it has not read, then
the human hold. None of them refuses a person: a live
`X-Loupe-Viewer` id for any session is the picker acting for them.

### Arbitration for extensions

An extension that changes an app without going through loupe, such as one that
reloads JavaScript over Metro, passes none of the checks above.
`POST /api/arbitrate?target=` runs them for it. It answers what the agent's tap
would get at that moment, and does nothing to the device. The body is ignored.

| Answer | When |
|---|---|
| 200 `{"target":"<id>","allowed":true}` | The agent may act now. |
| 409 | It may not. `code` is `handsOff`, `claimedBy`, `claimLapsed`, `interrupted` or `humanHeld`, with the body and `Retry-After` an input refusal has. |
| 400 | No `target`, neither `X-Loupe-Agent` nor `X-Loupe-Session`, or one of them over 64 characters or not printable ASCII. |
| 404 | No such target, or a server from before this route, which answers plain text. When that server is the target's owner, the 404 is JSON. |
| 502 | The target is on another loupe server that is down or did not answer the question. |

Only a 200 with `allowed: true` and the `target` you asked about is leave to
act. Treat every other answer, a timeout included, as a refusal.

- The caller is `X-Loupe-Agent` and `X-Loupe-Session`, as on input, so another
  session of the same agent is refused as `claimedBy`. `X-Loupe-Viewer` is not
  read: a live viewer id neither gets past a refusal nor starts a hold.
- Ask by the target's `id` from `GET /api/targets`. A running emulator's serial
  finds it too, but the answer names `avd:<name>`: ask about `emulator-5554` and
  `target` is not the id you sent.
- It takes no claim. An unclaimed target answers 200, as a tap on it would, so
  an extension claims with `POST /api/claims` first, and asks only when that
  answers 200. A 200 to the claim's holder renews the lease, as input does.
- The answer reserves nothing. A person can touch the device right after it, so
  ask before each action, and act with no other call in between.
- A `humanHeld` refusal shows the agent as waiting, in viewers and the picker,
  as a refused tap does. A 200 clears its own wait, not another agent's, and
  does not show it as driving.
- On another loupe server's target, this server refuses for an interrupt raised
  here that the agent has not read, and for a person at its own viewers. The
  owner decides the rest. The owner's error keeps its status and `Retry-After`,
  and one that is not loupe's JSON is replaced by a JSON error.
- A share's token gets 403.

### In the picker

`/api/targets` carries `claim`, `handsOff` and `drivenBy` (the agent whose
input went through in the last 10 seconds, with or without an open session;
releasing that agent's claim clears it at once). The picker adds the number
of `claim.waiters` to the row: "Claimed by claude · 2 waiting".
Two more fields come from refusals, also with or without an open session:

- `waiting {agent, session, since}`: an agent a person's hold is refusing.
  `since` is its first refusal in the run. It clears when an agent's next
  action goes through, when `POST /api/arbitrate` allows the same agent and
  session, or 20 seconds after its last refusal.
- `refused {agent, code, at}`: the last refusal on the target, any code, for
  a minute.

With a session open, each refusal is also an `/api/events` record with
`kind:"refused"`, the refused `action` and the code in `err`.

A claim's 200 carries `recentHumanInputMs`, how long ago a person last used
the device through a viewer. It is a warning, not a refusal: a few seconds
means someone is probably at the device, so check with them before acting.
It is missing when nobody has the device open or nobody has touched it since
it was opened, because only an open session sees a person's input.
The picker shows them under the row's detail (hands off outranks a claim, a
claim outranks driving) and draws the claim's `link` as Open session when it
is https.

## Agent transactions

A watcher can't tell from the screen whether an agent is halfway through a
multi-step change, such as installing a build and relaunching the app, or has
finished. A transaction says so: the agent opens one before it starts and
closes it when it is done, and readers wait on the target's `seq` to see each
change. liveswap's watcher reads it this way.

All three routes take `?target=` and need the token. The caller is
`X-Loupe-Agent` and `X-Loupe-Session`, as for claims; `POST` and `DELETE`
answer 400 without either.

| Route | Does |
|---|---|
| `POST /api/transactions?target=` | Open one for the caller, or refresh the caller's open one. Body (optional): `{"text"?, "files"?, "ttlMs"?}`. 200 returns the transaction. |
| `DELETE /api/transactions?target=&outcome=done\|error&detail=` | Close the caller's open one. `outcome` defaults to `done`. 200 returns the transaction, 404 when the caller has none open. |
| `GET /api/transactions?target=&after=<seq>&wait=<duration>` | `{"transaction": <transaction or null>, "seq": <int>}` |

A transaction:

```json
{"id": "tx_3f9c0a1b2c3d4e5f", "target": "emulator-5554", "agent": "claude",
 "session": "s1", "state": "open", "text": "installing build 412", "files": 3,
 "detail": "", "openedAt": 1796400000000, "expiresAt": 1796400090000,
 "seq": 1796400000000, "accent": "#EC4899", "inAppPill": false}
```

`accent` is the agent's cursor colour, the one `GET /api/agents` gives it.
`state` is `open`, `done`, `error` or `expired`. `cancelled` is reserved and
nothing sets it yet. Times are Unix milliseconds.

**`inAppPill`.** True when [liveswap](extensions.md)'s own pill is showing in
the app on this target, so a watcher that draws an agent pill of its own can
hide it and leave the app one pill. It is on every transaction `POST`, `DELETE`
and `GET` returns, and is read each time one is returned, not stored on it, so
it follows the app rather than the transaction. loupe asks the registered
liveswap extension, `GET /status?target=<id>`, which answers
`{"ok":true,"attached":bool,"pill":bool}`; `pill` is true only when the loader
on that target runs the in-app pill. The answer is cached per target for 3
seconds, failures included, so a long-poll does not wait on it. A response
waits at most 150 ms for a cold ask. It is `false` when liveswap is not
installed or not running, is a version without `/status` (404), times out
(1 s), or answers anything else. It never fails or delays a transaction past
that wait.

When the value changes while a transaction is open, a long-poll that is
waiting returns with the new one (see Waiting). That wait is what asks
liveswap again, about once per 3 seconds, so a flip shows within about 4. With
no transaction, a closed one, or no poll waiting, loupe does not ask.

**Lease.** `ttlMs` defaults to 90 000 when absent or 0 or less, and is cut to
120 000. A `POST` from the same caller refreshes it: `expiresAt` moves to now
plus the lease, `text` and `files` change when given, and `id` and `openedAt`
stay. When the lease runs out with no refresh, the state becomes `expired`.

**Closing.** `detail` is at most 120 bytes, `text` at most 200; longer is a
400, not cut. `files` below 0 and an `outcome` other than `done` or `error`
are 400s too. A closed or expired transaction stays readable for 5 seconds so
a waiting reader sees how it ended, then `GET` answers `null`.

**Who may open one.** Only a claim held by another agent refuses a `POST`,
with 409 `claimedBy` and the claim in `claim`, as for input. The human hold
and hands off don't: a transaction is state, not input. On a target nobody
has claimed, a different caller's `POST` replaces the open transaction with a
new `id`, and the first caller's `DELETE` then answers 404.

**Waiting.** Every change advances the target's `seq`: open, refresh, close,
expiry, and the drop to `null` when the 5 seconds end. `GET` without `after`
answers at once. With `after`, it answers at once when `after` is not the
current `seq`, and otherwise holds until `seq` moves or `wait` runs out
(default 30 s; a longer `wait` is cut to 30 s), then answers the current state.
Read with no `after`, then pass each answer's `seq` as the next `after`.

A change in `inAppPill` while the transaction is open counts as a change too:
`seq` advances and waiting readers wake, and a reader that holds the old `seq`
gets the new value at once. The `transaction` is otherwise the same, and its
`seq` is the new one. A reader that then waits on that `seq` waits as usual.
An `inAppPill` that went false because liveswap did not answer is such a
change as well.

**Restarts.** The store is in memory, one per server, and a restart forgets
every transaction. So that `seq` does not go backwards across one, each change
sets it to the larger of the previous `seq` plus 1 and the time in Unix ms,
and a target with no transaction since the server started reports the
server's start time. A reader holding a `seq` from before the restart gets an
answer at once, since its `after` no longer matches.

**Other targets.** A target on another loupe server is forwarded to its owner,
which holds the transaction. A forwarded `GET` waits at most 8 seconds there,
so the forward finishes inside its 10-second limit. A deleted target's
transaction is dropped, which advances `seq` and wakes readers with `null`.

`GET` on a target loupe doesn't list answers 404 `{"error":"no target \"<id>\""}`,
the same as every other agent route. On every route, a `sim:` id loupe has
not listed yet lists simctl once first (at most every 2s), so a simulator
just made with `simctl create` can be addressed directly. The lookup waits
at most 3s for a rescan already running and its own together, and stops
waiting when its request ends.

`GET /api/targets` lists that simulator too: it waits up to 1s for simctl, at
most every 2s, when one was created or deleted since the last listing. A boot,
shutdown or rename outside loupe shows after the next
[simulator refresh](ios.md#ios-simulator-targets).

## Shares and scoped sessions

A share gives a holder of its code or agent token one target, for view or
control, until a deadline. `loupe share` ([cli.md](cli.md#share-one-device))
and the MCP `share` tool call these routes. All of them need the master
token; any other caller, scoped or not, gets 403 `only the master token can
share a device`.

| Route | Purpose |
|---|---|
| `POST /api/shares` | Start a share |
| `GET /api/shares` | List shares |
| `DELETE /api/shares/{id}` | Revoke a share and everything under it |
| `POST /api/shares/{id}/codes` | Mint another one-use browser code for a live share |

**`POST /api/shares`** takes `{"target", "perm", "ttlSeconds", "label",
"agent", "hold"}`. `perm` is `control` (default) or `view`. `ttlSeconds` of 0 means
3600; the most is 86400. `agent: true` also mints an agent token. It answers
201 `{"id", "target", "perm", "notAfter", "label", "codeId", "code",
"agentSession", "agentToken"}`; `code` and `agentToken` are shown once.
A bad `perm` or `ttlSeconds` is 400, an unknown target 404, and a target on
a peer server 400.

**`hold: true`** ties the share to this request. The answer is 201
`application/x-ndjson` with `Cache-Control: no-store`, and stays open. Its
first line is the share object above. After that the server writes
`{"event":"alive"}` every 2 seconds, and a last line
`{"event":"ended","why":"revoke"}` or `"why":"deadline"` when the share ends
under the connection. The share lives exactly as long as that request: when
it ends for any reason (the client closes it or dies, the server shuts down,
a write fails, the share ends), the server revokes the share as
`DELETE /api/shares/{id}` does, and signs its sessions out even if saving the
revoke fails (the next start revokes it on disk). A new hold while the server
is shutting down is 503. A server restart cannot carry the connection over:
at startup the server revokes every held share, and the caller shares again.
`loupe share` and the MCP `share` tool always set `hold`; they read the
first line, treat 10 seconds without a line as a lost server, and give up on
a first line that takes more than 15 seconds.

Without `hold`, the share is a plain record with no owner connection. It
ends at its deadline or a revoke and survives a server restart.

**`GET /api/shares`** answers rows of `{"id", "label", "target", "perm",
"createdAt", "notAfter", "revokedAt", "live", "sessions", "pendingCodes"}`.

**`DELETE /api/shares/{id}`** answers `{"revoked": [ids]}` and 404 for an
unknown id. Revoking closes the share's open streams with the ended reason
`shareEnded` ([protocol.md](protocol.md#share-ended)) and releases its claims.
**`POST /api/shares/{id}/codes`** answers 201 `{"id", "code",
"expiresAt"}`, or 404 `share has ended`. The CLI has no command for it.

A share's deadline is absolute: neither its cookie nor its sessions slide
past it. Redeeming a share's code through `POST /api/pair` always gives a
`browser` session, and works only while the share is live.

### Scoped pairing

Check for `scoped-tokens` in `GET /api/version` before minting. Only the
master token can call `POST /api/pairings/scoped`. Never send restrictions
to `POST /api/pairings`. Older servers ignore them there.

```json
{"kind":"agent","label":"ci","targets":["avd:Pixel_7"],
 "prefixes":["avd:Handset_"],"perm":"develop","noInstall":true,"ttlSeconds":86400}
```

- Use 1 to 32 exact local IDs and prefixes combined. IDs resolve through
  the manager, so an emulator serial grants its current AVD. Prefixes are
  case-sensitive and accept `sim:`, `ios:`, `avd:` or `avd:` followed by at
  least three AVD name characters. A single exact ID is the default.
  Otherwise pass `target` on device calls.
- 201 returns `id`, `code`, `expiresAt` (the code deadline), and `scope`.
  Exchange the code once at `POST /api/pair` within five minutes or before
  `scope.notAfter`, whichever comes first. Use `kind: "bearer"` for an
  agent and `kind: "peer"` for a peer. The peer response warns that the
  hardware relay is unavailable. The default lifetime is 24 hours for
  agents and 30 days for peers. The maximum is 30 days.
- List pending codes with `GET /api/pairings`. Revoke the resulting session
  with `DELETE /api/sessions/{id}`. Each token has one claim identity.
  `GET /api/auth` reports it as `scope.share`, alongside `perm`, `notAfter`,
  and any `targets`, `prefixes`, `noInstall` and `disposableOnly`.
- `view` and `control` have the share permissions below, except that
  paired tokens cannot redeem codes. `develop` adds `GET` and `POST`
  `/api/devices/boot`, `POST /api/devices/shutdown` without saving,
  `GET /api/logcat`, `GET` and `PUT /api/settings`, [recordings](recording.md),
  and `POST` and `DELETE /api/install` without `launch=1`. Recording IDs
  and lists are restricted to matching targets.
- With `scoped-disposable` in the capabilities, `develop` also allows
  [borrow and return](#borrow-and-return) on the issuing server. A named
  target must match the scope. A `match` job skips devices outside it.
  A `create` needs a prefix covering the generated ID, for example
  `sim:` or `avd:loupe-borrow-`. Scoped requests cannot set `snapshot`
  or forward a job to another server.
- To limit a token to its own disposable devices, mint it with
  `"perm":"develop","prefixes":["sim:"],"disposableOnly":true` for iOS,
  or use `avd:` for Android. Only `create` is allowed. Poll by job ID until
  `ready`. Device access ends when return starts or the lease ends.
  Other tokens' jobs are omitted from the list and answer 404 by ID.
- `noInstall` blocks both install methods. It also blocks boot, shutdown,
  settings writes and recording starts on APK simulators. Booting a
  `glos:` device launches its APK, so every scope refuses that boot.
  No scope permits preview installs, drops, files, snapshots, extensions,
  hardware relay, direct device creation, reset or deletion.

### What a share session may call

A share issues a browser session or agent token. `GET
/api/auth` answers it with a `scope` of `{"target", "perm", "notAfter",
"share"}`. A request outside the table below answers 403 `{"error":
"outside this share's scope"}`.

| Needs | Routes |
|---|---|
| nothing | `GET /healthz`, `/api/version`, `/api/auth`; `POST /api/pair` |
| `view` | `GET /api/targets`, `/ws`, `/wt`, `/api/screenshot`, `/api/ui`, `/api/frame`, `/api/frame/asset` |
| `control` | `POST /api/input`, `/api/sequence`, `/api/control/release`; `GET`, `POST`, `DELETE /api/claims` |

The viewer's static files are also served. The public tunnel carries a
narrower set than the server accepts: `/wt` is not reachable through it.

- **Target.** A route that takes `?target=` has a missing or empty one filled
  with the share's target. Any other value is 403. `/api/targets` lists only
  the share's target, and `/api/claims` only claims on it.
- **Session.** `X-Loupe-Session` is set to the share id whatever the caller
  sends, so claims and the trace carry it. `X-Loupe-Agent` defaults to
  `share`. A `POST /api/claims` body that names a `session` is accepted, and
  the name is ignored: the claim is held as the share id.
  `X-Loupe-Viewer` must belong to a viewer streaming through this share.
- **Input actions.** `/api/input` and `/api/sequence` accept `tap`, `swipe`,
  `text`, `key`, `button`, `pinch`, `longPress`, `rotate`, `scroll`, `wait`,
  `move` and `hardwareKeyboard`. `launch`, `terminate`, `openURL`,
  `reclaim` and `answer` are refused. A permission prompt still blocks a
  scoped agent, which can tap one of its buttons by `match`. The `start` and `force` query parameters are
  dropped, so a scoped caller cannot boot a device. A stream request on a
  target whose open would boot it (one that is not running) is refused,
  and the viewer reads it as "just shut down".
- **Ending.** When a share ends, its requests that are still running are
  cancelled: waits in line for a claim, `/api/sequence` steps in progress
  and match waits stop, and the share can no longer take a claim. Its
  claims are then released. A release the claims lock refuses (another
  loupe server holds it) is retried at 1, 2, 4, 8, 16 and 30 seconds;
  past that, a claim left over lapses on its own after the claim lease.
- **Over the tunnel.** The share listener adds the `X-Loupe-Share` header.
  With it, only a session of that share authenticates: the master token,
  an ordinary session, or another share's session is 401, and the token
  prompt is never served. A client must not send it.
- **Streams.** A scoped viewer's stream carries input only with `control`,
  and omits clipboard, event and overlay messages.

## See also

- [mcp.md](mcp.md): `loupe mcp`, its tools, and pushing flags over channels.
- [cli.md](cli.md): the same tools as shell commands.
- [flags.md](flags.md): flags, watches and interrupts, and where they can be sent.
- [security.md](security.md): pairing a device with its own session, and revoking it.
- [Shares and scoped sessions](#shares-and-scoped-sessions): the routes that mint and revoke a share.
- [recording.md](recording.md): recording a target to MP4.
