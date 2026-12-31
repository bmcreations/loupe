# Loupe for VS Code

Watch the Android or iOS device your coding agent is using beside your code.
Open **Loupe** in the secondary side bar, or in the Activity Bar on older
versions of VS Code.

## Connect to Loupe

The extension needs a [Loupe server](https://github.com/bmcreations/loupe/blob/main/docs/getting-started.md)
newer than v0.17.0. On a Mac, install it with Homebrew and run `loupe setup`.
If you already have it, run `brew upgrade loupe`.

```sh
brew install bmcreations/tap/loupe
loupe setup
```

The extension adds a viewer. To let your agent drive devices, accept
**Connect VS Code?** during setup and approve the MCP server in VS Code.
If setup can't find the `code` command,
[register the server manually](https://github.com/bmcreations/loupe/blob/main/docs/getting-started.md#vs-code).

Open **Device** in the Loupe view. If the local server is stopped, click
**Start Loupe**. If the view asks you to update Loupe, update the server.

## Follow an agent

By default, the view follows the most recent agent activity. To keep watching
one session while other agents work, set `loupe.follow` to `session:<id>`.
Set it back to `active` to follow activity again.

Run **Loupe: Copy flag for agent** and paste the details into your agent's
chat. The screenshot link requires Loupe authentication.

## Find a node's likely source

Inspect the screen and click a node. A Compose node that knows its own line
opens it. Any other node with an identifier or a label offers **Find likely
source**, which searches the local folders of your workspace for those words,
such as a SwiftUI `accessibilityIdentifier` or `Text("…")`. A text field is
searched by its identifier only, so that what was typed stays out; without one
it has no button.

It is a guess. One match opens, several are listed, and none says so. Text that
comes from data, and views from binary dependencies, are not found.

The button needs a server and a local `loupe` command newer than v0.18.0, and a
workspace folder on this machine; a remote workspace has no button.

## Connection settings

The extension tries `https://localhost:18456`, then `http://127.0.0.1:18456`.
For a remote server, start it yourself and set `loupe.url` to its HTTPS address
using the hostname on the certificate.

Set `loupe.tokenFile` if your token is outside `~/Library/Caches/loupe/token`.
The `LOUPE_TOKEN` environment variable takes precedence over the file.
