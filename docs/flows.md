# Check and run flows

Run `loupe flow check` before you have a server or device. It checks each
YAML file locally and prints the file name and `ok` for each one that passes.
Warnings and errors go to stderr. A warning leaves the exit status at 0.
A bad argument, unreadable file or invalid flow sets it to 2.

```sh
loupe flow check signin.yaml checkout.yaml
```

Save this example as `signin.yaml` and set `FLOW_PASSWORD` in the environment.
The check reads the value but does not launch the app or type anything.

```yaml
version: 1
name: sign in
app: dev.example.app
vars: {email: a@b.co}
secrets: [FLOW_PASSWORD]
steps:
  - launch: {expect: "Sign in"}
  - tap: {id: email}
  - text: ${email}
  - tap: {id: password}
  - text: ${FLOW_PASSWORD}
  - retry:
      times: 2
      steps:
        - tap: {text: Sign in}
        - expect: {id: inbox}
```

## Run on a device

Start Loupe and choose a target with `loupe targets`. Run the example
against a device with the app installed.

```sh
loupe flow run signin.yaml --target "$ID" --var email=test@example.com \
  --junit results.xml --out failures
```

Pass more files before `--target` to run them in order. Loupe checks all
files before it contacts the server. Repeat `--var k=v` to set or override
ordinary variables in every file. Values are literal. A secret can only
come from the environment.

The run uses your [CLI identity](cli.md#claims-last-between-commands).
Set `LOUPE_SESSION` to reuse a claim from another command. Loupe releases
a claim it took when the run ends. It leaves an existing claim in place.
Each file gets ten minutes. Steps run in batches of up to 50, with the
usual claim and human hold checks on each action. A launch with a readiness
check needs a server that advertises `launch-ready`.

Only a `retry` block can repeat actions. The entire block runs again if
a selector misses (`noMatch`), the app never shows the expected text
(`expectMissing`), or an expectation mismatches (`expectMismatch`).
Earlier steps in that block may already have succeeded. Keep actions
you can only perform once outside the block. Loupe never retries a refusal
or uncertain delivery. A blocked prompt or the ten-minute deadline fails
that file. Losing the claim or connection stops the run.

### Results

| Exit | Meaning | JUnit |
|---|---|---|
| 0 | All files passed | Passing cases |
| 1 | A flow failed. The next file still runs. | `failure` |
| 2 | Invalid arguments or file | No report |
| 3 | Loupe could not run or finish the job, for example because another session holds the target. | `error` for affected files |

`--junit` writes one suite with one case per file. Step diagnostics give
the one-based action number, YAML line and server code when known. If the
connection drops before a reply, Loupe identifies the start of the batch.
Retry attempts keep the same numbers. The report uses file paths because a
flow name can contain a secret.

By default each file starts a recording. A pass deletes the recording.
A failure saves the MP4 under the file stem in `--out`, or in the current
directory if omitted. For the example that gives `failures/signin.mp4`.
The server also retains failed recordings under its [storage limits](recording.md).
If recording cannot start, the flow still runs with a warning. Use
`--no-video` to avoid recording sensitive screens. **Secrets can appear
in the video.**

## File format

Use one YAML document with `version: 1` and a nonempty `steps` list. The
other top-level fields are optional. `name` labels the flow and `app` supplies
the default package or bundle ID for `launch` and `terminate`.

`vars` maps names to nonempty scalar values. Write `${email}` in a value to
insert a variable. Variables can refer to each other. Names start with a letter
or underscore and contain ASCII letters, digits and underscores. Undefined
names, cycles, duplicate keys, unknown fields, explicit YAML tags and aliases
are errors. Quote substitutions in inline YAML mappings, as in
`{text: "${email}"}`.

`secrets` lists environment variables. Each must be set and nonempty, and
its name must be distinct from the other secrets and variables. Loupe inserts
the value literally, even if it contains YAML or another `${name}`. The
checker prints no step values and marks secrets with `•••`. It warns because
text entered on a device can show up in a failure video. Keep secrets out of
file names.

A file can contain up to 256 KiB. Substitutions can insert a further 256 KiB
in total, including substitutions inside other variables. A flow can have
up to 500 steps counting every attempt in each retry block. Each step
must fit in 64 KiB once encoded for the input API.

## Steps

Each list item names one action. Coordinates are device pixels and times are
in milliseconds. These examples use the same [input fields](agent-api.md#input)
as a sequence where the actions overlap.

| Step | Fields |
|---|---|
| `launch: {expect: Sign in}` | Optional `package`, `expect` (up to 256 bytes) and `waitMs`. Use `{}` to launch the default app. |
| `terminate: {}` | Optional `package`. Both app actions also take the package name directly. |
| `openURL: example://inbox` | A URL with a scheme. |
| `tap: {id: email}` | A selector or both `x` and `y`. |
| `longPress: {text: Copy, ms: 800}` | Same as tap, with optional `ms` from 1 to 10000. |
| `swipe: {x: 0, y: 500, x2: 0, y2: 100}` | All four coordinates, optional `ms`. |
| `scroll: {direction: down, find: {id: inbox}}` | `up`, `down`, `left` or `right`. Optional `until: edge`, `find` (a selector without `waitMs`), point `x` and `y`, `max` (1–30) and `ms`. |
| `text: hello` | Nonempty text. |
| `key: 66` | Nonnegative keycode. |
| `button: home` | `back`, `home`, `lock`, `recents` or `appSwitcher`. Device support varies. |
| `rotate: 0` | Quarter turns from 0 to 3, or `{}` for the next orientation. |
| `expect: {id: inbox}` | Wait for a selector. A string is shorthand for `text`. |
| `sleep: 500` | Pause for 1 to 20000 ms. Swipe and scroll durations use the same range. |
| `retry` | Give `times` (1–5 total attempts) and a nonempty `steps` list. Retry blocks cannot nest. |

A selector needs at least one of `id`, `text` and `desc`. Optional fields
are `contains`, `textOnly`, zero-based `index` and `waitMs`. A tap or long
press accepts up to 20000 ms. An `expect` or launch readiness check defaults
to 10000 ms and accepts 1 to 120000 ms.

After a tap, the old screen can still show the text you just tapped. The
checker warns about an `expect` that relies on that screen's text alone.
Use an `id` unique to the destination.
