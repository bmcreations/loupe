#!/usr/bin/env bash
# Checks a loupe server the setup action left running, from a later step, in
# the order an agent would use it: health, the target list, the CLI, install,
# launch, a UI match, a tap, the screen changing, a screenshot.
#
# Environment:
#   LOUPE_URL     the action's server output
#   LOUPE_TOKEN   the action's token output
#   LOUPE_TARGET  the action's target output
#   APP           an APK, or a zipped simulator .app
#   APP_ID        its package or bundle ID
# The app must show a node with text "Ready" and a button "Tap me" that turns
# it into "Tapped", as action/setup/testapp does.
#
# Never run this with `set -x`: it would print the token.
set -euo pipefail

die() { echo "::error::acceptance: $*" >&2; exit 1; }
: "${LOUPE_URL:?}" "${LOUPE_TOKEN:?}" "${LOUPE_TARGET:?}" "${APP:?}" "${APP_ID:?}"
[ -f "$APP" ] || die "no app at $APP."
command -v jq >/dev/null || die "jq is required."

OUT=${RUNNER_TEMP:-${TMPDIR:-/tmp}}/loupe/acceptance
mkdir -p "$OUT"
T=$LOUPE_TARGET
export LOUPE_AGENT=loupe-acceptance

# api METHOD PATH OUTFILE [curl args...]: prints the HTTP status. The token
# goes in on stdin, not argv.
api() {
  local method=$1 path=$2 file=$3
  shift 3
  printf 'header = "Authorization: Bearer %s"\n' "$LOUPE_TOKEN" |
    curl -sS -K - -X "$method" -o "$file" -w '%{http_code}' "$@" "$LOUPE_URL$path" 2>>"$OUT/curl.err" || true
}

# The CLI's tap claims the target; let it go however this script ends.
trap 'loupe release "$T" >/dev/null 2>&1 || true' EXIT

T0=$(date +%s)
step() { # NAME: prints the time since the last step
  local t
  t=$(date +%s)
  echo "ok  $1 ($((t - T0)) s)"
  T0=$t
}
input() { # NAME JSON: POST /api/input, which has to answer 200
  local code
  code=$(api POST "/api/input?target=$T" "$OUT/$1.json" -H 'Content-Type: application/json' \
    --data "$2" --max-time 60)
  [ "$code" = 200 ] || die "$1: /api/input answered $code: $(head -c 600 "$OUT/$1.json" 2>/dev/null)"
}
# One wait is capped at 20 s, and simcap built on Xcode 26 can take longer to
# read a tree, so this tries four times.
wait_text() { # NAME TEXT
  local code _
  for _ in 1 2 3 4; do
    code=$(api POST "/api/input?target=$T" "$OUT/$1.json" -H 'Content-Type: application/json' \
      --data "{\"action\":\"wait\",\"match\":{\"text\":\"$2\",\"waitMs\":20000}}" --max-time 60)
    [ "$code" = 200 ] && return 0
  done
  die "$1: no \"$2\" on screen after four 20 s waits; last answer $code: $(head -c 600 "$OUT/$1.json" 2>/dev/null)"
}

code=$(curl -sS -o "$OUT/healthz.txt" -w '%{http_code}' --max-time 10 "$LOUPE_URL/healthz" 2>>"$OUT/curl.err" || true)
[ "$code" = 200 ] || die "/healthz answered $code; loupe is not running past the setup step."
step healthz

code=$(api GET /api/targets "$OUT/targets.json" --max-time 30)
[ "$code" = 200 ] || die "/api/targets answered $code."
jq -e --arg t "$T" 'any(.[]; .id == $t)' "$OUT/targets.json" >/dev/null ||
  die "/api/targets does not list $T: $(jq -c '[.[].id]' "$OUT/targets.json")"
step "/api/targets lists $T"

# The CLI finds the server and token through LOUPE_URL and LOUPE_TOKEN.
loupe targets >"$OUT/cli-targets.json" 2>"$OUT/cli-targets.err" ||
  die "loupe targets failed: $(head -c 600 "$OUT/cli-targets.err")"
jq -e --arg t "$T" 'any(.. | objects; .id? == $t)' "$OUT/cli-targets.json" >/dev/null ||
  die "loupe targets does not list $T."
step "loupe targets (CLI) lists $T"

code=$(api POST "/api/install?target=$T&package=$APP_ID" "$OUT/install.json" \
  -H 'Content-Type: application/octet-stream' --data-binary "@$APP" --max-time 600)
[ "$code" = 200 ] || die "install answered $code: $(head -c 800 "$OUT/install.json")"
got=$(jq -r '.package // empty' "$OUT/install.json")
[ "$got" = "$APP_ID" ] || die "install named package '$got', not $APP_ID."
step "install $APP_ID"

input launch "{\"action\":\"launch\",\"package\":\"$APP_ID\"}"
step "launch $APP_ID"

wait_text wait-ready Ready
step 'UI shows "Ready"'

# Tap through the CLI, the way an agent step would.
loupe tap "$T" --text "Tap me" >"$OUT/cli-tap.json" 2>"$OUT/cli-tap.err" ||
  die "loupe tap --text 'Tap me' failed: $(head -c 600 "$OUT/cli-tap.err")"
step 'loupe tap --text "Tap me" (CLI)'

wait_text wait-tapped Tapped
step 'UI shows "Tapped"'

code=$(api GET "/api/screenshot?target=$T" "$OUT/screenshot.png" --max-time 60)
[ "$code" = 200 ] || die "screenshot answered $code."
[ "$(head -c 4 "$OUT/screenshot.png" | od -An -tx1 | tr -d ' \n')" = 89504e47 ] ||
  die "screenshot is not a PNG."
size=$(wc -c <"$OUT/screenshot.png" | tr -d ' ')
[ "$size" -gt 1000 ] || die "screenshot is only $size bytes."
step "screenshot ($size bytes)"

echo "acceptance passed on $T"
