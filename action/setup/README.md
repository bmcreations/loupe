# loupe setup action

Starts loupe on a GitHub-hosted runner with one device up, so later steps in
the same job can install an app and drive it through loupe's API, its CLI or
`loupe mcp`. The inputs and outputs are the same on both platforms:

| Runner | Device | Target id |
| --- | --- | --- |
| `ubuntu-latest` (x86_64, KVM) | Android emulator, AVD `loupe-ci` | `avd:loupe-ci` |
| `ubuntu-24.04-arm`, or any Linux runner without KVM | Redroid container | `127.0.0.1:15555` |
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
| `android-mode` | `auto` | `auto` boots the emulator when `/dev/kvm` works and Redroid otherwise. `emulator` or `redroid` forces one |
| `api-level` | `34` | Emulator system image API level |
| `system-image` | `google_apis` | Emulator image tag (`google_apis`, `default`, `aosp_atd`) for x86_64, or a whole sdkmanager package (`system-images;android-33;aosp_atd;x86_64`) |
| `redroid-image` | `redroid/redroid:13.0.0-latest` | Docker image for Redroid |
| `ios-device-type` | | By name (`iPhone 17`) or identifier. Empty picks the newest numbered iPhone the runtime supports |
| `ios-runtime` | | By name (`iOS 27.2`), version or identifier. Empty picks the newest iOS runtime with a numbered iPhone |
| `xcode` | `auto` | `auto` keeps the selected Xcode if it is 27 or newer, selects the newest Xcode 27 if one is installed, and otherwise keeps the selected one. `keep`, `newest`, a version (`27.2`) or an app path |
| `simcap-ref` | a pinned commit | bmcreations/simcap commit for the simulator helper. The default builds on Xcode 26 and 27; commits before `e9ac7337` need Xcode 27. Empty means the default |
| `port` | `18456` | Port on 127.0.0.1 |

## What runs where

**Android emulator.** The action installs the emulator, platform-tools and
the system image with the runner's `sdkmanager`, creates AVD `loupe-ci`
(`pixel_6`), opens `/dev/kvm` to the runner user with a udev rule, and asks
loupe to boot it through `POST /api/devices/boot`. loupe starts the emulator
with `-gpu swiftshader_indirect` and `QT_QPA_PLATFORM=offscreen` set on its
own process only, so the job needs no display server.

**Redroid.** Android in a privileged Docker container on the runner's kernel,
with `binder_linux` loaded. It needs no KVM, so it is what an arm64 runner
gets. loupe sees it as a plain adb device, not an AVD, so the device
lifecycle routes (boot, shutdown, reset) answer 422, and the image has no
Play Services.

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

Android on macOS and iOS on Linux fail at once with the runner to use. There
is no software Android emulator: without KVM, it is Redroid or nothing.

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

The emulator's own log is `~/.cache/loupe/emulator-loupe-ci.log`, and
Redroid's is `docker logs loupe-redroid`.

[docs/ci.md](../../docs/ci.md) has measured boot times and the limits in
more detail.
