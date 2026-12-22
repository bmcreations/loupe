# `loupe setup`

Status: approved by the owner on 2026-12-21 ("go ahead and build loupe setup").

## Problem

After `brew install`, a new user still starts the service, opens a URL with the
master token in it, installs simcap if they want iOS, and picks one of two ways
to connect Claude Code. Each step is documented in a different place, and
nothing tells them which one they missed.

## What it looks like

```
$ loupe setup
✓ Service      running on http://localhost:18456
✓ Android      adb and the android CLI found
✗ iOS          simcap is not installed
               Runs: brew install --HEAD bmcreations/tap/simcap
                     brew services restart loupe
               Install it now? [y/N] n
✗ Claude Code  installed, not connected to loupe
               Runs: claude plugin marketplace add bmcreations/loupe
                     claude plugin install loupe@loupe
               Connect it now? [Y/n] y
✓ Claude Code  connected. Start a new session to use it.

Opening loupe in your browser.
```

- It prints every command before asking to run it.
- Running it again skips what is already done.
- `loupe setup --check` changes nothing, prints the same list and exits 1 if
  the service is down or no platform works. A missing simcap alone is not a
  failure for someone who only uses Android.
- Without a terminal it behaves as `--check`, so a script never hangs on a
  question.

## Steps, and what each one reuses

`setup` is a client of the running server, like `loupe pair` and `loupe share`.
It adds no second installer and no second dependency check.

| Step | How it checks | What it offers |
|---|---|---|
| Service | `GET /api/auth`, which needs no token | `brew services start loupe` for a Homebrew install. For any other install, it prints the command to run and stops |
| Android | `GET /api/android/cli` | The existing `POST /api/android/cli`, which installs the CLI and adb in the background |
| iOS | `GET /api/devices/options` lists `ios` only when the server found a working simcap | The two brew commands, if Xcode is installed. Otherwise it says Xcode is needed |
| Claude Code | `claude` on `PATH`, then its plugin and MCP lists | The plugin. An existing `claude mcp add` entry counts as connected, because having both lists every tool twice |
| Other agents | Not detected | Prints `loupe mcp` as the command to register |
| Browser | None | Opens a one-use sign-in link |

The service check comes first because the Android and iOS checks need the
server's own answer. A service started by launchd has a different `PATH` from
the user's shell, so finding `adb` in the shell proves little.

## The sign-in link

The quick start and the Homebrew caveats currently open
`/?token=<master token>`. The server redirects to strip it, but it has already
been a process argument and part of a URL.

`setup` would mint a one-use pairing code and open `/pair#code=<code>`. The
page reads the code from the fragment, clears it, and redeems it at
`/api/pair` with `kind: "browser"`. Codes, redemption and revocable sessions
exist today. The page doesn't: `loupe share` has one, but it is served by the
share process, not by the server.

A browser that is already signed in keeps its session, so running `setup` again
doesn't add one each time. A server without the page gets the token URL.

This is the only server change in the spec. It touches sign-in, so it needs a
security review and its own PR. `docs/security.md` says a paired browser cannot
open `/wt` yet, so this browser would stream over WebSocket.

## Left out

- **Phone access.** It needs HTTPS and a reachable address, and the right
  answer depends on the user's network. `setup` ends with a link to
  `docs/getting-started.md`.
- **Creating a device.** The browser already has New device.
- **Installing Xcode or an Android system image.** Both are large downloads.

## Order of work

1. `loupe setup` with every step except the browser, plus `--check`. Until
   step 2 it opens the page the way the quick start does now.
2. The `/pair` page, and `setup` switching to it.
3. The README quick start and the caveats in `.goreleaser.yaml` become
   `brew install` followed by `loupe setup`. This waits for a release that has
   the command.

## Decisions for the owner

| Question | Proposed |
|---|---|
| Plugin or `claude mcp add` for Claude Code? | Plugin. Only it receives flags in headless sessions |
| Default answer for each prompt? | Yes for the service and Claude Code, no for the Android tools and simcap, which download or build software, and for a loupe plugin that is installed but disabled |
| Is WebSocket acceptable for a browser signed in by code? | Yes on localhost. If not, step 2 waits for `/wt` to accept sessions |
