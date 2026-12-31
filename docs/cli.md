# CLI

`loupe <command>` drives a running loupe server from a shell or a script:

```sh
loupe targets
loupe ui avd:Pixel_10 --interactive
loupe tap avd:Pixel_10 540 1200
loupe tap avd:Pixel_10 --text "Sign in"
loupe type avd:Pixel_10 "hello"
loupe screenshot avd:Pixel_10 -o shot.png
loupe release avd:Pixel_10
```

`loupe help` lists every command, and `loupe <command> -h` describes one
and its fields. The answer is on stdout (compact text for `ui`, `sequence` and
input commands other than `launch`, a bare URL for `view` and `start`, JSON for
everything else and `ui --json`). An error goes to
stderr with the server's code (`humanHeld`, `claimedBy`, `handsOff`, `promptBlocked`) and
exit status 1; bad arguments exit 2. A note about the answer, such as
`logcat` saying it cut a dump, also goes to stderr, so piped output holds
only the answer.

## Commands are the MCP tools

Each command runs a tool from `loupe mcp`, so the two share schemas, the
claim before input, and requests. Routes, parameters and errors are in
[agent-api.md](agent-api.md); the tools are in [mcp.md](mcp.md).

| Command | Tool | Positional |
|---|---|---|
| `targets` | `targets` | |
| `ui` | `ui` | target |
| `screenshot` | `screenshot` | target |
| `point` | `point` | target x y |
| `tap` | `tap` | target [x y] |
| `long-press` | `long_press` | target [x y] |
| `swipe` | `swipe` | target x y x2 y2 |
| `scroll` | `scroll` | target direction |
| `type` | `type_text` | target text |
| `key` | `key` | target keycode, `-modifiers` optional |
| `button` | `button` | target button |
| `launch` | `launch` | target package |
| `terminate` | `terminate` | target package |
| `app-pid` | `app_pid` | target package |
| `open` | `open_url` | target url |
| `answer` | `answer_prompt` | target prompt choice |
| `prompt-policy` | `prompt_policy` | [target], one of `--mode`, `--permission` with `--rule`, or `--clear` to change it, and `--reason` to ask for a looser one |
| `sequence` | `sequence` | target steps |
| `logcat`, `crashes` | `logcat`, `crashes` | target |
| `crash` | `crash` | target id |
| `install` | `install` | target path... |
| `uninstall` | `uninstall` | target package |
| `camera` | `camera` | target path |
| `pull` | `pull` | target path dest |
| `ls` | `list_files` | target [path], `-package` and `-limit` optional |
| `drop` | `drop` | target x y path |
| `push` | `push` | target package payload |
| `borrow`, `return` | `borrow`, `return` | optional target for borrow, target or borrow id for return |
| `boot`, `claim`, `release` | `boot`, `claim`, `release` | target |
| `boot-status` | `boot_status` | target |
| `view` | `view` | |
| `preview-start`, `preview-status` | `preview_start`, `preview_status` | target |
| `preview` | `preview` | target path..., `--ticket` required |
| `preset` | `apply_preset` | target name |
| `flags` | `flags` | |
| `flag` | `flag` | id |
| `feedback` | `submit_feedback` | title |
| `ext list` | `list_extensions` | |
| `ext call` | `call_extension` | name [path] |
| `record start` | `record_start` | target [--duration] [--path] |
| `record stop` | `record_stop` | id [path] |
| `record save` | `record_save` | id path |
| `record list` | `recordings` | [id] |
| `record frames` | `record_frames` | id |
| `record delete` | `record_delete` | id |
| `shutdown` | `shutdown` | target |
| `clipboard` | `clipboard` | target [text] |
| `settings` | `settings` | target |
| `presets` | `presets` | |
| `media` | `add_media` | target path |
| `camera-sources` | `camera_sources` | target |

Any other field is a flag: `-ms 300` on `swipe`, `-until edge` on `scroll`, `--interactive` and `--compose` on `ui`,
`-launch` and `-downgrade` on `install` (`-downgrade` is Android only), `-tag ReactNativeJS` and `-text "sent"` on `logcat`. Values are converted by the type in the tool's
schema. A negative number is an argument, not a flag, and `--` ends flags,
for text that starts with a dash. A list field takes its flag once per item:
`-with a -with b` on `launch` loads exactly those launch extensions, and
`-with none` loads none. Without `-with`, a launch carries every launch
extension that can serve it.

`tap` takes a point, or names a node with `--text`, `--id` or `--desc`
(plus `--contains`, `--textOnly`, `--index`, `--waitMs`) and leaves the point
out. `--text` also finds a Flutter or React Native label on Android, which
sits in `desc`, unless `--textOnly` is set; Tap by selector in
[agent-api.md](agent-api.md) has the rule. Giving `x`
without `y` is still an error.

`prompt-policy` prints who answers permission prompts, or changes it. Without
a target it covers all devices:

```sh
loupe prompt-policy
loupe prompt-policy --mode ask
loupe prompt-policy avd:Pixel_10 --permission contacts --rule deny
```

On its own it can only tighten the policy. Going back, from `ask` to `auto` for
example, takes a person. With a target and a reason it claims the device and
asks one on their paired phone:

```sh
loupe prompt-policy avd:Pixel_10 --mode auto --reason "12 prompts in the onboarding test"
loupe prompt-policy avd:Pixel_10
```

The first prints the policy with a `request` that is `waiting`. The second
shows whether it was `granted`, `saved` or `denied`. A grant ends with the claim, on
`loupe release` or after 10 minutes without a call. The modes, rules and
requests are in [agent-api.md](agent-api.md#permission-prompt-policy).

`install` on a simulator or an iPhone takes the built `.app` directory and
zips it before the upload, or an `.ipa`:

```sh
loupe install "sim:<udid>" build/Demo.app -launch
```

To measure installation without launching the app, run
`loupe install "$ID" app.apk --timings`. On success, `clientMs` reports
the time spent preparing and sending the build. A server that supports
[install timings](agent-api.md#post-apiinstalltargetid) also returns `spans` for the work it did.
An install with a readiness wait includes these timings automatically.

Add `--expect` to `launch`, or to `install --launch`, to wait until the app is
in front, its tree has stopped changing and the tree holds your text:

```sh
loupe launch "$ID" com.example.app --expect "Sign in"
loupe install "$ID" app.apk --launch --expect "Sign in"
```

| Flag | Effect | Default |
|---|---|---|
| `--ready` | Wait for the app. | no wait |
| `--expect TEXT` | Also require the text, 1 to 256 bytes, case-sensitive. Implies `--ready`. | none |
| `--ready_ms N` | Deadline in milliseconds, at most 120000. Implies `--ready`. | 10000 |

On `install`, all three need `--launch`. An empty `--expect` and `--ready_ms 0`
count as not set. A success prints the answer with `ready` in it and exits 0:

```
{"ok":true,"pid":4242,"ready":{"readiness":"text","signals":{"alive":true,"foreground":true,"tree":true,"settled":true,"text":true},"samples":6,"tookMs":255,"foregroundMs":0,"settledMs":255,"expectMs":0}}
```

A wait that fails prints the status and `code` and exits 1. The app stays
launched, so read the screen (`loupe ui "$ID"`) rather than launching again:

```
504: the app held still, but its tree never held the expected text (code expectMissing)
the app was launched and left as it is
```

| If you see | What happened | What to do |
|---|---|---|
| `readyUnsupported` | The target could not perform the wait. Nothing was installed or launched. | Check [target support](agent-api.md#what-each-target-proves). |
| `no "launch-ready"` or `could not check` | The client could not confirm support through `/api/version`. It sent no claim, install or launch. | Check the connection and server version. Update the server or omit the wait. |
| `without showing the app is ready` | The server returned success without the requested evidence. The client sent the call once. Later steps in a sequence may have run. | Read the screen before retrying. |
| `installed, but the launch failed` | Installation succeeded. The wait never started. | Check the launch error before trying to open the installed app again. |

A `sequence` launch step takes `"ready":{"expect":"Sign in","ms":20000}`. What
each target can tell, and every code, is in
[Waiting for a launched app](agent-api.md#waiting-for-a-launched-app).

A flag whose field is a node match, `--expect` on `tap` and `--find` on
`scroll`, takes it as JSON, inline, `-` for stdin or `@path`:

```sh
loupe tap avd:Pixel_10 540 1200 --expect '{"text":"Cancel"}'
```

`sequence` takes its steps as one JSON array of `/api/input` bodies, inline,
`-` for stdin, or `@path` for a file:

```sh
loupe sequence avd:Pixel_10 @signin.json
echo '[{"action":"tap","match":{"text":"Email"}},{"action":"text","text":"a@b.co"}]' |
  loupe sequence avd:Pixel_10 -
```

`boot` takes `--wait` as `/api/devices/boot` does: `loupe boot avd:Pixel_10
--wait 10m` waits up to ten minutes, and `--wait 0` returns at once. `loupe
boot-status avd:Pixel_10` or `loupe boot-status sim:<udid>` reports on a boot
still running.

`preview-start`, `preview` and `preview-status` put a new build on a Google
apksim simulator (`apksim:`, not the aglose `glos:` rows, which take no
install or preview) ([agent-api.md](agent-api.md#previews-on-apksim)). Take the ticket
before the build starts and post the APK only when the build succeeded:

```sh
ticket=$(loupe preview-start apksim:demo) &&
./gradlew :app:assembleDebug &&
loupe preview apksim:demo app/build/outputs/apk/debug/app-debug.apk --ticket "$ticket"
```

`preview-start` prints the ticket alone on stdout and its note on stderr. A
ticket taken after the build outranks builds that started later, and nothing
catches that. `preview` exits 1 with the failure's body on stderr unless the
build reached `ready`. Add `--expect "<text>"` when a given screen has to be up
before it counts. `preview-status apksim:demo --seq <n> --wait 25s` waits for
the state to change.

`targets` prints the array `/api/targets` returns. The `targets` MCP tool wraps
that array next to a `viewUrl` ([mcp.md](mcp.md#viewer-links)); the command
drops the wrapper, so a filter reads the array:

```sh
loupe targets | jq -r '.[].id'
```

`boot` and `claim` add a `viewUrl` to their answer.

`view` prints a one-use sign-in link to the embedded view, good for two
minutes, and `-open` opens it in the default browser without printing it:

```sh
loupe view -target avd:Pixel_10
loupe view -follow active -open
```

`-follow` is `active` or `session:<id>`; left out, it follows `-session` when
there is one. It needs a server with `embedOnlyCodes`.

`ext list` and `ext call` are two-word commands. `loupe ext call slipway
builds/run -method POST -body '{"ref":"main"}'` calls `/api/ext/slipway/builds/run`
with the CLI's token and prints the extension's status, content type and body.
The answer is on stdout whatever the status. `ext call` exits 1 when the
status is 400 or more, which includes loupe's own 401 for a bad token, 404 for
a name that isn't registered and 502 for an extension that isn't answering. A
redirect exits 0. `ext call` also sends the directory it runs in as
`X-Loupe-Cwd`, so an extension can resolve a relative path the way the shell
would. `call_extension` in `loupe mcp` sends none: its directory is wherever
the MCP server was started, not the agent's.

`screenshot` writes the PNG to `-o`, or to stdout when stdout is a pipe. On
a terminal without `-o` it refuses rather than print binary. `record frames`
does the same with its contact sheet, and prints the tiles' times to stderr.

A recording is started and stopped by id:

```sh
id=$(loupe record start avd:Pixel_10 | jq -r .id)
# ... drive the device ...
loupe record stop "$id" ./out          # stops, then saves ./out/<id>.mp4
loupe record frames "$id" --from 2s --to 4s --fps 5 -o sheet.jpg
```

To record for a fixed time in one command, pass `--duration`. It waits that
long (at most 10m), stops, and prints what `record stop` prints; `--path`
saves the MP4 too. Ctrl-C stops the recording.

```sh
loupe record start avd:Pixel_10 --duration 10s --path ./out
```

`record stop` with no path only stops; `record save <id> <path>` downloads
later. `clipboard avd:Pixel_10` reads the clipboard and `clipboard avd:Pixel_10
hello --paste` sets it and pastes. `settings avd:Pixel_10` reads the settings,
and `--changes '{"darkMode":true}'` writes them under a claim.

## Start the server

```sh
loupe start                               # https://localhost:18456
loupe start -url http://127.0.0.1:18500 -wait 40s
```

`loupe start` prints the URL a loopback server answers at, starting one if the
first connection is refused. `loupe mcp`, the commands above, `pair`, `sessions`,
`share` and `ext add`/`remove` do the same before they talk to a loopback
server. A remote URL never starts anything.

For port 18456 it tries the `dev.bmcreations.loupe` launchd job (macOS), then
the Homebrew service. Otherwise, and for any other port, it runs `loupe -addr
127.0.0.1:<port>` in the background (the URL's own address when it names an
IP), logging to `~/Library/Logs/loupe/autostart.log`. It then waits up to
`-wait` (default `20s`) for `/healthz` and checks the token against
`/api/version`. The background server does not get `LOUPE_TOKEN`; it uses the
token file, so a different `LOUPE_TOKEN` or `-token` fails that check.

A server is ready when `/healthz` answers `ok`. loupe asks over https, then over
http if the listener answers in plain HTTP, and sends no token with the probe. A
timeout, a dropped connection or a 5xx is retried until the deadline. Any other
answer is reported at once as `port <n> is held by something that is not
loupe`. The commands and `loupe mcp`, but not `loupe start`, also accept a
server behind a proxy that hides `/healthz`, if `/api/auth` answers the way
loupe does.

`LOUPE_AUTOSTART=0` stops loupe from starting a server: with none running, a
command fails. Windows cannot start one; a server that is already running
works.

## Adding an extension

`ext add` and `ext remove` aren't MCP tools. They have loupe fetch, build
and run an extension as its child, and stop and delete it:

```sh
loupe ext add liveswap                            # from loupe's index, at its pin
loupe ext add liveswap -ref main                  # a branch, tag or commit instead
loupe ext add -url https://github.com/you/stub    # a repo the index doesn't list
loupe ext remove liveswap
```

The name can come before or after the flags. `add` sends `JAVA_HOME`,
`ANDROID_HOME`, `ANDROID_SDK_ROOT`, `ANDROID_NDK_HOME` and `PATH` from the
shell, the ones that are set, for the build and the extension to run with.
A first `add` fetches and builds before it answers, so both commands wait up
to 10 minutes.

stdout gets the extension's status as JSON: state, commit, port and log
path. stderr gets `log: <path>`, and for an extension the index doesn't
list, `not an official extension: <url> at <commit>. It runs on this Mac
with loupe's token.` An error goes to stderr with exit status 1, and bad
arguments exit 2.

Both take `-server`/`LOUPE_URL` and `-token`/`LOUPE_TOKEN` as below, but
the token has to be the master token, sent from this Mac: loupe refuses a
paired session's token, any other host, and every caller while it runs
with `-no-auth`. Managed extensions in
[extensions.md](extensions.md) has what loupe does with one.

## Check an install

`loupe setup` checks what a new install needs, on the Mac loupe runs on, and
offers to fix what is missing. It is not an MCP tool.

```
$ loupe setup
✓ Service       running on http://localhost:18456
✓ Android       adb and the android CLI found
✗ iOS           simcap is not installed
                Restarting loupe ends any open stream.
                Runs: brew install --HEAD bmcreations/tap/simcap
                      brew services restart loupe
                Install it now? [y/N]
```

| Row | Passes when | Offers |
|---|---|---|
| Service | loupe answers at `-url` and takes the token | `brew services start loupe`, when the formula is installed |
| Android | the server finds `adb` | the server's own install of the android CLI and adb (`POST /api/android/cli`) |
| iOS | the server runs simcap | simcap from Homebrew, when Xcode is installed, and a restart of loupe's Homebrew service |
| Claude Code | the loupe plugin is enabled, or `claude mcp add` has a `loupe` entry | the plugin ([mcp.md](mcp.md#setup)) |

Nothing is installed without a yes. Enter means yes for starting the service
and connecting Claude Code, and no for everything else. When the checks are
done it opens loupe in the browser, signed in with a one-use code
([security.md](security.md#pairing-and-sessions)); `loupe sessions` lists that
session as `loupe setup`. A browser that was already signed in keeps the
session it had. A server that supports pairing but has no `/pair` page, or one
whose session store didn't load, gets the token in the URL instead. Running it again skips
what is already there.

`-check` changes nothing and opens nothing: it lists the rows and the command
that would fix each one. So does running without a terminal. Both ways it exits
0 when the service answers and Android or iOS works, and 1 otherwise. Bad
arguments exit 2, as does a `-url` that is not a loopback address. `-token` is
the master token, as for `loupe pair`.

## Guess where a node is drawn

`likely-source` searches the current directory for the lines that likely draw
one UI node. It reads the node from stdin, talks to no server and needs no
token:

```sh
echo '{"id":"","text":"Tap me","desc":"","parentId":""}' | loupe likely-source
```

```json
{"hits":[{"file":"App.swift","line":20,"why":"\"Tap me\""}],"partial":false}
```

`id`, `text` and `desc` are the node's, as `ui` reports them, and at least one
must be set. `parentId`, the nearest ancestor's id, only orders the hits. Each
field is at most 2048 bytes. The answer lists up to four lines, with paths
relative to the current directory; `partial` is true when there were more, or
the search ran out of its 300 ms or its file limit. No hits is exit status 0,
and input it cannot read is exit status 2. It searches as `loupe mcp` does for
a flag ([mcp.md](mcp.md)), so it refuses `/` and the home directory.

A hit is a guess. It names a line that holds the node's identifier or words,
not the line that built the view: text that comes from data matches nothing,
and two views with the same words both match. The VS Code extension runs this
command for its **Find likely source** button.

## Pair an agent or a peer

```sh
loupe pair --agent --target avd:Pixel_7 --perm develop --no-install --ttl 8h
loupe pair --peer --prefix avd:Handset_ --perm view --label lab
loupe pair --agent --prefix sim: --perm develop --disposable-only --no-install
```

`--agent` prints a bearer token for `LOUPE_TOKEN`. `--peer` prints a one-use
code to [add the server to a hub](remote-targets.md#adding-a-server).
A scoped peer cannot relay Handset sensors. Both commands require the master
token and stop before minting if the server lacks `scoped-tokens`.

The last example starts with an empty device list. Use the token with
[`loupe borrow --disposable`](#borrow-a-device) to create a simulator,
then `loupe return` to delete it. For an AVD use `--prefix avd:`.
`--disposable-only` requires `develop` and the `scoped-disposable` capability.

Repeat `--target` and `--prefix` to combine devices. Choose `view`,
`control` or `develop` and give `--ttl` in whole seconds or longer, up to
`720h`. Defaults are `24h` for agents and `720h` for peers. Use
`loupe sessions revoke <id>` to end access early.
[Scoped pairing](agent-api.md#scoped-pairing) lists what each permission grants.

Without `--agent` or `--peer`, `--target` only suggests a device to open.
An ordinary pairing still grants access to all devices.

## Share one device

`loupe share` gives a person a browser link to one device on this Mac, and
an agent a scoped token for it. It is not an MCP tool; the MCP side is the
owner-only `share` tool in [mcp.md](mcp.md#scoped-tokens-and-the-share-tool).
What a share does and does not guarantee is in
[security.md](security.md#sharing-one-device).

```sh
loupe share avd:Pixel_10                  # control, for 1 hour
loupe share sim:<udid> -for 30m -label "design review"
loupe share avd:Pixel_10 -view-only       # screen only, for the browser and the agent
loupe share avd:Pixel_10 -no-agent        # browser link only
loupe share stop                          # the one live share
loupe share stop shr_…                    # a named one
```

It needs `cloudflared` on `PATH` and runs in the foreground until the share
ends. It must run on the Mac the server runs on: a non-loopback `-url` is
refused. Only this server's own targets that are available can be shared,
not a peer's. With no target named it uses the one available target; with
none or several it exits 2 and lists `loupe share <id>` choices, as it does
for a named target that isn't available.

| Flag | Meaning |
|---|---|
| `-for` | How long the share lasts. Whole seconds from `1s` to `24h`; default `1h`. |
| `-view-only` | No input, for the browser and the agent. Default is control. |
| `-label` | A name for the share, shown in `loupe sessions`. |
| `-png` | Also write the link's QR code to this file. |
| `-no-agent` | Mint no agent token. |
| `-url`, `-token` | The server and the master token, as for `loupe pair`. |

It prints the share id, label, target, permission and end time, then:

```text
link:    <public url>/share#code=<code>
agent:   export LOUPE_TOKEN=lsn_…        # shown once
         loupe mcp -url <public url> -target <target>
revoke:  Ctrl-C, or loupe share stop <id>
```

plus a QR code for the link, and a `curl` line for the agent that calls
`/api/ui` with `$LOUPE_TOKEN` (the agent lines are left out with
`-no-agent`). The link's code works once; the agent token is shown only
here. Treat both as secrets: they stay valid until the share ends.

**The share lives as long as the command.** `loupe share` creates the share
with `hold: true` over its own connection to the local server
([agent-api.md](agent-api.md#shares-and-scoped-sessions)) and keeps that
connection open for as long as it runs. The server revokes the share when the
connection ends, however it ends: `Ctrl-C`, the command being killed, the
server stopping, or the server restarting. A restart does not carry the
connection over, so the share is gone and you run `loupe share` again. This
holds even when the revoke request in teardown never lands. The server sends
a line every 2 seconds on that connection; loupe treats 10 seconds of
silence as a lost server and ends the share. A viewer whose own connection
drops can reconnect with the same redeemed session until the share ends.

**Ending.** The command stops on `Ctrl-C` (also `SIGTERM` and `SIGHUP`), when
the time is up, when someone revokes the share, when the server goes quiet
or closes the connection, or when the tunnel or its local listener fails. It
also checks the server every 2 seconds for a revoke. On a stop, loupe closes
the owner connection and sends the revoke request beside it, then leaves the
public streams open for up to 1.5 seconds so most viewers can read their
ended message first; that is a limit on the wait, not a delivery guarantee.
It then closes the listener and the tunnel. The revoke request waits up to 5
seconds. If the request fails, loupe asks the server whether the share is
still live, for up to 2 seconds. Only when neither the request nor that
check confirms the revoke does it print ``could not confirm share <id> was
revoked`` with ``run `loupe sessions revoke <id>` ``. `loupe share stop <id>`
does the same. Run either once the server answers. Both were checked against
a fake `cloudflared` in `TestShareCLILifecycle/revoke` and
`TestShareStopEndsTheRunningShare`.

If the command dies without teardown (`kill -9`), the server still revokes
the share when it sees the connection end, so the link, code and agent token
stop working. `cloudflared` is a separate process with no parent-death
signal; it can keep running and keep forwarding to the old listener port.
No loupe listens on that port any more, but the stray process stays until
you stop it, and another local process that takes the port would be
reachable through the old URL ([security.md](security.md#sharing-one-device)). A server too old to hold a share is refused with ``this loupe
server cannot tie a share to the command that made it; update the server``,
and a share it made anyway is revoked at once. A server that gives no
first line within 15 seconds fails the start.

A share made by calling `POST /api/shares` yourself without `hold` is a
different record: it has no owner connection, ends at its deadline or a
revoke, and survives a server restart
([agent-api.md](agent-api.md#shares-and-scoped-sessions)).

| Exit | Meaning |
|---|---|
| 0 | Stopped, expired or revoked, and the revoke confirmed. A line on stderr says which. |
| 1 | The share did not start (for example a non-loopback `-url`, no `cloudflared`, or the server refused it); or it ended on a failure, which prints `share <id> ended: <error>`: the tunnel or listener failed, or the owner connection was lost (`the loupe server closed the share's owner connection` or `no word from the loupe server for 10s`, each followed by ``the share has ended; run `loupe share` again to share again``); or a stop could not confirm the revoke (the `could not confirm share <id> was revoked` line above). |
| 2 | Bad arguments or a bad `-for`, or no single target to share (none, several, or one that isn't available). |

`loupe share stop [id]` revokes a share from another shell. With no id and
exactly one live share it stops that; with none it prints `no live shares`
and exits 0; with several it exits 2 and lists them. An id must start with
`shr_`. An already ended share prints `was already ended`. On success it
prints `revoked <ids>`.

`loupe sessions` has a SCOPE column: `all` for an ordinary session,
`<perm> <target>` for a share's rows, whose state column shows
`ends <date time>`.

## Server, token and identity

| Flag | Environment | Default |
|---|---|---|
| `-server` | `LOUPE_URL` | `https://localhost:18456` |
| `-token` | `LOUPE_TOKEN` | the server's token file |
| `-agent` | `LOUPE_AGENT` | `cli` |
| `-session` | `LOUPE_SESSION` | none |

The certificate is not checked on a loopback host, as with `loupe mcp`.

## Borrow a device

```sh
export LOUPE_SESSION=build-42
T=$(loupe borrow --platform ios --os 27.1 --device "iPhone 17 Pro" --wait 10m) || exit 1
trap 'loupe return "$T"' EXIT
loupe ui "$T"
```

`borrow` waits for the boot and prints the target id. Add `--json` for
the full response. Pass an existing id as the argument to borrow that
device, or add `--disposable` to the platform, OS and device options to
create one that Loupe deletes on return or expiry. `--snapshot name`
replaces its current state. Both commands require `LOUPE_SESSION` or
`-session`. `return` also accepts a borrow id. See
[Borrow and return](agent-api.md#borrow-and-return).

Use `loupe borrow --server mini --platform ios` to borrow on a paired
server. The name selects the peer. A URL still selects the hub, so you
can combine `-server https://localhost:18456` with `--server mini`.
Pass the full result to `loupe return`, including the `mini/` prefix.

## Claims last between commands

Input commands claim the target first, as the MCP tools do. A claim is a
lease that every call from its holder renews and that lapses after 10 idle
minutes (see Claims and the human hold in [agent-api.md](agent-api.md)). `loupe mcp`
releases its claims when it exits; the CLI does not, because each command is
a new process and the next `tap` has to find the claim still held. End it
with `loupe release <target>` or let it lapse.

The server keys a claim by session when one is sent, and by agent name
otherwise. With neither `-session` nor `LOUPE_SESSION`, every CLI command
under the same agent name is one holder. Two scripts or two agents sharing
a machine should each set `LOUPE_SESSION` (or `-agent`) so one cannot drive
a device the other claimed.

`loupe claim <target>` claims a target, or renews your claim, without driving
it. With `--wait`, it waits in line while another agent holds the target and
exits 0 with the claim once that agent's claim ends:

```sh
LOUPE_SESSION=build-42 loupe claim ios:00008140-001A45020C81401C --wait 30m
```

`--wait` takes a duration or seconds, up to `60m`, and needs a session,
which keeps your place in line. A wait that runs out exits 1 with
`claimedBy`, the holder and how many wait; run it again within 10 seconds to
keep your place. Run it in the background to do other work while it waits.
See Waiting for a claim in [agent-api.md](agent-api.md).
