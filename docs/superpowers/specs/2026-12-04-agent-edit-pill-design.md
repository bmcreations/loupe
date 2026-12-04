# Agent transactions and the edit pill

Status: approved by the owner on 2026-12-04 ("yes build it out"). Spans loupe
(the mechanism) and liveswap (the pill).

## Problem

liveswap's `/apply` already compiles every change since the installed build into
one patch, so a multi-file edit reloads once. Two things are missing:

1. Nothing tells the person watching the device that an agent is mid-edit and a
   reload is coming. Alex Hunt's "Agent Transactions" for Fast Refresh
   (x.com/huntie/status/2128628228436918304) is the reference: a purple pill
   under the Dynamic Island reads "Claude is making changes…", turns into a
   check when the update lands, then goes away.
2. There is no "begin" signal. An agent that edits file by file cannot say it
   isn't done.

## Goals

- loupe holds an agent **transaction** per target: begin, end, a lease, the
  agent's name. Any extension or viewer can read it.
- liveswap's loader draws the pill inside the app: working, then a check with
  the apply time, then gone. Visible on a physical device and in loupe's stream.
- Works on iOS simulators, Android, and Revyl iOS. A physical iPhone is out of
  v1: its loader has no `/next` poll (folder mode), so the pill would need a new
  channel. liveswap's `docs/limits.md` lists it.
- A crashed agent cannot leave a transaction or a pill up.
- liveswap still works, without the pill, against a loupe that has no
  transaction route.

## Non-goals

- Take over cancelling a pending apply. The `cancelled` state is reserved in the
  contract, but nothing sets it in v1.
- Applying on file save (watcher mode). Separate spec.
- The faster `/apply` loop (`wait=none`). On hold.
- A pill drawn by loupe's viewer. The pill is in the app's pixels, so viewers
  already see it.
- A release or pin bump. Not authorised yet.

## Constraints

- Extend what exists. loupe already owns agent identity (`X-Loupe-Agent`,
  `X-Loupe-Session`), leases (claims), and the human hold. A transaction is a
  lease with an intent, keyed by target.
- loupe has no push channel to extensions, so liveswap long-polls a new loupe
  route, as its loader already long-polls liveswap's `/next` for 30 s.
- The pill must not take touches, must stay out of the accessibility tree that
  `/api/ui` reads, and must be cleared before `/apply`'s settle screenshots, so
  an agent's verification does not see it.
- `web/` has no build step. Anything reaching a device shell goes through a
  pattern check and `shellQuote`. Every request needs the shared token.

## Approaches

- **Loupe overlay (rejected).** A `pill` kind on `/api/overlays`. Nothing on a
  device in hand, and a new loupe API for a liveswap feature.
- **liveswap only (rejected).** `/begin` and the lease in liveswap. Fastest to
  ship, but Take over cannot reach it, other extensions cannot read it, and the
  lease and agent name duplicate what loupe holds.
- **loupe mechanism, liveswap pill (chosen).** More to ship in order, but each
  side owns what it already knows.

## Contract (frozen; both sides build against it)

All routes need the token and take `?target=<id>`. Identity is `X-Loupe-Agent`
and `X-Loupe-Session`, as for claims.

`POST /api/transactions?target=` with body
`{"text"?: string, "files"?: int, "ttlMs"?: int}`. Opens a transaction for the
caller, or refreshes its lease if the caller already has one. `ttlMs` defaults to
90 000 and is capped at 120 000. 200 returns the transaction. 409 `claimedBy` if
another agent holds a claim on the target. The human hold does not gate it: it is
state, not input.

`DELETE /api/transactions?target=&outcome=done|error&detail=` closes the
caller's transaction. `outcome` defaults to `done`. `detail` is at most 120
bytes. The closed transaction stays readable for 5 s so a waiting reader sees
the end. 404 if the caller has none open.

`GET /api/transactions?target=&after=<seq>&wait=<duration>` returns the target's
current transaction, or `null`, with `seq`. With `after`, it holds until `seq`
passes it or `wait` runs out (default 30 s, cap 30 s) and then answers the
current state. An expired lease changes state and `seq` like any other change.

Settled in the loupe build (PR #207), beyond the text above: `GET` answers an
envelope `{"transaction": <Transaction>|null, "seq": n}`; `POST` and `DELETE`
return the Transaction. A GET whose `after` differs from the current `seq`
answers at once and holds only while they are equal. A second caller's `POST` on
an unclaimed target replaces an open transaction (new `id`); only another
agent's claim refuses. Every change advances `seq`, including expiry and the
drop to `null` after the 5 s window. The store is in memory, and `seq` is
`max(prev+1, now in Unix ms)`, a 64-bit integer.

Transaction:
`{"id","target","agent","session","state","text","files","detail","openedAt","expiresAt","seq"}`.
`state` is `open`, `done`, `error`, `expired` or `cancelled`. Times are Unix
milliseconds.

## Design

**loupe.** A transaction store beside the claims store, one per target, with its
own sequence counter and the same file lock rules as claims if claims persist.
The three routes above; the doc entry in `docs/agent-api.md` and the schema in
`docs/api.schema.json`; `make test` stays green. No viewer change.

**liveswap server.**
- `POST /begin?project=&target=` opens a transaction on loupe, forwarding the
  caller's `X-Loupe-Agent` and `X-Loupe-Session`, with `files` from the changed
  set when it is cheap.
- `/apply` opens one if none is open, then ends it with `done` and the patch's
  `shownMs` as `detail` once the loader reports, or `error` on `needsUpload` or a
  failed build. The rebuild fallback sets `text` to say so.
- A watcher long-polls `GET /api/transactions` for each target a loader is
  polling for, and republishes the state to that loader's `/next` as
  `{pill: {text, state, detail, ttlMs}}`, with `state` of `working`, `done` or
  `error`.
- A 404 from loupe on the route turns the watcher off for that run and logs it
  once. `/apply` still works.
- The server clears the pill before the settle screenshots start.

**liveswap loader.** iOS: a passthrough window above the app's, not an
accessibility element. Android: a view added to the activity's decor view, not
important for accessibility. Shows `working` with a spinner, `done` as a check
plus `detail`, removes a `done` pill after about 1.5 s, and removes any pill
when `ttlMs` runs out. The Revyl iOS loader is the same dylib.

## Left to the builder

- Pill geometry and position under the island or status bar, per platform.
  Colours are not the builder's call: the reference's purple is not ours. Keep
  every colour, radius and duration in one token block per loader so the owner's
  design replaces them in one edit. Until it lands, use a neutral dark pill with
  white text and the system success colour for the check.
- Whether `files` appears in the pill.
- An MCP tool or CLI command for transactions. Default: none, since agents
  reach it through liveswap's `/begin`.
- How the watcher shares one long-poll across several loaders on one target.

## Done means

- loupe: the three routes behave as above in tests (lease expiry, refresh, 409,
  long-poll wake, `after`), `make test` passes, docs updated.
- liveswap: its tests pass against a fake loupe for the watcher, and the 404
  path is covered.
- A person sees the pill appear on `/begin`, turn into a check on `/apply`, and
  go, on at least one iOS simulator and one Android emulator, driven through
  loupe. The report names each device with its UDID or serial and the build
  commit. A screenshot taken by `/apply`'s settle step shows no pill.
