# loupe setup action

Starts loupe on a GitHub-hosted runner with one device up, so later steps in
the same job can install an app and drive it through loupe's API, its CLI or
`loupe mcp`. The inputs and outputs are the same on both platforms:

| Runner | Device | Target id |
| --- | --- | --- |
| `ubuntu-latest` (x86_64, KVM) | Android emulator, AVD named after `android-profile` | `avd:medium_phone` |
| `macos-26` (Xcode 26) | iOS simulator, without the features listed under iOS below | `sim:<udid>` |
| `xcode-27` (macOS with Xcode 27) | iOS simulator | `sim:<udid>` |

The action returns once the device's accessibility tree has a named node, so
the first step after it can act without waiting for a boot.

```yaml
jobs:
  ui:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - id: loupe
        uses: bmcreations/loupe/action/setup@main
      - run: ./gradlew assembleDebug
      - env:
          LOUPE_URL: ${{ steps.loupe.outputs.server }}
          LOUPE_TOKEN: ${{ steps.loupe.outputs.token }}
          T: ${{ steps.loupe.outputs.target }}
        run: |
          loupe install "$T" app/build/outputs/apk/debug/app-debug.apk -launch
          loupe tap "$T" --text "Sign in" --waitMs 20000
          loupe screenshot "$T" -o "$RUNNER_TEMP/after-sign-in.png"
          loupe release "$T"
```

Pin `@main` or a commit SHA. The `v1` tag predates this action.

The same job on `runs-on: macos-26` brings up an iPhone simulator instead;
`loupe install` takes a zipped `.app` there.

## Outputs

| Output | |
| --- | --- |
| `server` | `http://127.0.0.1:<port>`. loupe listens on loopback only |
| `token` | The access token, masked in the log |
| `target` | The device's id, as in the table above |
| `platform` | `android` or `ios` |
| `boot-seconds` | Seconds from asking for the device to its first readable UI tree |
| `log` | loupe's log. Its directory, `$RUNNER_TEMP/loupe`, holds everything the action wrote |

`server`, `token` and `target` have the names the [preview
action](../README.md) takes as inputs. A masked output does not cross jobs,
so use the token in the job that ran this action.

`loupe` is on `PATH` after the action, the same build that is serving.

## Inputs

| Input | Default | |
| --- | --- | --- |
| `version` | `latest` | A release tag (`v0.5.0`), `latest`, or `source` to build the loupe checkout the action comes from with Go |
| `platform` | `auto` | `auto` picks `android` on Linux and `ios` on macOS |
| `android-profile` | `medium_phone` | Profile for `android emulator create`: `small_phone`, `medium_phone`, `medium_tablet`, `foldable_1_1`, `foldable_4_3` or a desktop. The CLI picks the system image |
| `ios-device-type` | | By name (`iPhone 17`) or identifier. Empty picks the newest numbered iPhone the runtime supports |
| `ios-runtime` | | By name (`iOS 27.2`), version or identifier. Empty picks the newest iOS runtime with a numbered iPhone |
| `xcode` | `auto` | `auto` selects the newest installed Xcode 27, and otherwise keeps the selected one. `keep`, `newest`, a version (`27.2`) or an app path |
| `simcap-ref` | a pinned commit | bmcreations/simcap commit for the simulator helper. The default builds on Xcode 26 and 27; commits before `e9ac7337` need Xcode 27. Empty means the default |
| `port` | `18456` | Port on 127.0.0.1 |

## What runs where

**Android emulator.** The action opens `/dev/kvm` to the runner user with a
udev rule, downloads Google's `android` CLI (a pinned, checksum-verified
version), installs the emulator and platform-tools with `android sdk
install`, and creates the AVD with `android emulator create <profile>`, which
also fetches the system image. It then asks loupe to boot the AVD through
`POST /api/devices/boot`. loupe starts the emulator with `-gpu
swiftshader_indirect` and `QT_QPA_PLATFORM=offscreen` set on its own process
only, so the job needs no display server. `android` is on `PATH` after the
action.

**iOS simulator.** simcap, loupe's simulator helper, is built from
`simcap-ref` and cached per commit and Xcode build. It builds on GitHub's
standard `macos-26` image with Xcode 26, but Xcode 26's CoreDevice lacks what
some of loupe's simulator features need. There, two-finger touch (pinch),
orientation and the hinge answer an error, the simulator pasteboard
(clipboard) is unavailable, and the iPhone Duo's lit panel is not tracked.
Install, launch, the UI tree, taps and screenshots work there; this repo's
CI checks them on `macos-26`. Xcode 27 has all of it; GitHub-hosted runners have it only on the
`xcode-27` label in the bmcreations organization for now. If simcap fails to
build, the action says which `simcap-ref` or runner to use.

The action boots a simulator of the chosen type that already exists on the
runner, or creates one, with `-simulator-slim`.

Android needs an x86_64 Linux runner with a usable `/dev/kvm`. Anywhere
else (macOS, `ubuntu-24.04-arm`, a Linux runner without KVM) the action fails
at once and names `ubuntu-latest`. iOS on Linux fails the same way.

## For an agent in the same job

A coding agent step can use the same three outputs. With the CLI, set
`LOUPE_URL` and `LOUPE_TOKEN` and give it the target; with `loupe mcp`, pass
the server as `-url` and the target as `LOUPE_TARGET`:

```yaml
      - name: agent checks the build
        env:
          LOUPE_URL: ${{ steps.loupe.outputs.server }}
          LOUPE_TOKEN: ${{ steps.loupe.outputs.token }}
          LOUPE_TARGET: ${{ steps.loupe.outputs.target }}
          LOUPE_AGENT: ci-agent
        run: |
          # loupe ui "$LOUPE_TARGET" --interactive, loupe tap, loupe screenshot ...
          # or register: loupe mcp -url "$LOUPE_URL"
          ./run-agent.sh
```

Input commands claim the target and the CLI keeps the claim between
commands, so end with `loupe release "$LOUPE_TARGET"`. See
[docs/cli.md](../../docs/cli.md) and [docs/mcp.md](../../docs/mcp.md).

## Feeding the preview action

The preview action installs an APK and comments a viewer link on the PR. On
a hosted runner the link opens nothing, since loupe listens on the runner's
loopback, so turn the comment off and use it as an install step:

```yaml
      - uses: bmcreations/loupe/action@main
        with:
          server: ${{ steps.loupe.outputs.server }}
          token: ${{ steps.loupe.outputs.token }}
          target: ${{ steps.loupe.outputs.target }}
          apk: app/build/outputs/apk/debug/*.apk
          comment: "false"
```

## Logs

loupe keeps running after the action's step, under `nohup`, until the job
ends. Its log, the boot request's answer and the last UI read are under
`$RUNNER_TEMP/loupe`, and the action prints them itself when it fails. To
keep them from a later failing step:

```yaml
      - if: failure()
        uses: actions/upload-artifact@v4
        with:
          name: loupe-logs
          path: |
            ${{ runner.temp }}/loupe
            !${{ runner.temp }}/loupe/bin
          if-no-files-found: ignore
```

The emulator's own log is `~/.cache/loupe/emulator-<profile>.log`.

[docs/ci.md](../../docs/ci.md) has measured boot times and the limits in
more detail.
