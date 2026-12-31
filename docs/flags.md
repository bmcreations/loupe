# Flags

A flag is how a person watching a device tells an agent what is wrong on
the screen, and an interrupt is how they stop it. Agents read flags through
these routes or through `loupe mcp` ([mcp.md](mcp.md)). Claims and the human
hold, which flags interact with, are in [agent-api.md](agent-api.md).

## Raising a flag

In the Mac app, ⌘-drag on the picture boxes an area and ⌘-click flags the
whole screen; the note card opens beside the box on release. The Device menu
and toolbar (⌥⌘F) arm the same drag. The web client's More menu starts one on
the focused pane.

- The note is optional.
- "Watch while I reproduce it" keeps the flag open until the person presses
  Stop. If `DELETE /api/flags` removes it first, Stop clears the pill and
  says the flag was deleted.
- The card says whether any agent is listening. Its "Send to" menu, on every
  flag and interrupt, starts on the session holding the target and lists the
  listening sessions, "Every agent", which sends no `to` and so reaches the
  one session loupe picks (below), and the T3 Code threads below.
- The web card's "Send to" menu starts on "Auto", naming the session loupe
  would pick, when there is one, and otherwise asks the person to pick. It
  lists the listening sessions and the holder, "New thread in" each T3
  project, and the commands and webhooks in `destinations.json`, and
  remembers the last one picked. The toast names who got the flag.

Flags are the person's signal, like the clipboard: neither claims nor the
human hold gate them, and reading one claims nothing.

## Routes

`POST /api/flags?target=` takes `{note, region, watch, kind, to}`.

- `region` is `[left, top, right, bottom]` as fractions of the picture.
- The server keeps the screen as it was: a screenshot with the region outlined
  in red, the interactive UI tree, the region in device pixels, and
  `claimedBy`, the agent holding the target then through this server. A holder
  whose claim was taken through another loupe server on the Mac is left out, so
  a flag with no `to` is picked for as if nobody held the target
  ([agent-api.md](agent-api.md#claims)).
  A failed capture is recorded
  on the flag (`screenshotError`, `uiError`) rather than failing it.
- The flag is stored, and long-polls answer, as soon as the post is checked.
  The screenshot and tree are captured after that, which takes seconds on a
  slow device. Until they land, `start.pending` is true and the post's own
  answer carries no screenshot. Their landing is a new revision of the flag.
  `loupe mcp` pushes an interrupt before it and a raised flag after it
  ([mcp.md](mcp.md#flags-over-channels)).
- `regionNodes` lists up to six labelled nodes the region covers, at least
  half of each node inside it, in reading order; with none, the smallest
  labelled node holding the region's centre. They are set when the start
  screen lands. A watch's end recomputes them
  from the end screen. Unlike the tree, the list (`GET /api/flags`) keeps
  them.
- `to` picks the destination:

  | `to` | Goes to |
  | --- | --- |
  | omitted | one session loupe picks, as `for` |
  | `{agent, session}` | that session alone, as `/listeners` names it |
  | `{t3Thread}` or `{t3Project}` | T3 Code |
  | `{command}` or `{webhook}` | an entry in `destinations.json` |

- With no `to`, loupe picks one session and records it as `for`: the
  target's holder through this server, else the only session listening, else
  the session whose last agent API call was about the target in the last 15
  minutes, not counting the poster. Only a session that sends
  `X-Loupe-Session` counts. `loupe mcp` pushes the flag to that session alone.
- When none fits, the flag is refused with 409 `code: "toRequired"` and
  nothing is kept. The error carries `listeners` and `active` as `/listeners`
  names them; send it again with a `to`. A `t3Project` starts a new thread.
- An interrupt is picked for the same way, also when its `to` is T3, a
  command or a webhook, and `loupe mcp` pushes its start to `for` alone. It is
  never refused: when none fits it has no `for`, no session is pushed its
  start, and it still stops input on the target ([Interrupts](#interrupts)).
- `GET /api/flags` says `picksFor: true` on a server that does this.

`POST /api/flags/end?id=` ends a watch. It adds the person's input since the
flag (`events`, device pixels) and a second snapshot.

- A watch left open ends itself after 10 minutes.
- An interrupt's end may carry `{note, region}` and `to`, the session picked
  while the person wrote.
- An interrupt with no `for` picks again at its end, unless it or its end
  names a session, so a session that began driving since gets it. When none
  fits and the end carries a note or region, the end is refused with the same
  409 and the interrupt stays open. An end with neither, as Cancel sends,
  always ends it.
- `eventsTruncated` is set when the session's 256-event ring dropped some, or
  the session restarted.

Reading:

- `GET /api/flags` lists flags without UI trees. `?after=<rev>&waitMs=`
  long-polls for the next change; `?id=` reads one in full. The server keeps 32.
  A list never waits for a capture, so a flag can appear first with
  `start.pending` and again once its screen lands.
- `?id=` waits up to 5 seconds for the start capture, then answers with what
  it has: `start.pending` still true when the capture is running, or
  `screenshotError` and `uiError` when it failed. A read carrying
  `X-Loupe-Viewer` does not wait.
- `GET /api/flags/shot?id=&which=start|end` is the PNG. `start` waits for its
  capture the same way, and answers 404 saying it is pending when it is not in
  yet.
- Ending a watch or an interrupt waits for its start capture first.

Clearing: `DELETE /api/flags?id=` removes one flag and `DELETE /api/flags?target=`
every flag on a target ([agent-api.md](agent-api.md)). An interrupt the agent it
stops has not read is not deleted: the call answers 409 `code: "unreadInterrupt"` with the
flag's `id` and deletes nothing, including a target's other flags. Read it
first.

`GET /api/flags/listeners?target=` is who is listening for flags now:

- Each session long-polling `/api/flags` (`waitMs`), now or in the last 5s,
  with `holds` set on the one holding the target.
- `claimedBy`, and `holder`: that session as a `to`, listening or not. Both
  name only a holder that claimed through this server.
- `pick`: the session a flag with no `to` from this caller would go to now,
  as a `to`. Absent when none fits, so such a flag would be refused.
- `active`: sessions that called the agent API in the last 15 minutes without
  waiting on flags, with `target` and `idleMs`. A flag can be sent to one, but
  it sees it only when it checks (an interrupt still stops its next input).

The listing says only that a `loupe mcp` is connected, not that Claude Code
registered its channel.

`GET /api/flags/destinations` lists where a flag can go:

- `t3`: the threads of each project in the `t3Projects` setting, as
  `{error, projects: [{path, name, error, threads: [{id, title, status,
  provider, model, updatedAt}]}]}`. Newest first, 10 per project, finished
  threads included. Absent when no projects are set. The listing can be a few
  seconds stale.
- `commands` and `webhooks`: `destinations.json`'s entries as `{name, label}`
  only.
- `error`: why `destinations.json` was refused.

## Sending to T3 Code

The server delivers the flag itself, as a message that stands alone, so the
thread can run any provider and may never have touched loupe.

- When the flag is complete (at once, or when its watch or interrupt ends), it
  writes the screenshots, UI tree and recorded input to
  `~/Library/Caches/loupe/flags/<start>-<id>/`, keeping the newest 32.
- It sends the note, the box, the target and those paths to the thread as its
  next turn, or starts a new thread in a project. It does not interrupt a
  thread mid-turn.
- The message leads with the note and asks the agent to start its reply with the
  screenshot as a Markdown image.
- The outcome lands on the flag as `delivery: {state: sending|sent|failed,
  error, thread, dir}`.
- `t3Projects` paths must match T3's projects exactly. A `t3Project` that is
  not in the setting is refused.
- `loupe mcp` pushes no plain flag sent to T3.
- An interrupt sent to T3 still stops input on the target, as one with no `to`
  does, and `loupe mcp` tells the session in `for`. The driver re-checks the
  screen.

## Sending to a program or a webhook

`destinations.json`, beside the settings file, names programs a flag can run
and webhooks it can post to. It is a file of its own, not a setting. The
server reads it on each use and never writes it, and refuses it when group or
others may write it, or another user owns it.

```json
{
  "commands": [
    {"name": "claude", "label": "Claude Code (new run)",
     "program": "/Users/me/.local/bin/claude", "args": ["-p"],
     "dir": "/Users/me/dev/app", "timeoutSec": 1800},
    {"name": "codex", "label": "Codex (new run)",
     "program": "/opt/homebrew/bin/codex", "args": ["exec", "-"],
     "dir": "/Users/me/dev/app"},
    {"name": "claude-live", "label": "Claude Code (in Terminal)",
     "program": "/Users/me/.local/bin/claude", "args": ["{text}"],
     "dir": "/Users/me/dev/app", "terminal": "Terminal"}
  ],
  "webhooks": [
    {"name": "triage", "url": "https://hooks.example.com/flag",
     "headers": {"Authorization": "Bearer …"}}
  ],
  "feedback": {"webhook": "triage"}
}
```

`feedback` names where agents' reports from `submit_feedback` go
([mcp.md](mcp.md#feedback)): one command, one webhook, or a T3 Code project.

```json
"feedback": {"t3Project": "/Users/me/dev/loupe", "worktree": "main"}
```

- `t3Project` starts a thread in that project, which must also be in the
  `t3Projects` setting. The thread runs in a new worktree off `worktree`
  (default `main`), never in the project folder, and is asked to check the
  report against the code, fix it with a test and open a pull request.
- Reports start at most 3 threads an hour. A fix thread that drives loupe
  can file a report of its own, and past the cap a report stays on the Mac.
- A loupe older than this key refuses the whole file, flags' entries
  included.

**Commands**

- `program` and `dir` are absolute paths. It runs without a shell, in the
  flag's directory unless `dir` says otherwise.
- The flag's message arrives on stdin. The environment is the server's minus
  every `LOUPE_` variable, plus the command's `env`.
- Arguments may hold `{id}`, `{target}`, `{dir}`, `{message}` (the message as a
  file), `{start}`, `{end}`, `{ui}`, `{events}` and `{text}` (the message
  itself).
- With `terminal` set to an app name, the run opens in a new window of that app
  so the person can watch and answer it, and `Opened in <app>` is recorded as
  delivered. The program then has the window's input, so pass the message with
  `{text}`.
- A command named as `feedback` gets the report on stdin and may use only
  `{id}`, `{target}`, `{dir}`, `{message}` and `{text}`: a report has no
  screenshots, UI tree or events. `{text}` opens with the server's words, as
  it does for a flag.
- `timeoutSec` defaults to 600, at most 3600. `delivery` stays `sending` until
  the program exits, then carries the end of its output as `output`.

**Webhooks**

- POSTed `{flag, message, start, end}` with the screenshots as base64, since the
  receiver usually can't reach this server.
- `https` only, or plain `http` to localhost. Redirects are not followed.
- A feedback webhook is POSTed `{text, feedback}`: the report as Markdown and
  as its record.

A command or webhook counts as a T3 thread does for interrupts and for
`loupe mcp`.

## Interrupts

An interrupt (`kind: "interrupt"`) stops an agent mid-task. The Mac app sends
one on a ⇧⌘-drag, or from "Stop agent & flag" on the driving banner.

- It is posted when the person starts, before they write anything, and stays
  open like a watch.
- The posting viewer (`X-Loupe-Viewer`) holds the target with no window until
  the end, capped at 10 minutes. The end takes the note and region, and the hold
  then runs out over the usual window.
- From the post until the holder reads the ended flag (`GET /api/flags?id=` with
  its headers, or the `flag` tool), its input answers 409 `code: "interrupted"`
  with the flag's `id`. Pointing (`move`) is not refused. The stop begins
  before the start screen is captured, and a read lifts it only once the end
  screen is in.
- When nobody held the target, every agent is refused until one reads it. A
  holder that claimed through another loupe server counts as nobody here, as
  for `claimedBy`.
- On [another server's target](remote-targets.md#claims), it stops agents that
  drive the target through the server it was raised on, and is read there.
- `loupe mcp` pushes the interrupt only to the session in `for`
  ([Routes](#routes)). Who is refused does not depend on who was told.
- An interrupt with `to` stops that session instead, whoever holds the target. A
  `to` on its end moves the stop onto that session, and `loupe mcp` tells the
  session it pushed the interrupt to, when that is another session, that it
  may go on (`state=released`).
- Reading mid-interrupt lifts nothing, so the agent decides from the device as
  the person left it whether its plan still applies.
- A newer interrupt on the target replaces the older one.
- `DELETE /api/flags` refuses an interrupt until it is read (409
  `code: "unreadInterrupt"`), so deleting it is no way around reading it.
- A read carrying `X-Loupe-Viewer` is a person's app, such as the Mac app
  following a delivery, and lifts nothing.
