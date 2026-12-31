# Loupe for VS Code

Watch the Android or iOS device your coding agent is using beside your code.
Open **Loupe** in the secondary side bar, or in the Activity Bar on older
versions of VS Code.

## Install the extension

You need VS Code 1.90 or later. A
[Loupe release](https://github.com/bmcreations/loupe/releases) that includes the
extension attaches `loupe-vscode-<version>.vsix` and
`loupe-vscode-<version>.vsix.sha256`. Download both, then in that folder check
the file and install it. The commands use 0.18.0; set `version` to the number
in your file names. For [likely source](#likely-source), the extension, Loupe
server and local `loupe` command must all be newer than v0.18.0.

```sh
version=0.18.0
shasum -a 256 -c "loupe-vscode-$version.vsix.sha256" &&
  code --install-extension "loupe-vscode-$version.vsix"
```

Without the `code` command, run the `shasum` line, then **Extensions: Install
from VSIX…** from the Command Palette.

To package it from a clone instead, you need Node.js 22 or later. Run this at
the clone's root, then install `~/Downloads/loupe.vsix` the same way:

```sh
(cd editors/vscode && npx -y @vscode/vsce package --no-dependencies -o ~/Downloads/loupe.vsix)
```

The extension runs on the machine that shows the VS Code window, so install it
there, including when the workspace is remote.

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
**Start Loupe**.

## Follow an agent

By default, the view follows the most recent agent activity. To keep watching
one session while other agents work, set `loupe.follow` to `session:<id>`.
Set it back to `active` to follow activity again.

Run **Loupe: Copy flag for agent** and paste the details into your agent's
chat. The screenshot link requires Loupe authentication.

## Find a node's source

Open the folder that holds the app's code. In the view, open **More**, then
**Inspect**, and click a node on the picture or in the tree. The node's card
shows at most one of these sources:

| Row | What it means | What you need |
|---|---|---|
| **source** | The file and line Compose reports for this node. Click it to open the file. | A debuggable Android app and **Compose names** turned on |
| **source**, with a **component** row | The file and line where the React component that rendered this node is defined. Click it to open the file. | A React Native development build and **React sources** turned on |
| **likely source** | A guess. **Find likely source** searches your files for the node's identifier and label. | A local workspace folder |

### Exact source

**Compose names** is in the Inspect panel and is off until you turn it on. It
makes each refresh take longer, and the first read of an app can download the
Compose inspector from Google's Maven repository. If the read fails, the panel
says why, such as `app is not debuggable`.

Only a node whose bounds match a composable gets a **source** row. If several
files in the workspace have that name, you pick one. This works in a remote
workspace too.

### React Native source

**React sources** sits beside **Compose names** and needs all of these:

- A Loupe server newer than v0.18.0.
- The Metro extension, in a version that serves `sources`, running on the
  server's machine. [Metro extension](https://github.com/bmcreations/loupe/blob/main/docs/extensions.md#metro-react-native-logs)
  has the install steps.
- Metro on port 8081 of that machine, with a development build of the app
  connected to it.

1. Open the app's project folder, or its repository's root.
2. In **Inspect**, turn on **React sources**.
3. On an iOS simulator, leave the list at **Match by simulator name**. On
   anything else, choose the app from the list. Nothing is read until you do.
4. Click a node, then its **source** row.

The row opens the component's definition, not the place that uses it. Only
components from your project count, not ones in `node_modules`. A node gets the
row when its bounds match one component's, so let scrolling and animations
finish, then refresh.

Refreshing with **React sources** on can attach a debugger to the app.
Closing **Inspect**, switching devices or losing the selected page turns
the option off. If Metro reuses the page id for another app, turn **React
sources** back on and choose the app again, even on a simulator. Choosing
an app requires a Metro extension that reports page identities. Older
versions still support **Match by simulator name**.

### Likely source

**Find likely source** appears on a node that has no **source** row and has an
identifier, text or description to search for. It finds things such as a SwiftUI
`accessibilityIdentifier`, `Text("…")` or an Android string resource. A password
node, a text input Loupe recognizes, and any node inside either send identifiers
only, so what was typed stays out. Such a node has no button unless it has an
identifier of its own.

The button needs all of these:

- A Loupe server newer than v0.18.0.
- A `loupe` command newer than v0.18.0 on this machine, even when `loupe.url`
  names a server elsewhere. The extension uses the first it finds: `LOUPE_BIN`,
  the helper inside Handset.app, `PATH`, `~/.local/bin`, then the Homebrew
  folders.
- A workspace folder on this machine. A remote workspace has no button.

After you upgrade either one or add a folder, run
**Developer: Reload Window**.

One match opens, several are listed, and each is labelled a guess. The search
reads source and string files, and skips hidden, build and dependency folders.
It won't search your home folder or a disk's root, so open the project folder.
Text that comes from data, and views from binary dependencies, are not found. A
search has a time limit; when it stops early, the list says it may be
incomplete.

## Privacy

- The extension reads the Loupe token from `LOUPE_TOKEN` or `loupe.tokenFile`
  and sends it only to the Loupe server it connects to. The view gets a one-use
  pairing code, not the token.
- **Find likely source** sends the node's identifier, text, description and
  parent identifier to the local `loupe` command, which searches on this
  machine. Password nodes, the text inputs Loupe recognizes and the nodes inside
  them send identifiers only.
- **Copy flag for agent** is separate, and those limits don't apply to it. It
  puts the flag's note, its UI nodes (including their text and descriptions) and
  a screenshot link on your clipboard. These may hold sensitive text from the
  screen, so don't assume any of it is masked. Read it before you paste it into
  a chat.

[Security: the VS Code extension](https://github.com/bmcreations/loupe/blob/main/docs/security.md#the-vs-code-extension)
has the details.

## Connection settings

The extension tries `https://localhost:18456`, then `http://127.0.0.1:18456`.
For a remote server, start it yourself and set `loupe.url` to its HTTPS address
using the hostname on the certificate.

Set `loupe.tokenFile` if your token is outside `~/Library/Caches/loupe/token`.
The `LOUPE_TOKEN` environment variable takes precedence over the file.

## Troubleshooting

| What you see | What to do |
|---|---|
| **Install Loupe to start a local server.** | [Install Loupe](#connect-to-loupe), then click **Retry**. For a server elsewhere, set `loupe.url`. |
| **Loupe is stopped.** | Click **Start Loupe**. |
| **Update loupe to use this view** | Upgrade and restart the server (`brew upgrade loupe`, then `brew services restart loupe` for the Homebrew service), then run **Developer: Reload Window**. |
| **Could not open Loupe.** | Click **Show log**, find the line in the table below, fix it, then click **Retry**. |
| **No `<file>` in this workspace** | Open the folder of the project that built the app. |
| **No likely source found.** | Open the project folder, not your home folder. The text may come from data or a dependency. |
| **No likely source found before the search stopped.** | Open a smaller folder, such as the app's module. |
| No **source** row | Turn on **Compose names** (debuggable Android apps) or **React sources** (React Native development builds), and check the panel for an error. |
| **The Metro extension is not running.** | Install or start it on the Loupe server's machine, then turn on **React sources** again. |
| **Metro has no app connected.** | Start Metro on port 8081, open the development build, then turn on **React sources** again. |
| No **Find likely source** button | Check the [requirements](#likely-source), then reload the window. |

Log lines in the **Loupe** output channel:

| Log line | What to check |
|---|---|
| `Check loupe.url and the server certificate.` | The address answers, is a Loupe server, and its certificate matches the hostname. |
| `loupe start failed. Check the Loupe service log.` | The server's own log. `loupe setup` checks the service. |
| `Loupe did not respond after starting.` | The server's log, and that nothing else uses its port. |
| `Could not read the Loupe version. Check loupe.tokenFile or LOUPE_TOKEN.` | The token is this server's token. |
| `Pairing failed. Check that the Loupe credential can pair devices.` | Use the server's token. A paired session's token can't pair others. |
| `The Loupe view did not respond.` | The server is still reachable from this machine. |
