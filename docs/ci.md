# loupe in CI

[action/setup](../action/setup/README.md) starts loupe and one device on a
GitHub-hosted runner, for a test or an agent in later steps of the same job.
Its README has the usage. This page covers what runs on which runner, the
limits, and the measurements behind the defaults.

## What runs where

| Runner | Device | Needs |
| --- | --- | --- |
| `ubuntu-latest` (x86_64) | Android emulator | `/dev/kvm`, which the action opens to the runner user with a udev rule |
| `ubuntu-24.04-arm`, or x86_64 without KVM | Redroid | Privileged Docker and the `binder_linux` module |
| `macos-26` | iOS simulator | Xcode 26, which the image has; some simulator features missing (below) |
| `xcode-27` | iOS simulator | Xcode 27 |

## Limits

**On Xcode 26, some simulator features are missing.** GitHub's standard
macOS images carry Xcode 26 only (`macos-latest` and `macos-26` had Xcode
26.0 to 26.6 in probe runs 46712511566 and 46713244153). simcap, loupe's
simulator helper, builds there since
[simcap#19](https://github.com/bmcreations/simcap/pull/19), but it leaves out
what needs Xcode 27's CoreDevice: two-finger touch (pinch), orientation and
the hinge answer an error, the simulator pasteboard is unavailable, and the
iPhone Duo's lit panel is not tracked. `xcode-27`, a larger-runner label in
the bmcreations organization, has all of it. A repository elsewhere needs its
own runner with Xcode 27 for those features. A `simcap-ref` older than
`e9ac7337` needs Xcode 27 to build at all, and the action's error says so.

**Redroid is a container, not an emulator.** loupe sees it as a plain adb
device at `127.0.0.1:15555`, so the device lifecycle routes (boot, shutdown,
reset) answer 422 and there are no snapshots. The image has no Play
Services. It runs only on Linux, with privileged Docker and `binder_linux`;
both Ubuntu images loaded the module in the probes.

**There is no software emulator.** Without KVM the action runs Redroid,
because an unaccelerated emulator was too slow to be worth offering. In
probe run 46708230288, on x86_64 with KVM withheld, an `aosp_atd` API 33
image took 226 s to boot, and a `google_apis` API 34 image took 568 s and
its UI tree still could not be read 3 minutes later. On Apple silicon macOS
runners the emulator exits at once (run 46703236646), so Android on macOS
fails with a message pointing at a Linux runner.

**One device per job.** Each job gets one target. A matrix gets one per leg.

## How the server outlives its step

The action starts loupe under `nohup` with its pid and log in
`$RUNNER_TEMP/loupe`, waits for `/healthz`, boots the device through
`POST /api/devices/boot`, and returns once `/api/ui` has a node with text, a
description or an id. The first read after a boot can be a 502, so it polls.
The runner stops loupe and the device at the end of the job.

loupe runs with:

- `-addr 127.0.0.1:<port>`. loupe refuses plain HTTP on any other address
  unless told otherwise, and nothing outside the runner needs to reach it.
- The token in `LOUPE_TOKEN`, generated per job and masked, never on a
  command line.
- `-emulator-pause 0 -emulator-shutdown 0`. The defaults pause a headless
  emulator after 5 idle minutes and shut it down after 30, and a job's steps
  don't keep a viewer open.
- `LOUPE_FEEDBACK=0`, so an agent's feedback reports from CI don't go to
  loupe's maintainer.
- On the emulator, `-gpu swiftshader_indirect`, and `QT_QPA_PLATFORM=offscreen`
  set on loupe's process only, so the emulator it starts needs no display.
- On iOS, `-simulator-slim`, since the `xcode-27` runner has 7 GB of memory, and
  `-no-ios-devices`. A simulator of the chosen type that the runner image
  already has is used before a new one is created.

## Measured

The action in this repo's `setup action` workflow, two runs on PR #171. Boot
is from the boot request until the device is up; ready, the `boot-seconds`
output, is from the boot request to the first UI tree with a named node:

| Leg | Device | Run 46731796368 boot / ready | Run 46733050266 boot / ready |
| --- | --- | --- | --- |
| `ubuntu-latest`, emulator | `google_apis` API 34 | 41 s / 42 s | 44 s / 59 s |
| `ubuntu-latest`, emulator, loupe v0.5.0 | `google_apis` API 34 | 39 s / 40 s | 43 s / 44 s |
| `ubuntu-latest`, Redroid | Redroid 13, x86_64 | 41 s / 46 s | 35 s / 41 s |
| `ubuntu-24.04-arm`, Redroid | Redroid 13, arm64 | 23 s / 24 s | 24 s / 26 s |
| `xcode-27`, Xcode 27.1 | iPhone 17, iOS 27.2 | 103 s / 113 s | 101 s / 120 s |
| `macos-26`, Xcode 26.6 | iPhone 17, iOS 26.5 | 108 s / 117 s | 90 s / 99 s |

Both iOS legs booted the simulator the runner image already had. The first
run built simcap on `macos-26` from simcap#19's branch before it merged, the
second from `e9ac7337`. Neither run had simcap cached, and each iOS leg spent
54 to 78 s building it. A rerun of 46733050266 (attempt 2) restored simcap
from the cache on both iOS legs and skipped the build. Its boots were no
faster: 113 s / 123 s on `macos-26` and 114 s / 124 s on `xcode-27`.

Probe runs on the `ci/emulator-probe` branch, one run each, behind the
action's defaults:

| Device | Run | Boot | Then |
| --- | --- | --- | --- |
| Emulator, `google_apis` API 34, KVM, booted by loupe | 46708230288 | 24 s | first `/api/ui` read answered 200 in 7 s |
| Redroid 13, x86_64 | 46708230288 | 27 s | first `/api/ui` read answered 200 in under 1 s |
| Redroid 13, arm64 | 46699296462 | 24 s | first `/api/ui` read answered 200 in 1 s |
| iPhone 17, iOS 27.2, slim, pre-created simulator, booted by loupe | 46720239122 | 40 s | UI tree readable 9 s later |

The iOS row came after other boots in the same job, so its caches were warm.
In that run a fresh simulator booted without `-simulator-slim` took 363 s,
and its UI tree was readable 42 s after that.
