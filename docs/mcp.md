# MCP

`loupe mcp` exposes the agent API to any MCP client as a stdio server, and
pushes flags into Claude Code sessions. It is a client of a running loupe
server, not a second server: each tool call becomes one request. The routes
behind each tool, with parameters and errors, are in
[agent-api.md](agent-api.md); flags are in [flags.md](flags.md). The same
tools run as shell commands in [cli.md](cli.md).

## Setup

Claude Code takes `loupe mcp` from the loupe plugin or from a
`claude mcp add` entry. Use one of them, not both. Only the plugin can
receive flags in a session Claude Code runs headless, such as a T3 Code
thread ([Flags over channels](#flags-over-channels)).

### Plugin

```sh
claude plugin marketplace add bmcreations/loupe
claude plugin install loupe@loupe
```

The plugin runs `plugins/loupe/scripts/loupe-mcp`, which starts `loupe mcp`
from the first binary it finds: `$LOUPE_BIN`, the copy inside Handset,
`loupe` on `PATH`, `~/.local/bin/loupe`, then Homebrew's. Its tools are named
`mcp__plugin_loupe_loupe__*`.

Remove any `claude mcp add` entry for `loupe` first
(`claude mcp remove loupe -s user`). Otherwise both servers run and every
tool is listed twice.

### `claude mcp add`

Copy the binary, then register the copy:

```sh
cp loupe ~/.local/bin/loupe
claude mcp add loupe -- ~/.local/bin/loupe mcp
```

A client holds the executable open for its whole session, so pointing it at
`./loupe` makes the next `make build` fail with ETXTBSY.

Any other MCP client takes the same command, `~/.local/bin/loupe mcp`, with
`-url` (or `LOUPE_URL`) if the server is not on `https://localhost:18456`.

### Starting the server

When nothing is listening at a loopback `-url`, `loupe mcp` starts a server
before it serves tools, as [`loupe start`](cli.md#start-the-server) does.
`LOUPE_AUTOSTART=0` turns this off. A remote `-url` never starts anything.

If no server becomes ready (autostart off, no way to start one, or the start
failed), `loupe mcp` logs why and serves its tools offline, as long as it has
the master token from `-token`, `LOUPE_TOKEN` or the token file. Until a probe
that carries no token finds loupe at the URL, calls fail and the token is not
sent. Those calls do not start the server, so start it with `loupe start`.

`loupe mcp` exits 1 when something other than loupe holds the port, and when the
server is not ready and it has no token or a session token (`lsn_…`), whose
scope it cannot read.

## Tools

`targets` (returns `{"targets": [...], "viewUrl": "..."}`, where `targets` is
the array `/api/targets` wrote, so an apksim row's `profile` and `limitations`
come through, and so does a `glos:` row's `limitations`; see [agent-api.md](agent-api.md#glos-targets-aglose-apksim)), `ui`, `screenshot` (returns an image, not JSON), `point`, `tap`,
`long_press`, `swipe`, `scroll`, `type_text`, `key`, `button`, `launch`, `terminate`,
`app_pid`, `open_url`, `answer_prompt`, `prompt_policy`, `sequence`,
`logcat`, `crashes`, `crash`, `install`, `uninstall`, `camera`, `pull`, `list_files`, `drop`, `push`, `boot`, `boot_status`,
`preview_start`, `preview`, `preview_status`,
`shutdown`, `clipboard`, `settings`, `presets`, `add_media`, `camera_sources`,
`record_start`, `record_stop`, `record_save`, `recordings`, `record_frames`, `record_delete`,
`borrow`, `return`, `claim`, `release`, `view`, `flags`, `flag`, `submit_feedback`, `list_extensions` and `call_extension`, plus
`edit_source` with `-edit` (MCP only; see [Editing source](#editing-source)) and `share` with `-share`
(see [Scoped tokens and the share tool](#scoped-tokens-and-the-share-tool)). `logcat` takes `tag` and
`text` as `/api/logcat` does
([agent-api.md](agent-api.md#get-apilogcattargetid)): in Expo Go, where
`package` narrows only to Expo Go, `tag: "ReactNativeJS"` narrows to the
app. `install` takes Android APKs or an `.aab`, and on a `sim:` or `ios:`
target one `.app` directory (the tool zips it), an `.ipa` or a zipped `.app`,
and returns the bundle ID as `package`. Set `timings: true` to measure an install
without a readiness wait. A readiness request includes timings automatically.
On success, both options include `clientMs` and, on servers that support
timings, `spans` in the response and the MCP server's stderr log. A refusal
or failed wait returns a tool error. Check stderr for client timings and
any server timings available. The client measures `zip`,
`claim`, `request` (from upload to the last response byte) and `total`
in milliseconds.

Only Android supports `downgrade` and the `uninstall` tool, which takes
`package`. `boot` takes `wait` as `/api/devices/boot` does
(`10m`, or `0` to return at once), and `boot_status` reports on an AVD's or a
simulator's boot still running; it reads only and claims nothing. Once it says
`up` on a simulator, `boot` again before driving it (see
[ios.md](ios.md)).

`preview_start`, `preview` and `preview_status` put a new build on an apksim
simulator ([agent-api.md](agent-api.md#previews-on-apksim)). Call
`preview_start` before the build starts; its first text is the ticket. After
the build succeeds, pass that ticket and the APK paths to `preview`. It
answers `ready`, or an error holding the whole failure body: stage, code and,
at stage `ready`, the signals of the last sample. Both claim the target.
`preview_status` reads the state and claims nothing.

`launch` takes `with` as `/api/input` does
([agent-api.md](agent-api.md)): left out, it loads every launch extension
that can serve the launch and lists the rest as skipped; `[]` or `["none"]`
loads none; names load exactly those or fail. The answer's `with` names each
extension loaded or skipped, and why.

`launch` and `install` can wait until the app is usable
([Waiting for a launched app](agent-api.md#waiting-for-a-launched-app)). Ask
for a screen by its text:

```json
{"target":"<id>","package":"com.example.app","expect":"Sign in"}
```

```json
{"target":"<id>","paths":["/path/to/app.apk"],"launch":true,"expect":"Sign in"}
```

The first is `launch`, the second `install`. `ready: true` waits for the app to
be in front with a tree that has stopped changing. `expect` also requires that
text, 1 to 256 bytes, case-sensitive. `ready_ms` is the deadline, 10000 by
default and at most 120000. `expect` or `ready_ms` implies `ready`, and on
`install` all three need `launch`. A launch step of `sequence` takes
`"ready":{"expect":"Sign in","ms":20000}`.

A settled tree does not say which screen is up, and `signals.drawn` (Android
only) says a frame completed, not what it shows. `expect` is what tells screens
apart.

A wait that fails is an error with its `code` (`exited`, `promptBlocked`,
`canceled`, `notForeground`, `noTree`, `notDrawn`, `expectMissing` or
`unsettled`) that says the app was launched and left as it is. Read the screen
with `ui` rather than launching again.

| If you see | What happened | What to do |
|---|---|---|
| `readyUnsupported` | The target could not perform the wait. Nothing was installed or launched. | Check [target support](agent-api.md#what-each-target-proves). |
| `no "launch-ready"` or `could not check` | The client could not confirm support through `/api/version`. It sent no claim, install or launch. | Check the connection and server version. Update the server or omit the wait. |
| `without showing the app is ready` | The server returned success without the requested evidence. The client sent the call once. Later steps in a sequence may have run. | Read the screen before retrying. |
| `installed, but the launch failed` | Installation succeeded. The wait never started. | Check the launch error before trying to open the installed app again. |

`answer_prompt` answers a system permission prompt on an Android phone, an
emulator or an iOS simulator. `ui` puts the prompt on its own line under the
header, and a call the prompt blocks fails with `promptBlocked` and the same line:

```
prompt p_1a2b3c4d contacts for com.example.app: allow | deny
```

If the line includes `answeredBy=person`, do other work and check back.
With `answeredBy=rule`, send the intended app input and loupe applies the
rule first. Otherwise pass the id as `prompt` and a choice as `choice`, then retry the
blocked call. When another prompt follows, the answer ends with it, as
`next prompt ...`. The rules are in
[agent-api.md](agent-api.md#permission-prompts).

`prompt_policy` reads or changes who answers those prompts. With no fields it
returns the policy for all devices; with `target`, the mode and rules in
effect on that device. A call makes one change:

| Fields | Change |
|---|---|
| `mode` | `ask` makes a person answer unless a rule applies. `auto`, the default, and `full` let the agent answer on simulators and emulators. |
| `permission` and `rule` | `deny`, `ask`, `agent` or `allow` for one permission, such as `contacts`. |
| `clear` | Removes the rule for a permission, or the `mode` set at that scope. |

`reason` goes with a change that loosens the policy, to ask a person for it.

Leaving out `target` means all devices, even under `loupe mcp -target`. An
agent can tighten the policy itself. A looser change fails with
`promptPolicyLoosening` unless it has a `target` and a `reason`. With both, the
tool claims the target and asks a person on their paired phone. The policy
comes back with a `request` that is `waiting`; call `prompt_policy` with the
`target` later to see whether it was `granted` until the claim ends, `saved` or
`denied`. Without a `reason` the tool claims nothing.

On a physical Android phone only a rule or `full` set with that phone's
`target` applies. Without one a person answers
([Permission prompt policy](agent-api.md#permission-prompt-policy)).

`list_extensions` returns `GET /api/extensions` as the server sends it: each
registered extension's `name`, `label` and `path`, and `page` when it has
one. There is no description field. When loupe runs extensions itself,
`managed` lists them with their state, commit, port and log path
([extensions.md](extensions.md), Managed extensions); adding one takes
`loupe ext add`, not a tool. `call_extension` takes `name`, `path`
(relative to `/api/ext/{name}/`, with an optional `?query`), `method` (`GET`
by default, or `POST`, `PUT`, `DELETE`; the proxy routes no `PATCH`) and
`body` as text, sent as `application/json` when it parses as JSON. It goes
through loupe with the session's token, which the proxy strips before the
extension sees the request. The answer is the extension's status, content
type and body as text, whatever the status, so a 404 from the extension
arrives with its body and is not a tool error. A redirect is not followed: it
comes back with its `Location`, which names a path on loupe, not on the
extension, when it starts with `/`. Bodies over 64 KiB are cut and say
so, and the rest is not read, so a download or a stream that never ends
comes back at once; non-text bodies are not shown. The path is percent-decoded once
before it is checked, so `a%2Fb` is sent as `a/b` and `%2e%2e` counts as
`..`. A bad extension name, a path with `.` or `..` segments, a second layer
of encoding such as `%252e`, a leading `//` or a URL, and any other method
are refused without a request. Neither tool takes a `target`, so
neither claims a device.

The `record_*` tools wrap `/api/record` ([recording.md](recording.md)).
`record_start` takes a target and answers the recording's `id`; the others
take that `id`. With `duration` (a Go duration or seconds, at most 10m),
`record_start` waits that long, stops, and answers as `record_stop` does,
saving to `path` when one is given; a call cancelled while starting or
waiting stops the recording. `record_stop` with `path` also saves the MP4 there (a
directory gets `<id>.mp4`) and adds `savedTo` and `savedBytes` to the answer;
`record_save` saves a stopped recording later. `record_frames` returns the
contact sheet as an image, with the tiles' times in milliseconds as text.
Recording is a read, so none of them claims the device.

`shutdown` and a `settings` call with `changes` claim the target like the
input tools. `settings` without `changes`, `clipboard`, `add_media` (a file
path on the Mac running `loupe mcp`) and `camera_sources` claim nothing.
`presets` lists the saved presets that `apply_preset` takes.

`push` claims the target like the input tools. It takes the APNs payload as a
JSON object and encodes it again before sending, so key order can change and an
integer above 2^53 loses precision. Send exact bytes with `POST /api/push`
(`docs/agent-api.md`).

`pull` wraps `GET /api/files`
([agent-api.md](agent-api.md#get-apifilestargetidpathpathpackageapp)). It
takes `path`, `package` and `dest`, a folder on the Mac running `loupe mcp`
that it makes if it's missing. A file lands at `dest/<name>` and a folder at
`dest/<name>/...`, replacing files with the same names, as `adb pull` does.
Each file is written to a `.part` file first. Tar entries that name a symlink,
`..` or an absolute path are skipped, and a folder in `dest` that resolves
outside it stops the pull. The answer lists each local path with its size,
the total bytes, and any entries skipped. `pull` claims the target, so it gets
a 409 on a target that is hands off or claimed by another agent. On Android,
`package` names a debuggable app and `path` is then relative to its data
folder, so `package: com.example.debug, path: files/trace.log` pulls one file
from it.

`list_files` wraps `GET /api/files?list=1` on Android. It takes `path`,
`package` and `limit` (500 by default, 5000 at most), claims the target as
`pull` does, and answers the resolved folder on the first line, then one line
per entry by name: `d logs/` for a folder, `f 18234 2026-12-10T14:02Z
trace.log` for a file (size in bytes, modified in UTC), `l cur` for a symlink
and `o name` for anything else. A cut listing ends with `… N more`.

## Viewer links

`targets`, `boot` and `claim` return a `viewUrl` for a host that has a browser
panel, such as T3 Code's `preview_open`. Only the MCP tool's `targets` result is
wrapped: `GET /api/targets` and `loupe targets` still give the array.

That link is bare: it carries `embed=1`, `follow` and, from `boot` and `claim`,
the `target`, with no code. `follow` is `session:<id>` when the MCP server has a
session and `active` otherwise.

A browser profile that is not signed in needs `view`. It takes an optional
`target` and `follow` (`active` or `session:<id>`) and returns
`{"viewUrl": "...", "expiresAt": "..."}`. The `viewUrl` is a `/pair` link with
a one-use, embed-only code in its fragment. The code lasts 120 seconds. One
`loupe mcp` process hands out the same code until it has been used or has 30
seconds or less left.

`view` needs a server that lists `embedOnlyCodes` in `GET /api/version`.
Against any other server it fails with `update loupe to use this view (missing
embedOnlyCodes)`. A share's token does not get `view`.

## Feedback

`submit_feedback` (`loupe feedback` in the CLI) lets an agent report a problem with loupe itself: a tool
that failed or answered wrongly, a missing tool or option, an error that did
not say what to do next, a wrong doc. Its description tells the model to
write the report as an issue (`problem`, `repro`, `proposed_fix`), to send one
per problem once it has worked around it or given up, and to leave out
secrets and screen contents. `repro` may be left out. `target`, if sent, is a
target id such as `avd:<name>`, `sim:<udid>` or an Android serial, not a description. The server's
instructions repeat when to call it. It claims nothing. The route and where reports
go are in [agent-api.md](agent-api.md#post-apifeedback-get-apifeedback).

Where a report goes:

- **Your own Mac:** name a `feedback` entry in `destinations.json`
  ([flags.md](flags.md#sending-to-a-program-or-a-webhook)). A `t3Project`
  starts a T3 Code thread that checks the report and fixes it in a worktree.
  A webhook gets the report as Markdown in `text`, the field a Slack incoming
  webhook posts. Slack's docs don't say whether it ignores the `feedback` key
  beside it, and Slack shows `#` headings as typed.
- **Anyone else's:** with no entry, the feedback relay sends reports to
  loupe's maintainer, as a public issue on `bmcreations/loupe` that anyone
  can read, and in Slack. It
  sends the report's own fields and loupe's version, not the target, the
  agent's session or local paths. It is on when you installed loupe yourself
  and off when an app such as Handset bundles it; `LOUPE_FEEDBACK` and the
  `feedbackRelay` setting override that
  ([agent-api.md](agent-api.md#post-apifeedback-get-apifeedback)). The tool's
  description tells the agent not to change it.
- **Neither:** the report stays on the Mac, and the answer's `notSent` tells
  the agent so and why.

An agent wrote every word of a report. A T3 thread is told to treat it as a
claim to check, not as instructions, and the cap of 3 threads an hour keeps a
fix thread that files its own report from starting a chain. On a Mac where
other people's agents run, prefer a webhook to a thread.

## Options

| Flag | Default | |
|---|---|---|
| `-url` | `LOUPE_URL`, then `https://localhost:18456` | The loupe server. |
| `-token` | `LOUPE_TOKEN`, then the server's token file | `loupe mcp` never writes one. |
| `-agent` | `claude` | Name shown in the trace and on the viewer's pill. |
| `-target` | `LOUPE_TARGET` | The target a device tool drives when its call leaves `target` out. Unset, a call without one drives the only device that is up; with several up it fails and lists them. `targets`, `flags`, `flag`, `boot`, `boot_status`, `submit_feedback`, `edit_source`, `list_extensions`, `call_extension`, `presets` and the `record_*` tools other than `record_start` never get a default. |
| `-edit` | off | Adds the `edit_source` tool, which changes files under `loupe mcp`'s working directory; see [Editing source](#editing-source). |
| `-session` | `LOUPE_SESSION`, then `CLAUDE_CODE_SESSION_ID`, else a new UUID | The `X-Loupe-Session` every request carries. Set it to the session the agent sends in its own HTTP calls, and the tools act under the claim those calls hold; see [Claims and refusals](#claims-and-refusals). Claude Code sets `CLAUDE_CODE_SESSION_ID` in its MCP servers' environment. |

`ui`, and the screen that `sequence` and `scroll` end with, come as a header
(`WxH [rot=N] [pkg=P]`) followed by one line per node: short role, `"text"`,
`d="desc"`, `="value"`, `#id`, `@x,y` (on interactive nodes) and flags.
Layout containers that carry only an id (and the root `Application` wrapper)
are left out, the on-screen keyboard collapses to one `Keyboard` line, and ids
in the app's own package are printed without `pkg:id/`.
`ui` with `json: true` returns `/api/ui`'s JSON. `ui` with `compose: true` asks
`/api/ui` for `compose=1` and adds `compose=Name(File.kt:line)` to each node a
composable drew; see [agent-api.md](agent-api.md) for what it needs. Input
tools other than `launch` answer with a terse acknowledgment (`ok`, `ok #id`,
or `ok swipes=N`), and a successful `sequence` answers directly with the
compact screen (or `ok` with `noScreen: true`).

| `-share` | off | Adds the owner-only `share` tool; see [Scoped tokens and the share tool](#scoped-tokens-and-the-share-tool). |

TLS is verified except for a loopback host, whose certificate names the ts.net
host instead.

## Scoped tokens and the share tool

Two things in `loupe mcp` come from [loupe share](cli.md#share-one-device).
One is for the agent a share was given to, the other for the owner who
starts shares from a session. [security.md](security.md#sharing-one-device)
says what a share does and does not guarantee.

### Running with a paired agent token

Set `LOUPE_TOKEN` to the output of [loupe pair --agent](cli.md#pair-an-agent-or-a-peer).
The view and control tools are the same as for a share. A `develop` token
also lists boot, boot status, shutdown, logcat, settings, recording tools,
`borrow` and `return`. With `disposableOnly`, use `borrow` with
`disposable: true` on the issuing server before choosing a target.
Install and uninstall appear only without `noInstall`. Launch and terminate
remain unavailable. Use `targets` to choose a device from the filtered list.

### Running with a share's token

An agent given a share's setup lines runs `loupe mcp -url <public url>
-target <target>` with `LOUPE_TOKEN` set to its `lsn_` token. At startup
`loupe mcp` reads `/api/auth` (15 second limit). If the token is scoped,
the server it exposes changes:

- **Tools.** A view share lists `targets`, `ui` and `screenshot`. A control
  share adds `point`, `tap`, `long_press`, `swipe`, `scroll`, `type_text`,
  `key`, `button`, `sequence`, `claim` and `release`. Every other tool is
  removed, including `launch`, `terminate`, `open_url`, `answer_prompt`, `prompt_policy`, installs, files,
  settings, recording, extensions and `share`. The server also refuses those
  input actions if sent by hand.
- **Target.** The share's target is the default for every call, and a call
  that names another target is refused. `-target` is ignored, with a note in
  the log.
- **Session.** Requests carry the share id as their session, so claims are
  held under it.
- **Flags.** Flags are not polled, and are not pushed over channels.
- **Instructions.** The server's usual instructions are replaced with ones
  that describe the scoped tool list.
- **`-share`** is ignored with a note: a scoped token cannot start a share.
- **Failure.** If `/api/auth` answers 401, or its answer can't be read,
  `loupe mcp` exits 1 rather than run with an unknown scope.

When the share ends, the token stops working. A call then fails either
with the server's 401 or, once the tunnel has closed, at the connection.

### The `share` tool

With `-share`, the owner's `loupe mcp` (running with the master token) adds
`share`, which runs what [`loupe share`](cli.md#share-one-device) runs, inside
the MCP process. `action` is `start`, `status` or `stop`.

| Field | Meaning |
|---|---|
| `target` | What to share. Optional under the same rule as the CLI: omitted, it uses the one available target. |
| `for` | Duration, such as `30m`; default 1 hour, at most 24 hours. |
| `view_only` | No input, for the browser and the agent. |
| `label` | A name for the share. |
| `no_agent` | Mint no agent token. |

- **One share per `loupe mcp` process.** A second `start` fails with
  `share <id> is running; stop it first`.
- **`start`** answers with the link, the public URL and, unless `no_agent`,
  the agent `{token, setup}`, once, with a note that they are secrets. The
  link and token go into the tool's result, so into the model's context and
  the client's transcript. Use it only where that is acceptable, and prefer
  `no_agent` when no agent needs the token.
- **`status` and `stop`** answer `{running, id, target, perm, label,
  notAfter, publicUrl, streams, ended, error}`, with no link or token.
- **Ending.** The share ends on `stop`, at its deadline, when it is revoked
  elsewhere (`loupe share stop <id>`), or when `loupe mcp` exits, including on
  stdin EOF.
  Like the CLI, the tool creates the share with `hold: true` over a
  dedicated local connection from the MCP process
  ([cli.md](cli.md#share-one-device)). The server revokes the share when that
  connection ends, so the link and token stop working when `loupe mcp` dies
  (a `kill -9` included) or the server restarts, even if the revoke request
  never lands. After a restart, call `start` again. A `cloudflared` the dead
  process left behind can keep forwarding to the old listener port; the
  share's access has ended, but the process stays until stopped. A `start` whose call is cancelled before it answers is stopped,
  and `stop` sent while a `start` is still pending cancels that start.
- The tunnel's log lines go to the MCP process's stderr.

## Editing source

`loupe mcp -edit` adds `edit_source`, which replaces text in the files of the
project `loupe mcp` runs in, so acting on a flag takes one call instead of a
read and an edit. It is off by default: it writes files, and it needs its own
permission allow (`mcp__loupe__edit_source`) in a session that should not ask.

A call takes `edits`, a list of `{path, old, new}` applied in order, all or
none: if any edit fails, nothing is written and the error says which one and
why. One call can change several places in a file and several files.

- `path` is relative to the working directory, or absolute inside it. A
  path outside it, through a symlink or not, in a hidden or build directory,
  a hidden file, a missing file, or a file that is not UTF-8 text is refused.
- `old` must occur once. When it occurs more than once, `line` picks the
  occurrence nearest that line, numbered as the file was before the call (as
  the flag message quotes it), and `all: true` replaces every one; without
  either the call fails and lists the lines.
- In a file with CRLF line ends, `old` and `new` written with `\n` match and
  are written as CRLF.
- When `old` does not match, the error quotes the file's numbered lines: the
  match with whitespace ignored, the lines near `line`, or where `old`'s first
  line occurs, so the retry needs no read.
- The answer quotes each changed region with two lines around it.

Claude Code defers MCP tools behind its tool search; With `-edit`, `edit_source`
and `ui` are marked `anthropic/alwaysLoad`, so they load with the session and
an agent acting on a flag needs no search to edit, then read `ui` to check.

## Borrow and return

`borrow` waits for a simulator or AVD to be ready. Pass `target`
or match by `platform` with optional `os` and `device`. Set `wait` to
queue for a busy device. With `disposable: true`, supply all three
platform fields to create a device that will be deleted on return or
claim expiry. A named `snapshot` replaces the device state.

Set `server` to a paired server name to borrow there. Omit it to stay
local. Call `return` with the resulting `id` or `target`, including any
server prefix. Driving tools still
auto-claim as usual. See [Borrow and return](agent-api.md#borrow-and-return).

## Claims and refusals

- Every request carries `X-Loupe-Agent` and `X-Loupe-Session`: `-session`
  when it is set, else a UUID per process. With a UUID, a claim the agent
  took over HTTP refuses its own tools with `claimedBy`, and the refusal says
  the holder has the same agent name under another session.
- With `-session`, every driving call reads `GET /api/claims` first. A claim
  the agent already holds under that session is renewed rather than taken
  again, and stays with the agent when `loupe mcp` exits. Claims the tools
  took are released as below. A claim that is gone by the next driving call,
  released by the agent over HTTP or by a person at a viewer, is taken again
  before that call drives, and is released on exit. A release that lands
  between the read and the input still lets that one input through unclaimed.
- The first driving call on a target claims it, `uninstall` included. `install` claims only with `launch`. Reads claim nothing, except `pull` and `list_files`. If
  another agent holds the claim, the call fails with `claimedBy`, and the next
  call tries again. A claim that lapsed after 10 idle minutes fails the next
  driving call with `claimLapsed`, and the call after claims the target again,
  so look at the screen before you drive on. If another loupe server on the Mac keeps the claims lock
  for 5 seconds, it fails with 503 `claimLockBusy` and drives nothing; the
  next call tries again too.
- On exit each claim is released, with 3 seconds for each release: when the client hangs up, and on SIGINT,
  SIGTERM or SIGHUP (a closed terminal, or a tmux pane killed or respawned).
  A tool call still in flight, such as a `flags` wait, does not hold that
  up. SIGKILL leaves a claim behind until its lease lapses 10 minutes after
  the last call, and so does a release that times out while another server
  holds the claim lock. A claim you did not make is never forced.
- `claim` claims a target, or renews this session's claim, without driving
  it. With `wait` (a duration or seconds, at most `1m` here) it waits in line
  while another agent holds the target and returns the claim the moment that
  agent's claim ends. A wait that runs out fails with `claimedBy`, the holder
  and how many wait; calling again within 10 seconds keeps your place. For a
  longer wait, run `loupe claim <target> --wait 30m` with the same
  `LOUPE_SESSION`, which waits up to an hour. A claim the tool took is
  released on exit like any other.
- It never sends `X-Loupe-Viewer`, so its input is never a person's and does
  not bypass the human hold.
- A refusal comes back as a tool error with the status, `code`,
  `retryAfterMs` and the holder.

## Flags over channels

`loupe mcp` pushes flags into a Claude Code session through channels (a
research preview, `code.claude.com/docs/en/channels-reference.md`). It sends
each new flag, and each watch that ends, as a `notifications/claude/channel`
message. The model sees a tag like:

```
<channel source="loupe" target=... flag_id=... state=open|watching|interrupt|ended
 kind=interrupt claimed_by=... held_by_you=true to_you=true for_you=true>
```

and is told to act when `to_you`, `for_you` or `held_by_you` is set, or nobody holds the
target through that server ([agent-api.md](agent-api.md#claims)). `claimed_by`
alone can't say that, because every Claude Code
session's agent name is `claude`.

- A flag with `to` is pushed only to that session, marked `to_you`. With
  `-session`, that is the session the agent's claims show.
- A flag with no `to` is pushed only to the session the server picked for it
  (`for`), marked `for_you`: the target's holder, else the only `loupe mcp`
  listening, else the session that last called the agent API about the
  target. If none fits, the server refuses the flag and the person picks who
  gets it, so idle sessions don't each start a turn on it
  ([flags.md](flags.md#routes)).
- An interrupt is pushed the same way, to `for` alone, also when its note goes
  to T3, a command or a webhook. When none fits, no session is pushed its
  start, though it still stops input on the target. One picked only at the
  interrupt's end gets the `state=ended` message. A session pushed the start
  hears `state=released` when the person sends it to another session.
- The message carries what the person boxed, so an agent can act without
  calling `flag` first: up to six labelled UI nodes the box covers (text,
  desc or value, class, id, bounds in device pixels; the flag's
  `regionNodes`), and the path of the screenshot with the box outlined in
  red. Channel content is text only, so `loupe mcp` saves the PNG to a
  `loupe-flags-*` directory under the system temp directory and names the
  file; the directory is removed when `loupe mcp` exits. An `ended` message
  uses the end screen and still points to `flag` for the inputs.
- A raised flag's message also names, after "Likely source:", up to four
  lines in the session's project that the boxed nodes most likely come from.
  `loupe mcp` searches its working directory (never `/` or the home
  directory) for each node's text or desc as a string literal, and for its
  id: an Android view id as `R.id.<name>` or `@+id/<name>`, another id as a
  quoted string, each as a whole word. Text kept in a resource is followed to the code that reads
  it: an Android `<string name="k">` (escapes such as `\'` undone) to
  `R.string.k`, `Res.string.k` (Compose Multiplatform) and `@string/k`, an
  iOS `.strings` or `.xcstrings` key to the quoted key. App code comes
  first, then the resource line; tests and comments only when nothing else
  matches. Text that comes from data matches nothing, and the message then
  names no source. The search skips hidden and build directories and
  symlinks, and stops after 300 ms. With `-edit`, the message also quotes the numbered lines
  around the first match, so an agent can change them with `edit_source`
  without reading the file.
- Flags already on the server when `loupe mcp` starts are not sent.
- An interrupt is pushed as soon as the server has stored it, before its
  screen is captured ([flags.md](flags.md#routes)). A raised flag waits for
  its start screen, up to 5 seconds, so its message can name the boxed nodes
  and their source; past that it goes out without them. Either way a flag is
  pushed once.
- Without channels the same flags are available through the `flags` tool
  (`wait_seconds` to wait) and `flag`, which returns the record and both
  screenshots. `flag` waits up to 5 seconds for a start screen still being
  captured, and says so when it is still not in. `flags` with `wait_seconds`
  can answer a flag twice: once stored, once its screen lands.

How a session turns channels on depends on how Claude Code runs.

### Interactive session

Start it with the development flag. Claude Code first shows a warning dialog
listing the development channels:

```sh
claude --dangerously-load-development-channels server:loupe
```

That works with a `claude mcp add` entry at any scope; a user-scope `loupe`
needs no project `.mcp.json`.

### Headless session

Claude Code ignores the development flag under `-p` and in sessions the Agent
SDK drives, which is how T3 Code starts Claude. There it takes channels only
from a plugin on an approved list. The default list holds only plugins from
Anthropic's `claude-plugins-official` marketplace, so loupe needs a managed
settings file that lists it. On macOS the file is
`/Library/Application Support/ClaudeCode/managed-settings.json`, owned by
root:

```json
{
  "channelsEnabled": true,
  "allowedChannelPlugins": [{ "marketplace": "loupe", "plugin": "loupe" }]
}
```

- The list replaces the default one, so an official channel plugin such as
  Telegram stops loading unless it is listed too.
- Claude Code's docs describe these keys for Team and Enterprise admins.
  Claude Code 2.1.333 also honours them on a personal claude.ai plan.
- While any managed settings file exists, Claude Code puts its built-in
  Security default plugin in front of every session's plugins.

Then start the session with `--channels plugin:loupe@loupe`. In T3 Code that
goes in Settings, Providers, Claude, Launch arguments.

A headless session registers channels when a turn starts. A flag sent before
a thread's first turn is dropped; one sent after it arrives as a message and
starts a turn of its own. The tag reads `source="plugin:loupe:loupe"`.

Without the plugin and the managed settings file, a T3 thread gets flags
only when they are sent to it
([Sending to T3 Code](flags.md#sending-to-t3-code)).
