#!/bin/bash
# Supervise the loupe server under launchd.
#
# Two things make this more than a `while true` wrapper:
#
#   1. It runs a COPY of ./loupe, never ./loupe itself. macOS returns ETXTBSY
#      when you write to a running executable, so `make build` would fail for
#      as long as the server was up. Running a copy keeps ./loupe replaceable
#      at any moment.
#
#   2. It watches ./loupe's sha256 and restarts onto the new build when it
#      changes. That is the other half of the same idea: rebuilding is the
#      deploy step, and nothing else has to be run by hand.
#
# launchd owns "start at login" and is the backstop if this script itself dies.
# The restart-on-crash loop lives here, because launchd's ThrottleInterval is a
# blunt 10s and this can be smarter about why the child went away.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT" || exit 1
export PATH="/opt/homebrew/bin:/usr/local/bin:/usr/local/go/bin:$PATH"

find_tailscale() {
  local c
  for c in "$(command -v tailscale 2>/dev/null)" /opt/homebrew/bin/tailscale \
           /usr/local/bin/tailscale /Applications/Tailscale.app/Contents/MacOS/Tailscale; do
    if [ -n "$c" ] && [ -x "$c" ]; then printf '%s' "$c"; return 0; fi
  done
  return 1
}

# The tailnet name the cert is issued for: LOUPE_TS_HOSTNAME, else the name
# of a cert already issued here, else this machine's name as tailscale reports
# it, else a placeholder to replace. Asking tailscale lets a fresh checkout or
# worktree issue its own cert instead of failing on the placeholder.
HOSTNAME_TS="${LOUPE_TS_HOSTNAME:-}"
if [ -z "$HOSTNAME_TS" ]; then
  for c in "$ROOT"/*.ts.net.crt; do
    [ -e "$c" ] && HOSTNAME_TS="$(basename "$c" .crt)"
    break
  done
fi
if [ -z "$HOSTNAME_TS" ] && ts_cli="$(find_tailscale)"; then
  HOSTNAME_TS="$("$ts_cli" status --json 2>/dev/null | plutil -extract Self.DNSName raw -o - - 2>/dev/null)"
  HOSTNAME_TS="${HOSTNAME_TS%.}"
fi
HOSTNAME_TS="${HOSTNAME_TS:-my-mac.tailnet-0000.ts.net}"
PORT=18456
BINARY="$ROOT/loupe"
RUNDIR="$ROOT/.run"
CERT="$ROOT/$HOSTNAME_TS.crt"
KEY="$ROOT/$HOSTNAME_TS.key"
TRACE="$ROOT/loupe-trace.jsonl"
TRACE_KEEP=10      # rotated traces retained

POLL=2             # seconds between liveness and build checks
CERT_MAX_AGE=30    # days before the tailnet cert is reissued
FAST_EXIT=15       # a child gone sooner than this counts as a crash loop
BACKOFF_MAX=60
# Seconds loupe gets to exit after SIGTERM before it is SIGKILLed. Exit stops
# cloud devices that bill until stopped (internal/httpapi/exit.go), so this has
# to cover that budget, and it has to fit inside the plist's ExitTimeOut (30 s):
# launchd's TERM reaches loupe only once the current `sleep $POLL` ends, up to
# POLL seconds later, and launchd kills this script when ExitTimeOut runs out.
STOP_GRACE=25

log() { printf '%s loupe-supervisor: %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*"; }

# The run log and the traces are the owner's alone. launchd opens
# loupe-run.log before this script runs, with its own umask, so the plist
# cannot set that file's mode; it is tightened here instead, along with traces
# an older build left 0644, which can hold the token in cleartext. New traces
# are 0600 from trace.Open, and rotate_trace's mv keeps that.
chmod 600 "$ROOT/loupe-run.log" "$ROOT"/loupe-trace*.jsonl* 2>/dev/null

# ---------------------------------------------------------------- child state
CHILD=""

stop_child() {
  [ -z "$CHILD" ] && return 0
  kill -0 "$CHILD" 2>/dev/null || { CHILD=""; return 0; }
  log "stopping child pid=$CHILD"
  kill -TERM "$CHILD" 2>/dev/null
  for _ in $(seq 1 $(( STOP_GRACE * 4 ))); do
    kill -0 "$CHILD" 2>/dev/null || break
    sleep 0.25
  done
  kill -0 "$CHILD" 2>/dev/null && { log "child ignored SIGTERM; SIGKILL"; kill -9 "$CHILD" 2>/dev/null; }
  wait "$CHILD" 2>/dev/null
  CHILD=""
}

trap 'log "supervisor exiting"; stop_child; exit 0' INT TERM
trap 'stop_child' EXIT

# ------------------------------------------------------------------- binary
sha_of() { [ -f "$1" ] || return 1; shasum -a 256 "$1" 2>/dev/null | awk '{print $1}'; }

binary_signature() {
  case "$OSTYPE" in
    linux*) stat -Lc '%i %s %y %z' "$BINARY" ;;
    *)      stat -Lf '%i %z %.9Fm %.9Fc' "$BINARY" ;;
  esac 2>/dev/null
}

# `go build` writes its output in place, so a hash read mid-build can catch a
# partial file. Require the same hash twice before trusting it.
stable_sha() {
  local a b
  while true; do
    a=$(sha_of "$BINARY") || { log "waiting for $BINARY to exist"; sleep 3; continue; }
    sleep 1
    b=$(sha_of "$BINARY") || continue
    [ "$a" = "$b" ] && { printf '%s' "$a"; return 0; }
    log "binary still being written; waiting"
  done
}

# ------------------------------------------------------------------- cert
ensure_cert() {
  if [ -f "$CERT" ] && [ -f "$KEY" ] && [ -z "$(find "$CERT" -mtime +$CERT_MAX_AGE 2>/dev/null)" ]; then
    return 0
  fi
  local ts
  ts="$(find_tailscale)" || { log "ERROR no cert and no tailscale CLI"; return 1; }
  log "issuing certificate for $HOSTNAME_TS"
  ( cd "$ROOT" && "$ts" cert "$HOSTNAME_TS" ) || { log "ERROR cert issuance failed"; return 1; }
}

# ------------------------------------------------------------------- port
# Trap 11: lsof reports the port free while the kernel is still tearing the
# listener down, and binding into that window is what fails.
#
# Only a listener holds the port. `lsof -i:PORT` also matches a client's
# socket whose REMOTE port is $PORT, so an open browser viewer (a WebKit
# networking process with UDP sockets to :18456) read as a holder and stalled
# every restart for the full 15 seconds.
port_holders() {
  {
    lsof -nP -t -iTCP:"$PORT" -sTCP:LISTEN
    lsof -nP -iUDP:"$PORT" -Fpn | awk -v port=":$PORT" '
      /^p/ { p = substr($0, 2) }
      /^n/ && $0 !~ /->/ && substr($0, length($0) - length(port) + 1) == port { print p }'
  } 2>/dev/null | sort -u
}

# The holders last logged, so a port held for hours logs once per holder
# rather than once per retry.
PORT_HELD=""

wait_for_port() {
  local held
  for _ in $(seq 1 30); do
    [ -z "$(port_holders)" ] && { PORT_HELD=""; return 0; }
    sleep 0.5
  done
  held="$(port_holders | tr '\n' ' ')"
  if [ "$held" != "$PORT_HELD" ]; then
    log "port $PORT held by pid(s): ${held}not starting; trying again until it is free"
    PORT_HELD="$held"
  fi
  return 1
}

# ------------------------------------------------------------------- trace
# internal/trace appends and rolls one .1 aside past 64 MiB. This keeps a file
# per run on top of that, so a crash loop's runs can be read one at a time.
#
# Rotate to a timestamped name rather than a single -prev slot: under KeepAlive
# a crash loop restarts several times a minute, and one slot means the second
# restart overwrites the evidence the first one just saved.
rotate_trace() {
  [ -s "$TRACE" ] || return 0
  mv -f "$TRACE" "$ROOT/loupe-trace-$(date '+%Y%m%d-%H%M%S').jsonl" 2>/dev/null
  # Keep the newest TRACE_KEEP rotations, discard older ones. The glob matches
  # the timestamp shape only, so hand-named keepsakes like loupe-trace-1911.jsonl
  # are never pruned.
  ls -1t "$ROOT"/loupe-trace-[0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]-[0-9][0-9][0-9][0-9][0-9][0-9].jsonl \
    2>/dev/null | tail -n +$(( TRACE_KEEP + 1 )) | while read -r old; do
    rm -f "$old"
  done
  return 0
}

# ------------------------------------------------------------------- start
start_child() {
  # Two statements, not one: bash expands every word of a `local` before the
  # builtin assigns any of them, so `copy=...${sha:0:12}` on the same line
  # reads an unset sha and silently produces a constant filename.
  local sha="$1"
  local copy="$RUNDIR/loupe-${sha:0:12}"
  # Another loupe on the port (Loupe.app, a Homebrew service, another agent)
  # is left alone: nothing is staged, pruned or rotated, and the main loop
  # tries again. Starting anyway would only fail to bind, over and over.
  wait_for_port || return 1
  mkdir -p "$RUNDIR"
  # Name the copy after the build it came from, so a new build is a new path
  # and never an overwrite of something running.
  if [ ! -x "$copy" ]; then
    cp -f "$BINARY" "$copy.tmp" && chmod +x "$copy.tmp" && mv -f "$copy.tmp" "$copy" || {
      log "ERROR could not stage $copy"; rm -f "$copy.tmp"; return 1; }
  fi
  find "$RUNDIR" -maxdepth 1 -type f -name 'loupe-*' ! -name "$(basename "$copy")" -delete 2>/dev/null

  rotate_trace

  log "starting ${sha:0:12} on :$PORT"
  # -synthetic stays: the test pattern is the control case, and comparing a
  # real device against it is how a transport problem gets told apart from an
  # encoder one. Device discovery runs once at startup, so an emulator booted
  # later needs a restart to appear -- `make build` is that restart.
  # Encoder settings are deliberately NOT passed here. A flag beats the config
  # file, so every flag on this line is a setting `/api/config` reports as
  # `pinned: true` and cannot change -- a PUT persists to disk and does
  # nothing until this script does. -max-size and -bitrate used to sit here
  # and were exactly that: the two settings worth tuning per link, unreachable
  # from the API. What stays is what the supervisor genuinely owns -- the
  # port, the cert it issues, and the trace file it rotates.
  # LOUPE_DISTRIBUTION tells /api/version clients this loupe is a checkout.
  LOUPE_DISTRIBUTION=dev "$copy" -addr ":$PORT" -synthetic \
          -tls-cert "$CERT" -tls-key "$KEY" \
          -trace "$TRACE" &
  CHILD=$!
  log "child pid=$CHILD"
}

# ------------------------------------------------------------------- main
log "supervisor up, root=$ROOT"
backoff=1

while true; do
  ensure_cert || { sleep 30; continue; }

  # Sample before hashing, both here and on each poll. A write during
  # the hash then leaves a different signature for the next poll.
  last_signature="$(binary_signature)" || last_signature=""
  running_sha="$(stable_sha)"
  started_at=$(date +%s)
  reason=""
  start_child "$running_sha" || { sleep 10; continue; }

  while true; do
    sleep "$POLL"

    if ! kill -0 "$CHILD" 2>/dev/null; then
      wait "$CHILD" 2>/dev/null; rc=$?
      CHILD=""
      log "child exited rc=$rc after $(( $(date +%s) - started_at ))s"
      reason="exit"
      break
    fi

    # If stat fails, keep checking the contents on every poll.
    signature="$(binary_signature)" || signature=""
    [ -n "$signature" ] && [ "$signature" = "$last_signature" ] && continue
    current_sha="$(sha_of "$BINARY")" || continue
    last_signature="$signature"
    if [ -n "$current_sha" ] && [ "$current_sha" != "$running_sha" ]; then
      log "binary changed ${running_sha:0:12} -> ${current_sha:0:12}; restarting"
      stop_child
      reason="swap"
      break
    fi
  done

  # Back off only for a child that died on its own. A swap is a deliberate
  # restart and a fast one is the point, so it must not look like a crash loop.
  if [ "$reason" = "exit" ] && [ $(( $(date +%s) - started_at )) -lt "$FAST_EXIT" ]; then
    log "child died within ${FAST_EXIT}s; backing off ${backoff}s"
    sleep "$backoff"
    backoff=$(( backoff * 2 )); [ "$backoff" -gt "$BACKOFF_MAX" ] && backoff=$BACKOFF_MAX
  else
    backoff=1
    sleep 1
  fi
done
