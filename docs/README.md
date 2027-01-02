# loupe docs

The top-level `README.md` says what loupe does. Start with
[getting-started.md](getting-started.md) to run it.

## Using it

| Doc | What's in it |
| --- | --- |
| [getting-started.md](getting-started.md) | From a clone to a device on your phone, a launchd service and a connected agent |
| [getting-started.md#5-connect-an-agent](getting-started.md#5-connect-an-agent) | Setup for [T3 Code](getting-started.md#t3-code), [Claude Code](getting-started.md#claude-code), [Claude Desktop](getting-started.md#claude-desktop), [Codex](getting-started.md#codex), [Antigravity](getting-started.md#antigravity), [Cursor](getting-started.md#cursor-now-grok-build), [Windsurf](getting-started.md#windsurf-now-devin-desktop) and [VS Code](getting-started.md#vs-code) with its extension |
| [running.md](running.md) | Every flag, the settings file, reading the stats overlay, tests and probes |
| [targets.md](targets.md) | AVDs (boot, pause, idle shutdown, reset, New device), the Android phone keyboard, the clipboard, device frames |
| [ios.md](ios.md) | iOS simulators through simcap (slim mode, idle freeze/shutdown, WebView/bar hit-tests), physical iPhones and iPads (USB & Wi-Fi), and signing |
| [security.md](security.md) | What the token protects and what it doesn't, pairing a device, sessions and revoking them, and sharing one device through a tunnel |
| [cloud.md](cloud.md) | Cloud device providers: session limits, stops and forced drops, what a provider author hooks into, and per-provider notes |
| [ci.md](ci.md) | loupe and a device on a GitHub-hosted runner: which device runs where, the limits, measured boot times |
| [../action/README.md](../action/README.md) | The GitHub Action that installs a PR's APK and links the PR to the device |
| [../action/setup/README.md](../action/setup/README.md) | The GitHub Action that starts loupe and a device on a hosted runner |

## Agents

| Doc | What's in it |
| --- | --- |
| [agent-api.md](agent-api.md) | Every device route under `/api/*`, tap by text and `/api/sequence`, claims and the human hold, the `/api/shares` routes and what a scoped session may call |
| [cli.md](cli.md) | `loupe <command>`: the MCP tools as shell commands, `loupe setup`, `loupe share`, and how claims last between them |
| [flows.md](flows.md) | Check YAML flows locally with `loupe flow check`, including variables, secrets and retry limits |
| [mcp.md](mcp.md) | `loupe mcp` and its tools, the `share` tool and scoped tokens, and pushing flags into Claude Code over channels |
| [flags.md](flags.md) | A person flagging a screen or interrupting an agent, and where a flag can be sent |
| [recording.md](recording.md) | Recording a target's encoder output to MP4 |
| [api.schema.json](api.schema.json) | Request and response schema for the agent API |

## Extensions

### Using one

| Doc | What's in it |
| --- | --- |
| [getting-started.md](getting-started.md#6-add-liveswap) | Adding liveswap with `loupe ext add`, launching an app with and without it, and calling `apply` after an edit |
| [getting-started.md](getting-started.md#7-add-slipway) | Adding Slipway, enabling build jobs for a project and opening the first install link on your phone |
| [extensions.md](extensions.md#managed-extensions) | What `ext add` does: the repo shape loupe builds, which commit it runs, where it keeps the copy, restarts, and who may add one |
| [cli.md](cli.md#adding-an-extension) | `loupe ext add` and `ext remove`, what they print, and the master token they need |
| [mcp.md](mcp.md#tools) | The `list_extensions` and `call_extension` tools, which the CLI runs as `ext list` and `ext call` |

### Writing one

| Doc | What's in it |
| --- | --- |
| [extensions.md](extensions.md) | The v0 contract: registering, the `/api/ext` proxy, launch-time injection, the security model |

## How it works

| Doc | What's in it |
| --- | --- |
| [architecture.md](architecture.md) | Package layout, transports, deployment under launchd, auth, configuration, adaptive bitrate, telemetry, known gaps |
| [protocol.md](protocol.md) | The session wire protocol between the server and its viewers |
| [remote-targets.md](remote-targets.md) | Driving devices attached to another machine through a peer server |

## Working on loupe

| Doc | What's in it |
| --- | --- |
| [Open issues](https://github.com/bmcreations/loupe/issues) | Open bugs, enhancements and work ready to pick up |
| [releasing.md](releasing.md) | Tagging a release, the Homebrew formula, and why simcap builds from source against Xcode's CoreDevice |
