# Roadmap

What to take next, ranked within each group. Each entry gives why it matters,
rough size, dependencies and a first step. The issue is the source of truth for
detail. This page started as [#114](https://github.com/bmcreations/loupe/issues/114) (closed), the roadmap itself, not work to do.

Sizes are rough: S is under a day, M is a few days, L is a week or more. Where
an issue doesn't say enough to size it, the entry says so. State as of v0.11.2.
The issues from the previous list that have since closed (#99, #100, #107,
#109, #110, #112) are gone from it, and so is the "iOS simulators have no
rotation" gap, which `docs/architecture.md` now lists as working.

## Ready now

Nothing here waits on a decision, special hardware or an open PR.

1. **[#237](https://github.com/bmcreations/loupe/issues/237) `loupe mcp` ignores `LOUPE_URL`**
   - Why: `loupe <cli>` and `loupe ext` honor it, and `loupe mcp` reads `LOUPE_TOKEN`, `LOUPE_TARGET` and `LOUPE_SESSION`, but its `-url` always defaults to `https://localhost:18456`.
   - Size: S.
   - Depends on: none.
   - First step: default `-url` to `LOUPE_URL` when set, in `cmd/loupe/mcp.go`, and add a test next to the other env defaults.

2. **[#145](https://github.com/bmcreations/loupe/issues/145) `wait text=` passes on a content-desc icon still on the outgoing screen**
   - Why: after tapping a "Settings" icon, `wait text=Settings` matches the icon you just tapped, so the confirming wait passes before the new screen is up. Only selecting by `id` avoids it today.
   - Size: S to M. The issue lists options (a `textOnly` flag, ignoring a content-desc hit under the last tap); picking one is part of the work.
   - Depends on: none.
   - First step: reproduce on a native screen, then try the `textOnly` flag, which is the smaller change. Keep the Flutter and React Native case, where the label lives only in content-desc, working.

3. **[#239](https://github.com/bmcreations/loupe/issues/239) A stuck-offline AVD doesn't self-recover, and shutdown returns a stale dead-pid error**
   - Why: `avd:Pixel_9_API_37` sat offline for about 6 hours without loupe recovering it, and shutting down `avd:Pixel_6_API_29` returned an error naming an emulator pid that was no longer running.
   - Size: unknown until reproduced. The report has two symptoms and no known cause for either.
   - Depends on: none.
   - First step: handle the stale pid first, since the shutdown path should treat a dead pid as already stopped. Then decide what "stuck offline" should trigger (`docs/targets.md` covers the AVD lifecycle).

4. **[#108](https://github.com/bmcreations/loupe/issues/108) A long recording reports bytes written but leaves no MP4**
   - Why: a 9-minute recording reported 22,992,221 bytes and then 404'd on download, so the footage was lost silently.
   - Size: unknown until reproduced. The cause could be anywhere from a temp-file rename to a cleanup or a rotation.
   - Depends on: none.
   - First step: record for longer than a few minutes on a device and find where the file is removed or never renamed (`docs/recording.md` describes the MP4 writer).

5. **[#240](https://github.com/bmcreations/loupe/issues/240) Replace tar-based Android directory pulls with per-file descriptor-checked reads**
   - Why: single-file `run-as` reads check containment on an open descriptor, but directory pulls use toybox `tar`, which checks each entry and then opens it by name. A process running as the app UID has a race between check and open (`docs/security.md`).
   - Size: M. It replaces the directory pull path and needs tests for the race.
   - Depends on: none.
   - First step: read the directory pull code in `internal/target/android` and write the containment test before changing the read path.

6. **[#238](https://github.com/bmcreations/loupe/issues/238) Run `realshell_test.go` stubs under `/bin/dash` when available, and cover the skipped counter**
   - Why: `writeStub` runs under `/bin/sh`, which is bash on macOS. Linux CI uses dash, where `echo` handles backslash escapes differently, so a difference shows up only in CI.
   - Size: S.
   - Depends on: none.
   - First step: prefer `/bin/dash` in `writeStub` when it exists. Then add the unit test for the "still exists" check on the skipped counter `s` in the directory listing.

7. **[#234](https://github.com/bmcreations/loupe/issues/234) Speed up iOS archive extraction on large bundles by reusing `os.Root` handles**
   - Why: since #231 every `Lstat` and `OpenFile` walks from the bundle root, and a 20,000-file bundle went from about 1.9 s to 4.8 s to unpack. The issue marks it low priority until real bundles show latency.
   - Size: S to M. Child `*os.Root` handles need a bounded cache to stay under fd limits.
   - Depends on: none.
   - First step: measure on a real `.app` bundle in `internal/target/ios/appinstall.go` before adding a cache.

## In flight / open PRs

These have work open. Don't start them from this page.

1. **Cloud device providers: [#254](https://github.com/bmcreations/loupe/pull/254) (framework and `/api/cloud`), [#255](https://github.com/bmcreations/loupe/pull/255) (AWS Device Farm), [#256](https://github.com/bmcreations/loupe/pull/256) (Sauce Labs), [#257](https://github.com/bmcreations/loupe/pull/257) (BrowserStack), [#258](https://github.com/bmcreations/loupe/pull/258) (Limrun, draft), [#259](https://github.com/bmcreations/loupe/pull/259) (Argent Cloud, draft)**
   - State: held. The provider PRs are based on #254's branch, so it lands first.

2. **Linux host: [#177](https://github.com/bmcreations/loupe/pull/177) (serve Android from a Linux host, run under systemd) and [#204](https://github.com/bmcreations/loupe/pull/204) (plan an `x86Sim` target for Linux hosts and Ubuntu CI)**
   - State: held. These are the work behind [#111](https://github.com/bmcreations/loupe/issues/111) and [#116](https://github.com/bmcreations/loupe/issues/116) below.

3. **Loupe Share**
   - State: in flight, with no public PR or issue to link. It intersects [#113](https://github.com/bmcreations/loupe/issues/113), since sharing a device with someone else needs a holder that isn't the shared token. Settle how the two fit before ranking #113.

4. **AVD microphone**
   - State: PRs [#73](https://github.com/bmcreations/loupe/pull/73) (boot AVDs with the emulator's gRPC service) and [#74](https://github.com/bmcreations/loupe/pull/74) (`GET /api/mic`) are closed. Microphone support will be revisited fresh, so nothing is queued.

## Needs a decision

1. **[#113](https://github.com/bmcreations/loupe/issues/113) Scope tokens per holder**
   - Why: everyone with the shared token can drive every target, the trace can't tell holders apart, and an extension can't tell who called it. That blocks giving anyone view-only access.
   - Size: L. It touches auth, the trace, the extension proxy and pairing; the issue gives no estimate.
   - Depends on: none, but settle it together with Loupe Share (above).
   - Decision: which scopes exist (the issue names view-only, drive, admin and per-extension) and how pairing issues a scoped session.
   - First step: write the scopes against the routes in `docs/agent-api.md`.

2. **[#250](https://github.com/bmcreations/loupe/issues/250) Explore decoupling loupe and Handset releases**
   - Why: Handset bundles a pinned `loupe` and compares `GET /api/version` against it, so a loupe fix reaches users only through a new Handset build, signing and release.
   - Size: M for the design doc. The follow-up work (a compatibility contract on `/api/version`, signed release artifacts, an update and rollback flow, `simcap` versioning) is unsized.
   - Depends on: none.
   - Decision: which route to take: a managed sidecar updater, Homebrew or system `loupe` detection, or a Sparkle or delta channel.
   - First step: the short design doc the issue asks for, before any change to `release.yml` or `/api/version`.

3. **[#115](https://github.com/bmcreations/loupe/issues/115) Design exploration for non-technical people, as an extension**
   - Why: a designer or PM could try an app on a real device without a dev setup. The issue marks it low priority.
   - Size: L, and it is not sized in the issue. It needs a place for extensions in the web client and presets from the web UI.
   - Depends on: #113, so this person can't drive every device.
   - Decision: whether spec-compare can run without Claude, with the extension holding its own Figma token.
   - First step: settle that decision. It stays an extension, not loupe core.

## Needs hardware

Both entries have a held PR (see In flight).

1. **[#111](https://github.com/bmcreations/loupe/issues/111) Run loupe on a Linux host, Android first**
   - Why: it is the smallest step past macOS for hosting devices on a CI runner or cloud VM. loupe builds for linux/amd64 but has never run there.
   - Size: unknown until run. The issue lists four known macOS-only pieces (`ps -axww`, `lsof`, no keep-awake, launchd only), and running it may turn up more.
   - Depends on: none. [#177](https://github.com/bmcreations/loupe/pull/177) is the open attempt.
   - Hardware: a Linux machine with adb on PATH and a USB device or AVD.
   - First step: run `loupe -no-simulators -no-ios-devices -addr 127.0.0.1:18456` there and fix what breaks. Then add a systemd unit and a Linux row to `docs/getting-started.md`.

2. **[#116](https://github.com/bmcreations/loupe/issues/116) Spike: serve an iOS simulator from a Linux host**
   - Why: it would put iOS simulators on a Linux host. The candidates the issue found are unconfirmed, and none is known to expose what simcap needs.
   - Size: M for the spike. Any resulting work is unsized.
   - Depends on: #111 for the server side. [#204](https://github.com/bmcreations/loupe/pull/204) is the open plan.
   - Hardware: a Linux host able to run the candidate simulator.
   - First step: check whether the leading candidate exposes frames, touch and keyboard input, and an accessibility tree (`docs/ios.md` describes what simcap provides today).

## Carried over without an issue

Pull-based PR previews have no issue yet: the planned `docs/pr-preview-pull.md`
was never written. Open an issue before ranking it here. The simulator rotation
spike from the old list is done and no longer a gap.
