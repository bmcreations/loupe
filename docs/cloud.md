# Cloud device providers

loupe can start a device on a cloud provider's account and stream it like a
local one. The routes are in
[agent-api.md](agent-api.md#cloud-device-providers); how a Revyl device
behaves as a target is in [targets.md](targets.md#revyl-cloud-devices). This
page covers what a session goes through, what a provider author hooks into,
and what differs per provider.

Most providers are ADB-tunneled: the provider reserves a device, a tunnel
makes it show up in `adb devices`, and loupe streams it through the same
Android pipeline as a USB phone. Revyl, Argent and Limrun's iOS simulators are
custom targets instead, streamed by provider code.

## Sessions

A session is `starting`, `active`, `stopping` or `failed`. Each provider
holds at most `LOUPE_CLOUD_MAX_SESSIONS` (default 3) sessions that are
starting, active or stopping, unless the provider sets its own limit (see
[Providers](#providers)). A start past the limit answers 409.

A stop that fails leaves the session `stopping`. It still counts toward the
limit, because the device may still bill. loupe retries the stop 5 s after
the failure, doubling up to 5 min, and a plain `DELETE` retries at once.
Sign-out is refused while a session is stopping, since the stop runs as the
signed-in account.

A `DELETE` runs to the provider's answer even if the client disconnects: the
server detaches it from the request and gives it 60 s. A client that times
out therefore does not leave a stop killed halfway. Revyl's own release call
inside a forced drop is detached the same way and bounded at 45 s.

`DELETE …/sessions?key=…&force=1` gives up on a session stuck in `stopping`.
It tries the stop once more, and if that fails it drops the record and the
target anyway and answers with a `warning` that the device may still be
running and billed. Check the provider's console after a forced drop.

## Writing a provider

A provider registers itself from `cmd/loupe` and receives `cloudDeps`: a
state directory, the shared credential store, the manager hooks for adding
and removing targets, the trace, and `ADBBin`.

An ADB-tunnel driver implements `cloud.ADBTunnelDriver`, including
`Preflight`. `Start` calls `Preflight` before it creates a row or reserves
a device, so a missing CLI, a signed-out account or a bad request is the
HTTP error rather than a 202 and a failed row.

Register an unverified provider with `addExperimentalCloudProvider` in
place of `addCloudProvider`. The server only calls its factory when enabled
with [`-experimental-cloud`](agent-api.md#cloud-device-providers).

- **`cloudDeps.ADBBin`** is the `-adb` flag as given, in the form
  `android.ADB.Path` takes; empty means adb on PATH. A provider that runs adb
  itself (to `adb connect` a tunnel, say) must use it, so it talks to the
  same adb server as loupe.
- **`cloud.ADBTunnelConfig.MaxSessions`** set above 0 is the provider's own
  session limit. `LOUPE_CLOUD_MAX_SESSIONS` does not raise it, and the 409
  says so instead of naming the variable. Leave it 0 to use the variable.
- **`cloud.TunnelHandle.Serial`** is the serial loupe's adb client addresses
  the device by, as `adb devices` lists it. It need not be the tunnel's local
  address: AWS's devices show up as `12345DFDEVICE`, not `localhost:<port>`.
- **`android.RegisterExternalADBBridge(name, active)`** declares a process
  that may take the adb server port. When track-devices fails six times in a
  row, loupe restarts the adb server with `adb kill-server` and
  `start-server`, at most once every 10 minutes. Through a bridge, that
  kill-server would reach whatever adb server the bridge forwards to. While `active` returns true, the restart does
  nothing: `RestartServer` returns `android.ErrExternalADBBridge`, and the
  trace records `{"kind":"adb","action":"restart-skipped"}`. `active` runs
  without loupe's locks and must not block. Call the returned func when the
  bridge stops; a stale call does not remove a newer registration of the same
  name.

  Even without a registration, the restart asks `lsof` who listens on the
  port before kill-server and leaves alone any process not named adb. Where
  `lsof` is missing or fails (Windows, for one), that check finds nothing, so
  register the bridge rather than relying on it.

## Providers

- **Sauce Labs Real Device Cloud (RDC)** is **experimental** and disabled by
  default. It hasn't been verified against a live Sauce Labs Enterprise org.
  It supports Android only. The `access-api-connect` tunnel uses a fixed port,
  so a second session returns 409 regardless of `LOUPE_CLOUD_MAX_SESSIONS`.

  Set `SAUCE_USERNAME` and `SAUCE_ACCESS_KEY` in the server environment (and
  `SAUCE_REGION` if your org is not in `us-west-1`, e.g. `eu-central-1` or
  `us-east-4`). Start loupe with `loupe -experimental-cloud=saucelabs` or run

  ```sh
  LOUPE_EXPERIMENTAL_CLOUD=saucelabs loupe
  ```

  In another terminal, check the account and device catalog without starting
  a session.

  ```sh
  loupe cloud probe saucelabs
  ```

  **The live probe can incur charges.** With `access-api-connect` and adb
  installed on the server, run

  ```sh
  loupe cloud probe saucelabs --live
  ```

  This starts one session, checks a screenshot, the UI tree and Home button
  input, then requests release. If release is unconfirmed, check the Sauce
  Labs console and stop any running session. Both probes print a redacted
  Markdown report you can paste into GitHub.

- **AWS Device Farm**: `devicefarm-connect device add` stops the local adb
  server and starts a bridge on 127.0.0.1:5037 in its place. loupe's adb then
  talks to the bridge. The provider should register that bridge with
  `android.RegisterExternalADBBridge` while it runs, so adb recovery does not
  kill-server through it. `device remove` and `bridge stop` do not end the
  billed session; only `aws devicefarm stop-remote-access-session` does.
  Remote access is Android 9 and up, in us-west-2 only.
- [BrowserStack Custom Device Lab](#browserstack-custom-device-lab) is
  experimental and disabled by default.
- **Limrun** and **Argent** are drafts and not ready to rely on. Limrun's iOS
  simulators do not handle rotation fully. Argent's targets register but have
  no live video: Argent streams over MoQ and loupe has no MoQ client, so its
  viewer does not open.

  Both save an API key in `cloud-credentials.json`. A new key can be saved
  while a session is stopping, so the retried stop can succeed with it; a
  sign-in is refused (409) only while a session is starting or active.
  Sign-out is refused while one is starting, active or stopping. Limrun also
  accepts a CLI login (`lim login`) in place of a key. Argent's stored key can
  name a different account from the one the `argent-cloud` CLI daemon is
  signed in to.

  Both support `force=1`. The forced drop tries the release once, then drops
  the record, and the `warning` names the Limrun instance or Argent lease
  that may still be billing.

### BrowserStack Custom Device Lab

> **Experimental and disabled by default.** This provider hasn't been tested
> against a live BrowserStack Enterprise organization.

You need dedicated or private Android devices in a Custom Device Lab (CDL)
and the `browserstack` CLI with `device-tunnel`. The public App Automate and
Live device clouds aren't supported.

Set `BROWSERSTACK_USERNAME` and `BROWSERSTACK_ACCESS_KEY` in the server
environment. Start loupe with `loupe -experimental-cloud=browserstack` or
use the environment variable below.

```sh
LOUPE_EXPERIMENTAL_CLOUD=browserstack loupe
```

In another terminal, check the account and catalog without starting a session.

```sh
loupe cloud probe browserstack
```

The live probe starts one session, checks a screenshot, the UI tree and
Home button input, then releases the session. It may incur charges.

```sh
loupe cloud probe browserstack --live
```

Both commands print a redacted Markdown report you can paste into GitHub.
If the probe can't confirm release, check the session in BrowserStack.
