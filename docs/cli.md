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
input commands other than `launch`, JSON for everything else and `ui --json`).
An error goes to
stderr with the server's code (`humanHeld`, `claimedBy`, `handsOff`) and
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
| `boot`, `claim`, `release` | `boot`, `claim`, `release` | target |
| `boot-status` | `boot_status` | target |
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

`install` on a simulator or an iPhone takes the built `.app` directory and
zips it before the upload, or an `.ipa`:

```sh
loupe install "sim:<udid>" build/Demo.app -launch
```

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
saves the MP4 too. Ctrl-C during the wait stops the recording.

```sh
loupe record start avd:Pixel_10 --duration 10s --path ./out
```

`record stop` with no path only stops; `record save <id> <path>` downloads
later. `clipboard avd:Pixel_10` reads the clipboard and `clipboard avd:Pixel_10
hello --paste` sets it and pastes. `settings avd:Pixel_10` reads the settings,
and `--changes '{"darkMode":true}'` writes them under a claim.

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

## Server, token and identity

| Flag | Environment | Default |
|---|---|---|
| `-server` | `LOUPE_URL` | `https://localhost:18456` |
| `-token` | `LOUPE_TOKEN` | the server's token file |
| `-agent` | `LOUPE_AGENT` | `cli` |
| `-session` | `LOUPE_SESSION` | none |

The certificate is not checked on a loopback host, as with `loupe mcp`.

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
