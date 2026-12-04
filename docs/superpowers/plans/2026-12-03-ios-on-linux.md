# iOS simulators on a Linux host (x86Sim)

Builds on `feat/linux-host` (#177), which serves Android from Linux and runs
loupe under systemd. Status: proposal, nothing built. Every number below comes
from the x86Sim and agent-sim documentation (x86Sim 0.5.2, iOS 27.2, 8 vCPU /
16 GB, no GPU), not from a run of ours.

## Why

iOS simulators need macOS, so an iOS target today means a Mac beside loupe and
a `macos-26` or `xcode-27` runner in CI. [x86Sim](https://github.com/x86sim/x86sim)
runs Apple's own simulator runtime on x86-64 Linux by translating it, with no
KVM and no GPU. With it a Linux loupe could list an iOS simulator next to its
AVDs, and `action/setup` could start one on `ubuntu-latest`.

[agent-sim](https://github.com/Developing-Gamer/agent-sim) (Apache-2.0) is an
agent layer over x86Sim. We don't need its server, but its `video.rs` and its
benchmarks are the best evidence of what a Linux encoder costs.

## What x86Sim gives us

| Need | x86Sim surface | Notes |
| --- | --- | --- |
| Frames | A shared-memory ring of raw BGRA per display, `/dev/shm/x86sim-a64-simfb.ring` (`docs/protocols/SIMFB.md`) | 3 slots, futex wake on publish, a seqlock check for torn frames. Identical frames are not republished. Stops copying when no reader has asked for 3 s |
| Touch, keys, buttons | `simhid.sock`, one text line per command (`touch down\|move\|up x y`, `touch2`, `key down\|up usage`, `button home\|lock\|...`) | x, y normalized 0..1. Touches within 16 ms of the last are dropped unless they change the contact. Touches sent in the 5 s after HID registers are dropped |
| UI tree | `libsimax` listens on a Unix socket per app (`SIMAX.md`) | Labels, ids, traits and frames in points, web content merged in |
| Lifecycle | `x86sim` CLI: start, stop, pool, saved states, install, launch | Per-device systemd scope with memory and CPU caps when a user manager exists |

Nothing here is H.264. A reader of the ring has to encode.

## Design

A new target kind, `ios/x86sim`, beside `ios.Simulator`. It implements the same
`target` interfaces (`Stream`, input, launch, UI tree) and the server needs no
protocol change. Where it runs, it shows up in `/api/targets` like any other
simulator, and a Mac hub reaches it as a peer (`docs/remote-targets.md`).

Pieces, in build order:

1. **Frame reader and encoder.** A small helper, like simcap, that maps the
   ring, waits on its futex, converts BGRA to I420 and encodes H.264 with
   OpenH264 in low-latency mode. agent-sim measures 0.9 ms of conversion and
   8.9 ms of encoding per frame on a Zen 5 VM. The encoder shares the box's
   cores with the simulator, so the first spike has to measure the split.
   Emit Annex B into `target.Frame`.
2. **Input adapter.** Convert stream coordinates to the 0..1 range, rate-limit
   to one touch per 16 ms, wait for HID readiness (`ping` answers `pong hid=1`)
   before the first touch. Key and button mapping follows the usage-page table
   in `SIMHID.md`.
3. **UI tree.** Read `libsimax` directly, or call `x86sim snapshot`. Convert
   points to device pixels with the display scale, because `/api/input` and
   `/api/ui` are in device pixels.
4. **Lifecycle.** Start, stop and list through the `x86sim` CLI. Honour
   x86Sim's own resource limits (`X86SIM_MAX_DEVICES`, minimum free memory)
   and report a refusal as the boot error.
5. **Config and discovery.** Find `x86sim` on `PATH` or by flag. On a host
   without it, the target kind doesn't register.

The helper is a separate process, talking to x86Sim only through the ring
file and sockets. x86Sim is GPL-3.0 and loupe is not; keeping that boundary is
the point of building it this way. Confirm the licence position before the
first release that ships the helper.

## CI on Ubuntu

`action/setup` already starts loupe and one Android emulator on
`ubuntu-latest`. Add `platform: ios` that, on Linux, installs x86Sim and boots
a device, instead of failing with a message pointing at macOS.

x86Sim's own `action.yml` already does the heavy part: it restores the runtime
and a booted base device from the Actions cache and boots N devices from the
saved state. Use it, or copy its steps, rather than writing a second one.
Facts from `x86sim/docs/CI.md` that shape the action:

- `ubuntu-24.04`, glibc 2.39 or newer. No KVM, no GPU.
- Darling needs unprivileged user namespaces. Ubuntu 24.04 blocks them through
  AppArmor; the setup step lifts that with one `sysctl` and passwordless sudo,
  which GitHub's runners have.
- The runtime is about 27 GB unpacked, over GitHub's default 10 GB cache per
  repository. Either raise the cache limit, set `cache: false` and accept
  10 to 20 minutes per run, or use a self-hosted runner. On hosted runners
  `/mnt` has the space and the home directory does not.
- About 2.5 to 3 GB per booted device, so one device per job fits 16 GB easily.

`docs/ci.md` then gets a third row: `ubuntu-latest` runs an iOS simulator, with
the limits from the next section.

## Limits to state in the docs

- No XCUITest. The `xcrunner` path used for iPhones below iOS 27 doesn't apply.
- Safari `<video>` doesn't play, Safari can hang about once in 150 launches,
  and the whole phone can stop when Darling's server exits (a watchdog
  restarts it in about 45 s).
- No camera. The `loupecam` path is Mac only.
- x86Sim and agent-sim are both early. Treat the target as experimental and
  say so in `docs/ios.md`.

## Spike before any of the above

Boot x86Sim on a Linux VM and measure, with no loupe code:

1. Read the ring from a small program, encode, and write Annex B to a file.
2. Touch to first changed frame, and touch to encoded frame, at p50 and p95.
3. CPU split between simulator and encoder at the default and `compact`
   fidelity.
4. The same on a GitHub `ubuntu-24.04` runner, since that decides whether CI
   gets 30 fps or 15.

Reference points are loupe's current simulator numbers on a Mac and agent-sim's
54.7 fps and 13.5 ms touch to first frame for Settings scrolling on a tuned
8-vCPU VM. If the runner can't hold 24 fps with the encoder running, the CI
story is screenshots and the UI tree, not live video, and the plan shrinks to
pieces 2 to 5.

## Open questions

- Does the 5 s touch settle after HID registration show up as a visible dead
  zone after boot, and can we read `ping` instead of sleeping?
- Is the ring's BGRA stride the display width times 4, or padded? The header
  carries `stride`, so read it, but check on the Duo's two rings.
- Whether to depend on agent-sim's patches (`patches/x86sim/`), which fix
  Darling crashes it reports in `docs/KNOWN_ISSUES.md`, or wait for them
  upstream. Check which of them the current x86Sim release already carries.
