#!/usr/bin/env bash
# #111 probe. Runs loupe from $SRC as a Linux host and records each check in
# $OUT/summary.md (and the job summary). Checks record their outcome and the
# run carries on, so one failure does not hide the next.
set -uo pipefail

OUT=${RUNNER_TEMP:-/tmp}/probe
mkdir -p "$OUT/bin"
SUM=$OUT/summary.md
PORT=18456
URL=http://127.0.0.1:$PORT
AVD=medium_phone
T=avd:$AVD
LOUPE=$OUT/bin/loupe
TOKEN=$(openssl rand -hex 24)
CURL_CFG=$OUT/curl.cfg
printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" >"$CURL_CFG"
SDK=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}
ADB=$SDK/platform-tools/adb
PAUSE_S=45
SHUT_S=150
ANDROID_CLI_VERSION=1.1.16919734
ANDROID_CLI_SHA256=2aabb936c5e67d580ba164a9ee6c01e5142db55e2cd567b5c57a25d92b1b84cf
T0=$(date +%s)

printf '| check | result | detail |\n| --- | --- | --- |\n' >"$SUM"
res() { # NAME OK|FAIL|INFO DETAIL
  local d=${3//$'\n'/ }
  d=${d//|/\\|}
  printf '| %s | %s | %s |\n' "$1" "$2" "${d:0:400}" >>"$SUM"
  echo "[$2] $1: ${d:0:400}"
}
now() { date +%s; }
el() { echo "+$(($(now) - T0))s"; }
api() { # METHOD PATH OUTFILE [curl args...] -> HTTP status
  local m=$1 p=$2 f=$3
  shift 3
  curl -sS -K "$CURL_CFG" -X "$m" -o "$f" -w '%{http_code}' "$@" "$URL$p" 2>>"$OUT/curl.err" || true
}
who() { printf -- '-H\nX-Loupe-Agent: probe\n-H\nX-Loupe-Session: %s\n' "$1"; }

# ---- facts ---------------------------------------------------------------
facts() {
  {
    uname -a
    cat /etc/os-release
    systemctl --version | head -2
    ps --version
    id
    nproc
    free -m
    ls -l /dev/kvm
    echo "DISPLAY=${DISPLAY:-} WAYLAND_DISPLAY=${WAYLAND_DISPLAY:-} XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-}"
    echo "PATH=$PATH"
    echo "ANDROID_HOME=${ANDROID_HOME:-} ANDROID_SDK_ROOT=${ANDROID_SDK_ROOT:-}"
  } >"$OUT/facts.txt" 2>&1
  res kernel INFO "$(uname -srm)"
  res os INFO "$(. /etc/os-release && echo "$PRETTY_NAME")"
  res procps INFO "$(ps --version 2>&1 | head -1)"
  if ps -axww -o pid=,args= >"$OUT/ps-axww.txt" 2>"$OUT/ps-axww.err"; then
    res "ps -axww -o pid=,args=" OK "$(wc -l <"$OUT/ps-axww.txt") rows; stderr: $(head -c 200 "$OUT/ps-axww.err")"
  else
    res "ps -axww -o pid=,args=" FAIL "exit $?: $(head -c 300 "$OUT/ps-axww.err")"
  fi
  local c
  for c in lsof ss fuser adb emulator systemd-inhibit loginctl; do
    res "command -v $c" INFO "$(command -v "$c" || echo missing)"
  done
  res "DISPLAY / WAYLAND_DISPLAY" INFO "'${DISPLAY:-}' / '${WAYLAND_DISPLAY:-}'"
}

# ---- systemd user bus, a user unit, and inhibitor locks --------------------
systemd_user() {
  sudo loginctl enable-linger "$USER" >"$OUT/linger.txt" 2>&1
  export XDG_RUNTIME_DIR=/run/user/$(id -u)
  local i
  for i in $(seq 1 20); do [ -S "$XDG_RUNTIME_DIR/bus" ] && break; sleep 0.5; done
  res "user bus after enable-linger" INFO "$(ls -l "$XDG_RUNTIME_DIR/bus" 2>&1)"
  res "systemctl --user is-system-running" INFO "$(systemctl --user is-system-running 2>&1)"
  mkdir -p ~/.config/systemd/user
  printf '[Unit]\nDescription=probe\n[Service]\nExecStart=/bin/sleep 900\n' >~/.config/systemd/user/loupe-probe.service
  if systemctl --user daemon-reload >"$OUT/unit.txt" 2>&1 &&
    systemctl --user start loupe-probe >>"$OUT/unit.txt" 2>&1; then
    res "user unit starts" OK "$(systemctl --user is-active loupe-probe 2>&1)"
  else
    res "user unit starts" FAIL "$(tail -c 300 "$OUT/unit.txt")"
  fi
  systemctl --user stop loupe-probe >/dev/null 2>&1

  systemd-inhibit --list >"$OUT/inhibit-before.txt" 2>&1
  res "systemd-inhibit --list" INFO "exit $?: $(head -c 200 "$OUT/inhibit-before.txt")"
  systemd-inhibit --what=sleep:idle --who=loupe-probe-shell --why=probe --mode=block sleep 30 >"$OUT/inhibit-shell.txt" 2>&1 &
  sleep 2
  if systemd-inhibit --list 2>&1 | grep -q loupe-probe-shell; then
    res "inhibitor from the job shell" OK "sleep:idle block listed"
  else
    res "inhibitor from the job shell" FAIL "$(head -c 300 "$OUT/inhibit-shell.txt")"
  fi
  systemd-run --user --unit=loupe-probe-inhibit systemd-inhibit --what=sleep:idle --who=loupe-probe-unit \
    --why=probe --mode=block sleep 30 >"$OUT/inhibit-unit.txt" 2>&1
  sleep 3
  if systemd-inhibit --list 2>&1 | grep -q loupe-probe-unit; then
    res "inhibitor from a user unit" OK "sleep:idle block listed"
  else
    res "inhibitor from a user unit" FAIL "$(head -c 200 "$OUT/inhibit-unit.txt"); $(journalctl --user -u loupe-probe-inhibit --no-pager 2>&1 | tail -n 3)"
  fi
}

# ---- Android SDK and AVD -------------------------------------------------
android_setup() {
  if [ -e /dev/kvm ] && ! { [ -r /dev/kvm ] && [ -w /dev/kvm ]; }; then
    echo 'KERNEL=="kvm", GROUP="kvm", MODE="0666", OPTIONS+="static_node=kvm"' |
      sudo tee /etc/udev/rules.d/99-loupe-kvm.rules >/dev/null
    sudo udevadm control --reload-rules
    sudo udevadm trigger --name-match=kvm
    sleep 2
  fi
  res "/dev/kvm usable" INFO "$(ls -l /dev/kvm 2>&1)"
  local cli=$OUT/bin/android
  curl -fsSL -o "$cli" "https://dl.google.com/android/cli/$ANDROID_CLI_VERSION/linux_x86_64/android"
  [ "$(sha256sum "$cli" | cut -d' ' -f1)" = "$ANDROID_CLI_SHA256" ] || { res "android CLI" FAIL sha256; return 1; }
  chmod +x "$cli"
  "$cli" --sdk="$SDK" sdk install emulator platform-tools </dev/null 2>&1 | tr '\r' '\n' | grep -v '%' >"$OUT/android-sdk.log"
  "$cli" --sdk="$SDK" emulator create "$AVD" </dev/null 2>&1 | tr '\r' '\n' | grep -v '%' >"$OUT/android-create.log"
  sudo apt-get install -y -qq libpulse0 >/dev/null 2>&1
  local ini=$HOME/.android/avd/$AVD.avd/config.ini
  res "AVD" INFO "$(grep -E '^(image.sysdir.1|tag.id|abi.type|hw.device.name)=' "$ini" 2>&1 | tr '\n' ' ')"
  res "emulator version" INFO "$("$SDK/emulator/emulator" -version 2>&1 | head -1)"
}

build() {
  (cd "$SRC" && go build -o "$LOUPE" ./cmd/loupe && go build -o "$OUT/bin/wsprobe" ./cmd/wsprobe &&
    go build -o "$OUT/bin/wtprobe" ./cmd/wtprobe) >"$OUT/build.txt" 2>&1 ||
    { res build FAIL "$(tail -c 300 "$OUT/build.txt")"; exit 1; }
  res "loupe source" INFO "$(git -C "$SRC" log --oneline -1)"
}

# ---- loupe process ---------------------------------------------------------
LPID=
RUN=0
LFLAGS=()
start_loupe() { # NAME=value... go into loupe's environment only
  RUN=$((RUN + 1))
  local log=$OUT/loupe-$RUN.log
  (
    export LOUPE_TOKEN="$TOKEN" LOUPE_FEEDBACK=0
    local kv
    for kv in "$@"; do export "${kv?}"; done
    exec "$LOUPE" "${LFLAGS[@]}" </dev/null >>"$log" 2>&1
  ) &
  LPID=$!
  local t=$(now)
  until curl -kfsS -o /dev/null --max-time 2 "$URL/healthz" 2>/dev/null; do
    kill -0 "$LPID" 2>/dev/null || { res "loupe run $RUN starts" FAIL "exited: $(tail -c 300 "$log")"; return 1; }
    [ $(($(now) - t)) -ge 60 ] && { res "loupe run $RUN starts" FAIL "no /healthz in 60 s"; return 1; }
    sleep 1
  done
  res "loupe run $RUN starts" OK "$(el) flags: ${LFLAGS[*]} env: $*"
}
stop_loupe() {
  [ -n "$LPID" ] || return 0
  kill "$LPID" 2>/dev/null
  local i
  for i in $(seq 1 30); do kill -0 "$LPID" 2>/dev/null || break; sleep 0.5; done
  kill -9 "$LPID" 2>/dev/null
  LPID=
}
emu_pids() { pgrep -f "qemu-system.*$AVD|emulator.*-avd $AVD|emulator.*@$AVD" | tr '\n' ' '; }
boot_status() { api GET "/api/devices/boot?target=$T" "$OUT/bootstatus.json" --max-time 20 >/dev/null; jq -c . "$OUT/bootstatus.json" 2>/dev/null || cat "$OUT/bootstatus.json"; }
serial() { jq -r '.serial // empty' "$OUT/bootstatus.json" 2>/dev/null; }

boot() { # NAME [WAIT_S] [STATE_ON_FAILURE]
  local code t=$(now) p w=${2:-420}
  code=$(api POST "/api/devices/boot?target=$T&wait=$w" "$OUT/boot-$1.json" --max-time $((w + 30)))
  if [ "$code" = 200 ]; then
    res "boot ($1)" OK "$(($(now) - t)) s"
    p=$(pgrep -f "qemu-system.*$AVD" | head -1)
    ps -ww -o pid=,args= -p "$(emu_pids | tr ' ' ',' | sed 's/,$//')" >"$OUT/emulator-args-$1.txt" 2>&1
    res "emulator command line ($1)" INFO "$(ps -o args= -p "${p:-0}" 2>&1 | grep -o -E -- '-gpu [^ ]+|-no-window|-no-audio' | tr '\n' ' '); env: $(tr '\0' '\n' <"/proc/${p:-0}/environ" 2>/dev/null | grep -E '^(QT_QPA_PLATFORM|DISPLAY|WAYLAND_DISPLAY)=' | tr '\n' ' ')"
    return 0
  fi
  res "boot ($1)" "${3:-FAIL}" "HTTP $code in $(($(now) - t)) s: $(head -c 300 "$OUT/boot-$1.json"); emulator log: $(tail -n 5 ~/.cache/loupe/emulator-$AVD.log 2>/dev/null)"
  cp ~/.cache/loupe/emulator-$AVD.log "$OUT/emulator-$1.log" 2>/dev/null
  return 1
}

# Waits for a non-empty UI tree, as the setup action does.
wait_ui() { # SESSION
  local t=$(now) code n
  while [ $(($(now) - t)) -lt 240 ]; do
    mapfile -t h < <(who "$1")
    code=$(api GET "/api/ui?target=$T" "$OUT/ui.json" --max-time 60 "${h[@]}")
    if [ "$code" = 200 ]; then
      n=$(jq '[.. | objects | select(has("center")) | select((.text // "") != "" or (.desc // "") != "" or (.id // "") != "")] | length' "$OUT/ui.json" 2>/dev/null || echo 0)
      [ "${n:-0}" -gt 0 ] && { echo "$n"; return 0; }
    fi
    sleep 2
  done
  echo "0 (last HTTP $code)"
  return 1
}

# ---- checks ----------------------------------------------------------------
check_claims_ui_input() {
  local h1 h2 code n
  mapfile -t h1 < <(who s1)
  mapfile -t h2 < <(who s2)
  code=$(api POST "/api/claims?target=$T" "$OUT/claim-s1.json" "${h1[@]}")
  res "claim (s1)" "$([ "$code" = 200 ] && echo OK || echo FAIL)" "HTTP $code $(head -c 200 "$OUT/claim-s1.json")"
  code=$(api POST "/api/claims?target=$T" "$OUT/claim-s2.json" "${h2[@]}")
  res "claim by another session is refused" "$([ "$code" = 409 ] && echo OK || echo FAIL)" "HTTP $code $(head -c 200 "$OUT/claim-s2.json")"
  if n=$(wait_ui s1); then res "/api/ui (s1)" OK "$n named nodes"; else res "/api/ui (s1)" FAIL "$n"; fi
  code=$(api POST "/api/input?target=$T" "$OUT/input-s2.json" "${h2[@]}" -H 'Content-Type: application/json' --data '{"action":"tap","x":540,"y":1200}')
  res "input by the non-holder is refused" "$([ "$code" = 409 ] && echo OK || echo FAIL)" "HTTP $code $(head -c 200 "$OUT/input-s2.json")"
  code=$(api POST "/api/input?target=$T" "$OUT/input-s1.json" "${h1[@]}" -H 'Content-Type: application/json' --data '{"action":"tap","x":540,"y":1200}' --max-time 60)
  res "input by the holder" "$([ "$code" = 200 ] && echo OK || echo FAIL)" "HTTP $code $(head -c 200 "$OUT/input-s1.json")"
  code=$(api GET "/api/screenshot?target=$T" "$OUT/screenshot.png" "${h1[@]}" --max-time 60)
  res "screenshot" "$([ "$code" = 200 ] && echo OK || echo FAIL)" "HTTP $code $(file -b "$OUT/screenshot.png" | head -c 100)"
  code=$(api DELETE "/api/claims?target=$T" "$OUT/release-s1.json" "${h1[@]}")
  res "release claim (s1)" "$([ "$code" = 200 ] || [ "$code" = 204 ] && echo OK || echo FAIL)" "HTTP $code"
}

check_stream() {
  "$OUT/bin/wsprobe" -for 20s -token "$TOKEN" -out "$OUT/wsprobe.jsonl" "ws://127.0.0.1:$PORT/ws?target=$T" >"$OUT/wsprobe.txt" 2>&1 &
  local wp=$!
  sleep 10
  systemd-inhibit --list >"$OUT/inhibit-while-viewing.txt" 2>&1
  res "inhibitor held by loupe while a viewer is on" INFO "$(grep -i loupe "$OUT/inhibit-while-viewing.txt" | head -3 || echo none)"
  wait "$wp"
  local frames
  frames=$(jq -s '[.[] | select(.summary) | .frames] | add // 0' "$OUT/wsprobe.jsonl" 2>/dev/null || echo 0)
  res "stream over /ws (wsprobe 20 s)" "$([ "${frames:-0}" -gt 0 ] && echo OK || echo FAIL)" "$frames frames; last line: $(tail -n 1 "$OUT/wsprobe.jsonl" 2>/dev/null | head -c 200) $(tail -c 200 "$OUT/wsprobe.txt")"
}

# Restarts loupe with the emulator still running; the boot status of an
# emulator this server did not start comes from the process table (ps).
check_ps_after_restart() {
  local before after
  before=$(emu_pids)
  stop_loupe
  sleep 2
  res "emulator survives a loupe stop" "$([ -n "$(emu_pids)" ] && echo OK || echo FAIL)" "before: $before after: $(emu_pids)"
  start_loupe "$@" || return 1
  sleep 5
  after=$(boot_status)
  local pid
  pid=$(jq -r '.pid // 0' "$OUT/bootstatus.json" 2>/dev/null)
  res "boot status finds the running emulator by process table" "$([ "${pid:-0}" -gt 0 ] && echo OK || echo FAIL)" "$after; pgrep: $(emu_pids)"
}

avd_status() { "$ADB" -s "$1" emu avd status 2>&1 | tr '\n' ' '; }

check_pause_and_stop() {
  local s t=$(now) st paused_at= state
  boot_status >/dev/null
  s=$(serial)
  [ -n "$s" ] || s=emulator-5554
  res "console before idling" INFO "$s: $(avd_status "$s")"
  while [ $(($(now) - t)) -lt $((PAUSE_S + 120)) ]; do
    st=$(avd_status "$s")
    case "$st" in *stopped* | *paused*) paused_at=$(($(now) - t)); break ;; esac
    sleep 5
  done
  if [ -n "$paused_at" ]; then
    res "idle pause (-emulator-pause $PAUSE_S)" OK "paused ${paused_at} s after idling began: $st"
  else
    res "idle pause (-emulator-pause $PAUSE_S)" FAIL "console still says: $st"
  fi
  # A UI read wakes it.
  local wt=$(now) n
  if n=$(wait_ui s1); then
    res "a UI read wakes the paused emulator" OK "$(($(now) - wt)) s, $n nodes; console: $(avd_status "$s")"
  else
    res "a UI read wakes the paused emulator" FAIL "$n; console: $(avd_status "$s")"
  fi
  # Idle shutdown counts from that read.
  t=$(now)
  while [ $(($(now) - t)) -lt $((SHUT_S + 150)) ]; do
    state=$(boot_status | jq -r '.state // empty' 2>/dev/null)
    [ "$state" = stopped ] && [ -z "$(emu_pids)" ] && break
    sleep 5
  done
  res "idle shutdown (-emulator-shutdown $SHUT_S)" "$([ "$state" = stopped ] && [ -z "$(emu_pids)" ] && echo OK || echo FAIL)" \
    "$(($(now) - t)) s after the last use; status $(boot_status); pgrep: '$(emu_pids)'"
}

check_reset() {
  boot reset-1 || return 1
  local s
  boot_status >/dev/null
  s=$(serial)
  "$ADB" -s "$s" shell 'echo probe > /data/local/tmp/loupe-probe-marker' >/dev/null 2>&1
  res "marker written before reset" INFO "$("$ADB" -s "$s" shell 'cat /data/local/tmp/loupe-probe-marker' 2>&1)"
  local code
  code=$(api POST "/api/devices/reset?target=$T" "$OUT/reset.json" --max-time 120)
  res "reset" "$([ "$code" = 200 ] && echo OK || echo FAIL)" "HTTP $code $(head -c 200 "$OUT/reset.json")"
  boot reset-2 || return 1
  boot_status >/dev/null
  s=$(serial)
  local m
  m=$("$ADB" -s "$s" shell 'ls /data/local/tmp/loupe-probe-marker' 2>&1)
  res "reset wiped data" "$(echo "$m" | grep -q 'No such file' && echo OK || echo FAIL)" "$m"
}

# Holds the adb server port with a process that is not adb, so track-devices
# fails until loupe restarts the server. The restart names the port's owner
# only if it could find it (lsof on main).
fake_adb_up() {
  # loupe's own adb calls can start a server between kill-server and the
  # bind, so retry until the fake holds the port.
  local i fp
  for i in $(seq 1 10); do
    "$ADB" kill-server >/dev/null 2>&1
    # Its output goes nowhere: this runs inside $(...), which would otherwise
    # wait for the fake to exit.
    python3 - "$OUT/fake-adb.pid" >/dev/null 2>&1 <<'EOF' &
import socket, sys, os
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", 5037)); s.listen(16)
open(sys.argv[1], "w").write(str(os.getpid()))
while True:
    c, _ = s.accept(); c.close()
EOF
    fp=$!
    sleep 1
    kill -0 "$fp" 2>/dev/null && break
  done
  echo "attempts $i; $(ss -ltnp 2>/dev/null | grep ':5037 ' | head -2)"
}
fake_adb_down() {
  kill "$(cat "$OUT/fake-adb.pid" 2>/dev/null)" 2>/dev/null
  sleep 1
  "$ADB" start-server >/dev/null 2>&1
}
check_adb_restart() { # LABEL
  local t=$(now) rec=
  res "adb port holder ($1)" INFO "$(fake_adb_up)"
  while [ $(($(now) - t)) -lt 150 ]; do
    rec=$(grep '"action":"restart"' "$OUT/trace-$RUN.jsonl" 2>/dev/null | tail -n 1)
    [ -n "$rec" ] && break
    sleep 5
  done
  res "adb restart names the port holder ($1)" "$(echo "$rec" | grep -q 'not adb' && echo OK || echo FAIL)" "${rec:-no restart record in 150 s}"
  fake_adb_down
}

check_default_lookup() {
  mkdir -p ~/Android
  ln -sfn "$SDK" ~/Android/Sdk
  local path=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
  stop_loupe
  LFLAGS=(-no-simulators -no-ios-devices -addr "127.0.0.1:$PORT" -trace "$OUT/trace-default.jsonl")
  start_loupe "PATH=$path" "ANDROID_HOME=" "ANDROID_SDK_ROOT=" || return 1
  sleep 8
  api GET /api/targets "$OUT/targets-default.json" --max-time 20 >/dev/null
  res "no ANDROID_HOME, SDK at ~/Android/Sdk: AVD listed" \
    "$(jq -e --arg t "$T" 'any(.. | objects; .id? == $t)' "$OUT/targets-default.json" >/dev/null 2>&1 && echo OK || echo FAIL)" \
    "$(jq -c '[.. | objects | .id? // empty]' "$OUT/targets-default.json" 2>/dev/null | head -c 200); log: $(grep -i -E 'adb|sdk|android' "$OUT/loupe-$RUN.log" | head -n 3)"
  stop_loupe
}

# Kills the emulator and waits for it to go, so the next boot starts clean.
kill_emu() {
  local i
  pkill -f "qemu-system.*$AVD" 2>/dev/null
  for i in $(seq 1 30); do [ -z "$(emu_pids)" ] && return 0; sleep 1; done
  pkill -9 -f "qemu-system.*$AVD|emulator.*$AVD" 2>/dev/null
  sleep 2
  [ -z "$(emu_pids)" ] || res "emulator killed" FAIL "still running: $(emu_pids)"
}

# The supervisor's port_holders, taken from the script, run while lsof is off
# PATH: once against loupe's own port, once against a port root holds.
check_port_holders_ss() {
  local fn out rp=18499
  fn=$(sed -n '/^port_holders() {/,/^}/p' "$SRC/loupe-supervisor.sh")
  out=$(PORT=$PORT bash -c "$fn"$'\nport_holders' 2>&1 | tr '\n' ' ')
  res "supervisor port_holders via ss, own process" "$([ "${out% }" = "$LPID" ] && echo OK || echo FAIL)" "got '$out', loupe pid $LPID; ss: $(ss -Hlntup "sport = :$PORT" 2>&1 | head -2)"
  sudo python3 -c "import socket,time; s=socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(('127.0.0.1', $rp)); s.listen(1); time.sleep(20)" &
  sleep 2
  out=$(PORT=$rp bash -c "$fn"$'\nport_holders' 2>&1 | tr '\n' ' ')
  res "supervisor port_holders via ss, root's socket" "$([ "${out% }" = "?" ] && echo OK || echo FAIL)" "got '$out'"
  sudo pkill -f "s.bind\(\('127.0.0.1', $rp\)\)" 2>/dev/null
}

# loupe warns once per process when logind refuses the inhibitor.
check_inhibit_warnings() {
  local f n list= bad=0
  for f in "$OUT"/loupe-*.log; do
    n=$(grep -c 'warning: keep awake' "$f")
    list="$list $(basename "$f"):$n"
    [ "$n" -gt 1 ] && bad=1
  done
  res "keep-awake warnings per loupe process" "$([ $bad = 0 ] && echo OK || echo FAIL)" "$list; first: $(grep -h -m1 'warning: keep awake' "$OUT"/loupe-*.log | head -1)"
}

# The unit, installed the way the docs say, serving TLS on :18456 from a
# self-signed cert named like the tailnet cert the supervisor looks for.
check_systemd_unit() {
  local name=probe.tailnet-0000.ts.net rc t ucfg=$OUT/curl-unit.cfg
  stop_loupe
  kill_emu
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=$name" \
    -keyout "$SRC/$name.key" -out "$SRC/$name.crt" >"$OUT/cert.txt" 2>&1
  t=$(now)
  (cd "$SRC" && make agent-install) >"$OUT/agent-install.txt" 2>&1
  rc=$?
  res "make agent-install" "$([ $rc = 0 ] && echo OK || echo FAIL)" "exit $rc in $(($(now) - t)) s: $(tail -c 300 "$OUT/agent-install.txt")"
  res "linger warning printed by agent-install (linger is on)" INFO "$(grep -c -i linger "$OUT/agent-install.txt") lines"
  t=$(now)
  until curl -kfsS -o /dev/null --max-time 2 "https://127.0.0.1:$PORT/healthz" 2>/dev/null; do
    [ $(($(now) - t)) -ge 90 ] && break
    sleep 1
  done
  res "unit serves /healthz over TLS on :$PORT" "$(curl -kfsS -o /dev/null --max-time 5 "https://127.0.0.1:$PORT/healthz" && echo OK || echo FAIL)" \
    "$(($(now) - t)) s; run log: $(tail -n 4 "$SRC/loupe-run.log" 2>&1)"
  (cd "$SRC" && make agent-status) >"$OUT/agent-status.txt" 2>&1
  res "make agent-status" INFO "$(cat "$OUT/agent-status.txt")"
  res "loupe-run.log mode" INFO "$(stat -c '%a %U' "$SRC/loupe-run.log" 2>&1)"
  systemd-analyze --user verify ~/.config/systemd/user/loupe.service >"$OUT/unit-verify.txt" 2>&1
  res "systemd-analyze --user verify" INFO "exit $?: $(head -c 300 "$OUT/unit-verify.txt")"

  # Drive it as an agent would: the token is the one loupe keeps in its cache.
  printf 'header = "Authorization: Bearer %s"\ninsecure\n' "$(cat ~/.cache/loupe/token 2>/dev/null)" >"$ucfg"
  URL=https://127.0.0.1:$PORT CURL_CFG=$ucfg api GET /api/targets "$OUT/targets-unit.json" --max-time 20 >/dev/null
  res "unit lists the AVD and the test pattern" \
    "$(jq -e --arg t "$T" '[.. | objects | .id? // empty] | (index($t) != null) and (index("synthetic") != null)' "$OUT/targets-unit.json" >/dev/null 2>&1 && echo OK || echo FAIL)" \
    "$(jq -c '[.. | objects | .id? // empty]' "$OUT/targets-unit.json" 2>/dev/null | head -c 200)"
  URL=https://127.0.0.1:$PORT CURL_CFG=$ucfg boot unit || return 1

  local before
  before=$(emu_pids)
  t=$(now)
  systemctl --user restart loupe
  until curl -kfsS -o /dev/null --max-time 2 "https://127.0.0.1:$PORT/healthz" 2>/dev/null; do
    [ $(($(now) - t)) -ge 90 ] && break
    sleep 1
  done
  res "emulator survives systemctl --user restart loupe" "$([ -n "$(emu_pids)" ] && echo OK || echo FAIL)" \
    "back in $(($(now) - t)) s; before: $before after: $(emu_pids)"
  URL=https://127.0.0.1:$PORT CURL_CFG=$ucfg boot_status >"$OUT/bootstatus-unit.txt"
  res "unit's loupe finds the running emulator after the restart" \
    "$([ "$(jq -r '.pid // 0' "$OUT/bootstatus.json" 2>/dev/null)" -gt 0 ] && echo OK || echo FAIL)" "$(cat "$OUT/bootstatus-unit.txt")"

  t=$(now)
  (cd "$SRC" && make agent-uninstall) >"$OUT/agent-uninstall.txt" 2>&1
  rc=$?
  res "make agent-uninstall" "$([ $rc = 0 ] && echo OK || echo FAIL)" "exit $rc in $(($(now) - t)) s: $(tail -c 200 "$OUT/agent-uninstall.txt")"
  sleep 2
  res "server and supervisor gone after uninstall" \
    "$([ -z "$(pgrep -f "$SRC/.run/loupe-|loupe-supervisor.sh")" ] && echo OK || echo FAIL)" \
    "pgrep: '$(pgrep -af "$SRC/.run/loupe-|loupe-supervisor.sh" | tr '\n' ' ')'; unit: $(systemctl --user show -p LoadState --value loupe 2>&1)"
  res "emulator survives make agent-uninstall" "$([ -n "$(emu_pids)" ] && echo OK || echo FAIL)" "$(emu_pids)"

  # What systemd said about the unit's mode and the processes it left.
  journalctl --no-pager -o short-iso --user-unit=loupe.service >"$OUT/journal-unit-user.txt" 2>&1
  sudo journalctl --no-pager -o short-iso USER_UNIT=loupe.service + _SYSTEMD_USER_UNIT=loupe.service >"$OUT/journal-unit-root.txt" 2>&1
  res "journal: KillMode and left-over processes" INFO \
    "$(cat "$OUT"/journal-unit-*.txt | grep -i -E 'killmode|left-over|remains running|remain running' | sed -E 's/^[^ ]+ [^ ]+ //' | sort -u | head -4)"
  kill_emu
}

# ---- vet2: what probe 3 left -------------------------------------------------
# The supervisor's PATH under the unit: its own prefix, then the unit's.
USER=${USER:-$(id -un)}
SUP_PATH=/opt/homebrew/bin:/usr/local/bin:/usr/local/go/bin:$HOME/Android/Sdk/platform-tools:/usr/local/bin:/usr/local/go/bin:/usr/bin:/bin:/usr/sbin:/sbin
HIDDEN=$OUT/hidden.txt
: >"$HIDDEN"
hide() { # TOOL...: moves every copy on the supervisor's PATH aside
  local t d
  for t in "$@"; do
    for d in ${SUP_PATH//:/ }; do
      [ -e "$d/$t" ] || continue
      sudo mv "$d/$t" "$d/$t.probe-off" && echo "$d/$t" >>"$HIDDEN"
    done
  done
}
unhide() { # TOOL...
  local t f
  for t in "$@"; do
    grep "/$t\$" "$HIDDEN" | while read -r f; do sudo mv "$f.probe-off" "$f"; done
    sed -i "\|/$t\$|d" "$HIDDEN"
  done
}
sup_tools() {
  env PATH="$SUP_PATH" bash -c 'for t in plutil jq python3 shasum sha256sum tailscale; do printf "%s=%s " "$t" "$(command -v "$t" || echo -)"; done'
}
LOGMARK=0
mark_log() { LOGMARK=$(wc -l <"$SRC/loupe-run.log" 2>/dev/null || echo 0); }
new_log() { tail -n +"$((LOGMARK + 1))" "$SRC/loupe-run.log" 2>/dev/null; }
wait_log() { # REGEX SECONDS
  local t=$(now)
  until new_log | grep -q -E "$1"; do [ $(($(now) - t)) -ge "$2" ] && return 1; sleep 1; done
}
tls_up() { curl -kfsS -o /dev/null --max-time 3 "https://127.0.0.1:$PORT/healthz" 2>/dev/null; }
wait_tls() { # SECONDS
  local t=$(now)
  until tls_up; do [ $(($(now) - t)) -ge "$1" ] && return 1; sleep 1; done
}
served_cn() { timeout 10 openssl s_client -connect "127.0.0.1:$PORT" </dev/null 2>/dev/null | openssl x509 -noout -subject 2>/dev/null; }
wait_bus() { local i; for i in $(seq 1 40); do [ -S "$XDG_RUNTIME_DIR/bus" ] && return 0; sleep 0.5; done; return 1; }

# self_dns_name and sha_of, taken from the supervisor and run with a PATH that
# holds one tool each, so the log can't hide which branch ran.
check_supervisor_branches() {
  local fn out tool d json='{"Self":{"DNSName":"probe-fake.tailnet-0000.ts.net."}}' f=$SRC/go.mod want hash branch
  fn=$(sed -n '/^self_dns_name() {/,/^}/p' "$SRC/loupe-supervisor.sh")
  for tool in jq python3; do
    d=$OUT/only-$tool
    mkdir -p "$d"
    ln -sfn "$(command -v "$tool")" "$d/$tool"
    out=$(printf '%s' "$json" | env PATH="$d" /bin/bash -c "$fn"$'\nself_dns_name' 2>&1)
    res "supervisor self_dns_name with only $tool on PATH" "$([ "$out" = probe-fake.tailnet-0000.ts.net. ] && echo OK || echo FAIL)" "got '$out'"
  done
  fn=$(sed -n '/^if command -v shasum/,/^fi$/p' "$SRC/loupe-supervisor.sh")
  want=$(sha256sum "$f" | cut -d' ' -f1)
  for tool in shasum sha256sum; do
    d=$OUT/only-$tool
    mkdir -p "$d"
    ln -sfn "$(command -v "$tool")" "$d/$tool"
    ln -sfn "$(command -v awk)" "$d/awk"
    out=$(env PATH="$d" /bin/bash -c "$fn"$'\nsha_of "$1"; declare -f sha_of' _ "$f" 2>&1)
    hash=$(head -n 1 <<<"$out")
    branch=$(grep -o -E 'shasum -a 256|sha256sum' <<<"$out" | head -n 1)
    res "supervisor sha_of with only $tool on PATH" "$([ "$hash" = "$want" ] && [ "${branch%% *}" = "$tool" ] && echo OK || echo FAIL)" "branch '$branch', hash ${hash:0:16}, want ${want:0:16}"
  done
}

# Real tailscaled, logged out: shows tailscaled's permission gate on cert, and
# whether set --operator lifts it. Issuing a cert needs a tailnet.
check_tailscale_operator() {
  local ts=$OUT/ts meta tgz d rcb rca rco name=probe.tailnet-0000.ts.net
  mkdir -p "$ts/cwd"
  meta=$(curl -fsSL --max-time 30 'https://pkgs.tailscale.com/stable/?mode=json' 2>&1)
  tgz=$(jq -r '.Tarballs.amd64 // empty' <<<"$meta" 2>/dev/null)
  [ -n "$tgz" ] || { res "tailscale tarball" FAIL "no amd64 tarball in: ${meta:0:200}"; return 1; }
  curl -fsSL --max-time 180 -o "$ts/$tgz" "https://pkgs.tailscale.com/stable/$tgz" 2>>"$OUT/curl.err"
  curl -fsSL --max-time 30 -o "$ts/$tgz.sha256" "https://pkgs.tailscale.com/stable/$tgz.sha256" 2>>"$OUT/curl.err"
  if [ "$(sha256sum "$ts/$tgz" | cut -d' ' -f1)" != "$(tr -d '[:space:]' <"$ts/$tgz.sha256" 2>/dev/null | cut -c1-64)" ]; then
    res "tailscale tarball sha256" FAIL "$(head -c 100 "$ts/$tgz.sha256" 2>&1)"
    return 1
  fi
  tar -xzf "$ts/$tgz" -C "$ts"
  d=$(ls -d "$ts"/tailscale_*_amd64 | head -n 1)
  res "tailscale" INFO "$tgz, sha256 checked; $("$d/tailscale" version 2>&1 | head -n 1)"
  sudo mkdir -p /run/tailscale /var/lib/tailscale-probe
  sudo "$d/tailscaled" --tun=userspace-networking --statedir=/var/lib/tailscale-probe \
    --socket=/run/tailscale/tailscaled.sock </dev/null >"$OUT/tailscaled.log" 2>&1 &
  local i
  for i in $(seq 1 40); do [ -S /run/tailscale/tailscaled.sock ] && break; sleep 0.5; done
  (cd "$ts/cwd" && timeout 30 "$d/tailscale" cert "$name") >"$OUT/ts-cert-before.txt" 2>&1
  rcb=$?
  timeout 30 sudo "$d/tailscale" set --operator="$USER" >"$OUT/ts-set-operator.txt" 2>&1
  rco=$?
  (cd "$ts/cwd" && timeout 30 "$d/tailscale" cert "$name") >"$OUT/ts-cert-after.txt" 2>&1
  rca=$?
  res "tailscale cert as $USER, before set --operator" INFO "exit $rcb: $(head -c 300 "$OUT/ts-cert-before.txt")"
  res "sudo tailscale set --operator=$USER" INFO "exit $rco: $(head -c 200 "$OUT/ts-set-operator.txt")"
  res "tailscale cert as $USER, after set --operator" INFO "exit $rca: $(head -c 300 "$OUT/ts-cert-after.txt")"
  res "set --operator lifts the access refusal" \
    "$(grep -q -i 'access denied' "$OUT/ts-cert-before.txt" && ! grep -q -i 'access denied' "$OUT/ts-cert-after.txt" && echo OK || echo FAIL)" \
    "before: $(head -c 120 "$OUT/ts-cert-before.txt"); after: $(head -c 120 "$OUT/ts-cert-after.txt")"
  timeout 15 "$d/tailscale" status --json >"$OUT/ts-status.json" 2>&1
  res "tailscale status --json while logged out" INFO "BackendState $(jq -r '.BackendState // empty' "$OUT/ts-status.json" 2>/dev/null); Self.DNSName '$(jq -r '.Self.DNSName // empty' "$OUT/ts-status.json" 2>/dev/null)'"
  sudo pkill -f "$d/tailscaled" 2>/dev/null
}

FAKE_NAME=probe-fake.tailnet-0000.ts.net
FAKE_TS_LOG=$OUT/fake-tailscale.log
install_fake_tailscale() {
  cat >"$OUT/fake-tailscale" <<EOF
#!/bin/bash
echo "\$(date +%s) uid=\$(id -u) cwd=\$PWD args=\$*" >>"$FAKE_TS_LOG"
case "\$1" in
  status) echo '{"Self":{"DNSName":"$FAKE_NAME."}}' ;;
  cert) /usr/bin/openssl req -x509 -newkey rsa:2048 -nodes -days 90 -subj "/CN=\$2" -keyout "\$2.key" -out "\$2.crt" >/dev/null 2>&1 ;;
  *) exit 1 ;;
esac
EOF
  sudo install -m 0755 "$OUT/fake-tailscale" /usr/local/bin/tailscale
  : >"$FAKE_TS_LOG"
}

# The unit with a fake tailscale on PATH: name lookup, issue, swap, reissue.
check_supervisor_unit() {
  local rc old new line want n0 crt=$SRC/$FAKE_NAME.crt key=$SRC/$FAKE_NAME.key
  rm -f "$SRC"/*.ts.net.crt "$SRC"/*.ts.net.key
  install_fake_tailscale
  # sha_of is chosen once at supervisor start, so shasum goes before the unit does.
  hide shasum
  res "supervisor PATH, shasum hidden" INFO "$(sup_tools)"
  mark_log
  (cd "$SRC" && timeout 300 make agent-install) >"$OUT/agent-install-sup.txt" 2>&1
  rc=$?
  wait_tls 90
  res "unit, no cert: name from tailscale status via jq, cert issued" \
    "$(new_log | grep -q "issuing certificate for $FAKE_NAME\$" && grep -q "args=cert $FAKE_NAME\$" "$FAKE_TS_LOG" && tls_up && echo OK || echo FAIL)" \
    "install exit $rc; log: $(new_log | grep -E 'issuing|ERROR|starting' | head -n 3); fake: $(tail -n 2 "$FAKE_TS_LOG" 2>&1); served: $(served_cn)"
  line=$(new_log | grep -o -E 'starting [0-9a-f]{12}' | tail -n 1)
  want=$(sha256sum "$SRC/loupe" | cut -c1-12)
  res "unit's stable_sha with shasum hidden" "$([ "${line#starting }" = "$want" ] && echo OK || echo FAIL)" "log '$line'; sha256sum $want"

  mark_log
  old=$(sha256sum "$SRC/loupe" | cut -d' ' -f1)
  (cd "$SRC" && timeout 300 go build -ldflags='-s -w' -o loupe.probe-new ./cmd/loupe && mv -f loupe.probe-new loupe) >"$OUT/rebuild.txt" 2>&1
  new=$(sha256sum "$SRC/loupe" | cut -d' ' -f1)
  if [ "$old" = "$new" ]; then
    res "rebuilt binary differs" FAIL "same sha256 $new"
  else
    wait_log "binary changed ${old:0:12} -> ${new:0:12}" 60
    wait_log "starting ${new:0:12}" 60
    wait_tls 60
    res "swap onto a new build with shasum hidden" \
      "$(new_log | grep -q "binary changed ${old:0:12} -> ${new:0:12}" && new_log | grep -q "starting ${new:0:12}" && tls_up && echo OK || echo FAIL)" \
      "$(new_log | grep -E 'binary changed|starting' | head -n 2)"
  fi

  # ensure_cert runs before each start, so an old cert goes at the next restart.
  mark_log
  touch -d '29 days ago' "$crt" "$key"
  n0=$(wc -l <"$FAKE_TS_LOG")
  timeout 90 systemctl --user restart loupe
  wait_tls 90
  res "cert 29 days old: kept at a restart" "$(! new_log | grep -q 'issuing certificate' && [ "$(wc -l <"$FAKE_TS_LOG")" = "$n0" ] && echo OK || echo FAIL)" \
    "$(new_log | grep -E 'issuing|starting' | head -n 2)"
  mark_log
  touch -d '32 days ago' "$crt" "$key"
  timeout 90 systemctl --user restart loupe
  wait_tls 90
  res "cert 32 days old: reissued at the next restart" \
    "$(new_log | grep -q "issuing certificate for $FAKE_NAME\$" && [ "$(wc -l <"$FAKE_TS_LOG")" -gt "$n0" ] && [ -z "$(find "$crt" -mtime +30)" ] && tls_up && echo OK || echo FAIL)" \
    "log: $(new_log | grep -E 'issuing|starting' | head -n 2); cert mtime $(stat -c %y "$crt" | cut -c1-19)"

  timeout 90 systemctl --user stop loupe
  rm -f "$crt" "$key"
  hide jq
  res "supervisor PATH, jq and shasum hidden" INFO "$(sup_tools)"
  mark_log
  timeout 90 systemctl --user start loupe
  wait_tls 90
  res "unit, no cert, no jq: name via python3, cert issued" \
    "$(new_log | grep -q "issuing certificate for $FAKE_NAME\$" && tls_up && echo OK || echo FAIL)" \
    "log: $(new_log | grep -E 'issuing|ERROR|starting' | head -n 3); served: $(served_cn)"
  unhide jq
  (cd "$SRC" && timeout 120 make agent-uninstall) >>"$OUT/agent-install-sup.txt" 2>&1
  unhide shasum
  res "tools restored" INFO "$(sup_tools); still hidden: $(tr '\n' ' ' <"$HIDDEN")"
  sudo rm -f /usr/local/bin/tailscale
  rm -f "$crt" "$key"
}

# make agent-install with linger off, inside a held login session; then the
# session ends, and linger comes back on.
check_linger_off() {
  local name=probe.tailnet-0000.ts.net hp sid t rc
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=$name" \
    -keyout "$SRC/$name.key" -out "$SRC/$name.crt" >/dev/null 2>&1
  sudo su -l "$USER" -c 'exec sleep 900' </dev/null >/dev/null 2>&1 &
  hp=$!
  sleep 3
  loginctl list-sessions --no-legend >"$OUT/sessions.txt" 2>&1
  sid=$(awk -v u="$USER" '$3 == u { print $1; exit }' "$OUT/sessions.txt")
  if [ -z "$sid" ]; then
    echo "-- su made none; systemd-run PAMName=login" >>"$OUT/sessions.txt"
    sudo systemd-run --quiet --unit=probe-hold --uid="$(id -u)" -p PAMName=login /bin/sleep 900 >>"$OUT/sessions.txt" 2>&1
    sleep 3
    loginctl list-sessions --no-legend >>"$OUT/sessions.txt" 2>&1
    sid=$(loginctl list-sessions --no-legend 2>/dev/null | awk -v u="$USER" '$3 == u { print $1; exit }')
  fi
  res "login session held for $USER" INFO "'${sid:-none}': $(tr '\n' ' ' <"$OUT/sessions.txt" | head -c 300)"
  if [ -z "$sid" ]; then
    res "linger off" INFO "no session could be held, so skipped"
    kill "$hp" 2>/dev/null
    return 0
  fi
  sudo loginctl disable-linger "$USER"
  sleep 15
  res "linger off, session held" INFO "Linger=$(loginctl show-user "$USER" -p Linger --value 2>&1); user manager: $(systemctl --user is-system-running 2>&1)"
  mark_log
  (cd "$SRC" && timeout 300 make agent-install) >"$OUT/agent-install-linger.txt" 2>&1
  rc=$?
  wait_tls 90
  res "agent-install with linger off prints the warning" "$(grep -q 'warning: linger is off' "$OUT/agent-install-linger.txt" && echo OK || echo FAIL)" \
    "exit $rc: $(tail -n 2 "$OUT/agent-install-linger.txt")"
  res "unit serves with linger off while logged in" "$(tls_up && echo OK || echo FAIL)" "$(new_log | grep -E 'starting|ERROR' | head -n 2)"
  t=$(now)
  sudo loginctl terminate-session "$sid" >/dev/null 2>&1
  sudo systemctl stop probe-hold >/dev/null 2>&1
  kill "$hp" 2>/dev/null
  until [ -z "$(pgrep -f 'loupe-supervisor.sh')" ] && ! tls_up; do
    [ $(($(now) - t)) -ge 90 ] && break
    sleep 1
  done
  res "session ended with linger off: loupe stops" "$([ -z "$(pgrep -f 'loupe-supervisor.sh')" ] && ! tls_up && echo OK || echo FAIL)" \
    "$(($(now) - t)) s; pgrep: '$(pgrep -af 'loupe-supervisor.sh|/[.]run/loupe-' | tr '\n' ' ')'; user@$(id -u): $(systemctl is-active "user@$(id -u).service" 2>&1)"
  t=$(now)
  sudo loginctl enable-linger "$USER"
  wait_tls 120
  res "enable-linger starts the enabled unit" "$(tls_up && echo OK || echo FAIL)" "$(($(now) - t)) s; user@$(id -u): $(systemctl is-active "user@$(id -u).service" 2>&1)"
  wait_bus
  (cd "$SRC" && timeout 120 make agent-uninstall) >>"$OUT/agent-install-linger.txt" 2>&1
  rm -f "$SRC/$name.crt" "$SRC/$name.key"
}

# WebTransport and raw QUIC to a TLS loupe on :18456. The host's own eth0
# address still routes over lo, so the probe runs in a netns over a veth pair.
netns_up() {
  sudo ip netns add probe &&
    sudo ip link add veth-h type veth peer name veth-p &&
    sudo ip link set veth-p netns probe &&
    sudo ip addr add 10.77.0.1/24 dev veth-h &&
    sudo ip link set veth-h up &&
    sudo ip netns exec probe ip addr add 10.77.0.2/24 dev veth-p &&
    sudo ip netns exec probe ip link set veth-p up &&
    sudo ip netns exec probe ip link set lo up
}
check_wt_quic() {
  local cert=$OUT/wt.crt key=$OUT/wt.key host=10.77.0.1 label="netns over veth" mode rc s u n a=()
  local ns=(sudo ip netns exec probe)
  if ! netns_up >"$OUT/netns.txt" 2>&1; then
    host=$(ip -4 route get 1.1.1.1 | grep -o -E 'src [0-9.]+' | cut -d' ' -f2)
    ns=()
    label="same host"
  fi
  res "WT/QUIC path" INFO "$label to $host; from the client: $("${ns[@]}" ip route get "$host" 2>&1 | head -n 1); veth-h mtu $(cat /sys/class/net/veth-h/mtu 2>/dev/null); $(tail -c 150 "$OUT/netns.txt")"
  res "UDP buffer sysctls" INFO "rmem_max $(sysctl -n net.core.rmem_max) wmem_max $(sysctl -n net.core.wmem_max)"
  openssl req -x509 -newkey rsa:2048 -nodes -days 7 -subj "/CN=$host" -addext "subjectAltName=IP:$host" \
    -keyout "$key" -out "$cert" >/dev/null 2>&1
  stop_loupe
  URL=https://127.0.0.1:$PORT
  printf 'header = "Authorization: Bearer %s"\ninsecure\n' "$TOKEN" >"$CURL_CFG"
  LFLAGS=(-no-simulators -no-ios-devices -addr ":$PORT" -tls-cert "$cert" -tls-key "$key"
    -emulator-pause 900 -emulator-shutdown 1800 -trace "$OUT/trace-wt.jsonl")
  start_loupe "${ENVS[@]}" || return 1
  boot wt || return 1
  u="https://$host:$PORT/wt?target=$T&token=$TOKEN"
  for mode in wt quic wt-tap; do
    case $mode in
      wt) a=(-acks) ;;
      quic) a=(-acks -quic) ;;
      wt-tap) a=(-tap 540,1200 -tapafter 2s) ;;
    esac
    timeout 90 "${ns[@]}" "$OUT/bin/wtprobe" -for 20s -summary "$OUT/wtprobe-$mode.json" "${a[@]}" "$u" >"$OUT/wtprobe-$mode.txt" 2>&1
    rc=$?
    n=$(jq -r '.frames // 0' "$OUT/wtprobe-$mode.json" 2>/dev/null || echo 0)
    s=$(jq -c '{frames, fpsP50, stalls200, maxGapMs, kbps, acksSent, ackErrs}' "$OUT/wtprobe-$mode.json" 2>/dev/null)
    res "stream over $mode ($label, 20 s)" "$([ "${n:-0}" -gt 0 ] && echo OK || echo FAIL)" "exit $rc: ${s:-no summary}; $(grep -v '^SUMMARY' "$OUT/wtprobe-$mode.txt" | tail -c 200)"
  done
  res "input records in the trace after wt-tap" INFO "$(grep -c -i -E '"(tap|touch|input)' "$OUT/trace-wt.jsonl" 2>/dev/null)"
  res "quic-go buffer warning in loupe's log" INFO "$(grep -i -E 'buffer size|receive buffer|send buffer' "$OUT/loupe-$RUN.log" | head -n 2 | tr '\n' ' ')"
}

# A display present: loupe should leave the GPU mode and Qt platform alone.
# Xvfb is software GL, so boot and frames are INFO, not a vet of a GPU desktop.
check_gpu_host_xvfb() {
  local sp xp booted frames args env i
  api POST "/api/devices/shutdown?target=$T" "$OUT/shutdown-wt.json" --max-time 60 >/dev/null
  stop_loupe
  kill_emu
  command -v Xvfb >/dev/null || { timeout 120 sudo apt-get update -qq && timeout 300 sudo apt-get install -y -qq xvfb; } >"$OUT/xvfb-install.txt" 2>&1
  Xvfb :99 -screen 0 1920x1080x24 -nolisten tcp </dev/null >"$OUT/xvfb.log" 2>&1 &
  xp=$!
  for i in $(seq 1 20); do [ -S /tmp/.X11-unix/X99 ] && break; sleep 0.5; done
  res "Xvfb :99" INFO "$(command -v Xvfb); $(ls -l /tmp/.X11-unix/X99 2>&1)"
  # A failed boot may not leave the emulator running, so sample it as it starts.
  (
    for i in $(seq 1 200); do
      p=$(pgrep -f "qemu-system.*$AVD|emulator.*-avd $AVD|emulator.*@$AVD" | head -n 1)
      if [ -n "$p" ]; then
        sleep 2
        ps -ww -o args= -p "$p" >"$OUT/xvfb-emu-args.txt"
        tr '\0' '\n' <"/proc/$p/environ" >"$OUT/xvfb-emu-env.txt"
        break
      fi
      sleep 1
    done
  ) </dev/null >/dev/null 2>&1 &
  sp=$!
  URL=http://127.0.0.1:$PORT
  LFLAGS=(-no-simulators -no-ios-devices -addr "127.0.0.1:$PORT" -emulator-pause 900 -emulator-shutdown 1800 -trace "$OUT/trace-xvfb.jsonl")
  start_loupe "${ENVS[@]}" DISPLAY=:99 || { kill "$xp" "$sp" 2>/dev/null; return 1; }
  boot xvfb 240 INFO
  booted=$?
  kill "$sp" 2>/dev/null
  args=$(grep -o -E -- '-gpu [^ ]+|-no-window' "$OUT/xvfb-emu-args.txt" 2>/dev/null | tr '\n' ' ')
  env=$(grep -E '^(QT_QPA_PLATFORM|DISPLAY|WAYLAND_DISPLAY)=' "$OUT/xvfb-emu-env.txt" 2>/dev/null | tr '\n' ' ')
  res "DISPLAY set: emulator gets -gpu host and no offscreen Qt" \
    "$(grep -q -- '-gpu host' <<<"$args" && ! grep -q 'QT_QPA_PLATFORM=offscreen' <<<"$env" && grep -q 'DISPLAY=:99' <<<"$env" && echo OK || echo FAIL)" \
    "args: ${args:-none sampled}; env: ${env:-none sampled}"
  if [ "$booted" = 0 ]; then
    timeout 60 "$OUT/bin/wsprobe" -for 20s -token "$TOKEN" -out "$OUT/wsprobe-xvfb.jsonl" "ws://127.0.0.1:$PORT/ws?target=$T" >"$OUT/wsprobe-xvfb.txt" 2>&1
    frames=$(jq -s '[.[] | select(.summary) | .frames] | add // 0' "$OUT/wsprobe-xvfb.jsonl" 2>/dev/null || echo 0)
    res "stream with -gpu host on Xvfb (wsprobe 20 s)" INFO "$frames frames; $(tail -c 200 "$OUT/wsprobe-xvfb.txt")"
  else
    cp ~/.cache/loupe/emulator-$AVD.log "$OUT/emulator-xvfb.log" 2>/dev/null
    res "emulator log, -gpu host on Xvfb" INFO "$(grep -i -E 'error|fail|gl|egl' ~/.cache/loupe/emulator-$AVD.log 2>/dev/null | tail -n 4 | tr '\n' ' ')"
  fi
  api POST "/api/devices/shutdown?target=$T" "$OUT/shutdown-xvfb.json" --max-time 60 >/dev/null
  stop_loupe
  kill_emu
  kill "$xp" 2>/dev/null
}

run_vet2() {
  # The probe keeps its own jq; check_supervisor_unit hides the system one.
  mkdir -p "$OUT/jqbin" ~/Android
  cp "$(command -v jq)" "$OUT/jqbin/jq"
  export PATH=$OUT/jqbin:$PATH
  ln -sfn "$SDK" ~/Android/Sdk
  check_supervisor_branches
  check_tailscale_operator
  check_supervisor_unit
  check_linger_off
  "$ADB" kill-server >/dev/null 2>&1
  android_setup
  ENVS=("PATH=$SDK/platform-tools:$PATH")
  check_wt_quic
  check_gpu_host_xvfb
}

# ---- inhibit: the lock when polkit grants it ---------------------------------
# Probes 3 and 4 only saw polkit refuse the inhibitor. A rule for the runner
# user makes logind grant it, so loupe's hold, release and crash paths run
# against a real logind. The synthetic target needs no AVD.
inhibit_line() { systemd-inhibit --list 2>/dev/null | grep -E '^ *loupe ' | head -1; }
wait_inhibit() { # held|gone SECONDS -> prints seconds taken; 1 on timeout
  local t=$(now) cur
  while [ $(($(now) - t)) -lt "$2" ]; do
    cur=$(inhibit_line)
    if { [ "$1" = held ] && [ -n "$cur" ]; } || { [ "$1" = gone ] && [ -z "$cur" ]; }; then
      echo $(($(now) - t))
      return 0
    fi
    sleep 0.5
  done
  echo "over $2"
  return 1
}

run_inhibit() {
  local a s p wp logf frames
  for a in org.freedesktop.login1.inhibit-block-sleep org.freedesktop.login1.inhibit-block-idle; do
    res "polkit defaults for $a" INFO "$(pkaction --action-id "$a" --verbose 2>&1 | grep -E 'implicit (any|inactive|active)' | tr -s ' ' | tr '\n' ';')"
  done
  command -v ffmpeg >/dev/null || { sudo apt-get update -qq && sudo apt-get install -y -qq --no-install-recommends ffmpeg; } >"$OUT/apt-ffmpeg.txt" 2>&1
  res "ffmpeg for the synthetic target" INFO "$(command -v ffmpeg || echo "missing: $(tail -n 2 "$OUT/apt-ffmpeg.txt")")"
  # Stock policy, from inside a PAM login session (pam_systemd registers one),
  # where pkaction says active and inactive sessions get "yes".
  sudo systemd-run --quiet --wait --collect --pipe --uid="$(id -u)" -p PAMName=login \
    /bin/sh -c 'echo "session: ${XDG_SESSION_ID:-none} $(loginctl show-session "${XDG_SESSION_ID:-x}" -p Seat -p Remote -p Type -p Class -p State 2>&1 | tr "\n" " ")"; systemd-inhibit --what=sleep:idle --who=loupe-probe-session --why=probe --mode=block /bin/sh -c "systemd-inhibit --list | grep loupe-probe-session"' \
    </dev/null >"$OUT/inhibit-session.txt" 2>&1
  if grep -q '^ *loupe-probe-session ' "$OUT/inhibit-session.txt"; then
    res "inhibitor from a login session, stock polkit" OK "$(tr '\n' ' ' <"$OUT/inhibit-session.txt" | head -c 300)"
  else
    res "inhibitor from a login session, stock polkit" FAIL "$(tr '\n' ' ' <"$OUT/inhibit-session.txt" | head -c 300)"
  fi
  # The rule exactly as the docs give it, with no polkit restart: polkitd
  # reloads rules.d on its own.
  sudo tee /etc/polkit-1/rules.d/49-loupe.rules >/dev/null <<EOF
polkit.addRule(function(action, subject) {
  if (action.id == "org.freedesktop.login1.inhibit-block-sleep" &&
      subject.user == "$(id -un)") {
    return polkit.Result.YES;
  }
});
EOF
  sleep 3
  journalctl --no-pager -u polkit -n 5 >"$OUT/polkit-restart.txt" 2>&1
  systemd-inhibit --what=sleep:idle --who=loupe-probe-grant --why=probe --mode=block sleep 20 >"$OUT/inhibit-grant-shell.txt" 2>&1 &
  p=$!
  sleep 2
  if systemd-inhibit --list 2>&1 | grep -q loupe-probe-grant; then
    res "inhibitor from the job shell, polkit rule on" OK "sleep:idle block listed"
  else
    res "inhibitor from the job shell, polkit rule on" FAIL "$(head -c 300 "$OUT/inhibit-grant-shell.txt"); polkit restart: $(tail -c 200 "$OUT/polkit-restart.txt")"
  fi
  kill "$p" 2>/dev/null
  wait "$p" 2>/dev/null

  LFLAGS=(-no-simulators -no-ios-devices -no-devices -synthetic -addr "127.0.0.1:$PORT" -trace "$OUT/trace-inhibit.jsonl")
  start_loupe || return
  logf=$OUT/loupe-$RUN.log
  res "loupe inhibitor before any viewer" "$([ -z "$(inhibit_line)" ] && echo OK || echo FAIL)" "$(inhibit_line)"

  "$OUT/bin/wsprobe" -for 20s -token "$TOKEN" -out "$OUT/wsprobe-inhibit-1.jsonl" "ws://127.0.0.1:$PORT/ws?target=synthetic" >"$OUT/wsprobe-inhibit-1.txt" 2>&1 &
  wp=$!
  if s=$(wait_inhibit held 10); then
    res "loupe inhibitor while a viewer streams" OK "listed $s s after the viewer opened: $(inhibit_line)"
  else
    res "loupe inhibitor while a viewer streams" FAIL "not listed in $s s; log: $(grep 'keep awake' "$logf" | tail -n 2)"
  fi
  wait "$wp"
  frames=$(jq -s '[.[] | select(.summary) | .frames] | add // 0' "$OUT/wsprobe-inhibit-1.jsonl" 2>/dev/null || echo 0)
  res "synthetic stream (wsprobe 20 s)" INFO "$frames frames; $(tail -c 150 "$OUT/wsprobe-inhibit-1.txt")"
  if s=$(wait_inhibit gone 30); then
    res "loupe inhibitor after the viewer closes" OK "gone $s s after wsprobe exited"
  else
    res "loupe inhibitor after the viewer closes" FAIL "still listed $s s on: $(inhibit_line)"
  fi

  "$OUT/bin/wsprobe" -for 60s -token "$TOKEN" -out "$OUT/wsprobe-inhibit-2.jsonl" "ws://127.0.0.1:$PORT/ws?target=synthetic" >"$OUT/wsprobe-inhibit-2.txt" 2>&1 &
  wp=$!
  if wait_inhibit held 10 >/dev/null; then
    kill -9 "$LPID"
    LPID=
    if s=$(wait_inhibit gone 30); then
      res "loupe inhibitor after kill -9 of loupe" OK "gone $s s after the kill"
    else
      res "loupe inhibitor after kill -9 of loupe" FAIL "still listed $s s on: $(inhibit_line)"
    fi
  else
    res "loupe inhibitor after kill -9 of loupe" FAIL "not held for the second viewer"
  fi
  kill "$wp" 2>/dev/null
  wait "$wp" 2>/dev/null
  res "loupe log, keep awake lines" INFO "$(grep 'keep awake' "$logf" | tr '\n' ';')"
  res "keep-awake warnings with the rule on" "$(grep -q 'warning: keep awake' "$logf" && echo FAIL || echo OK)" "$(grep -c 'warning: keep awake' "$logf")"
}

# The same rule with loupe under the systemd user unit, which runs outside any
# logind session. The holder's cgroup shows where the lock came from.
run_inhibit_unit() {
  local name=probe.tailnet-0000.ts.net rc s p wp frames utoken
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=$name" \
    -keyout "$SRC/$name.key" -out "$SRC/$name.crt" >"$OUT/cert-unit.txt" 2>&1
  mark_log
  (cd "$SRC" && timeout 300 make agent-install) >"$OUT/agent-install-inhibit.txt" 2>&1
  rc=$?
  wait_tls 90
  res "make agent-install, polkit rule on" "$([ $rc = 0 ] && tls_up && echo OK || echo FAIL)" "exit $rc: $(tail -c 200 "$OUT/agent-install-inhibit.txt")"
  res "unit inhibitor before any viewer" "$([ -z "$(inhibit_line)" ] && echo OK || echo FAIL)" "$(inhibit_line)"
  utoken=$(cat ~/.cache/loupe/token 2>/dev/null)
  "$OUT/bin/wsprobe" -for 20s -token "$utoken" -out "$OUT/wsprobe-inhibit-unit.jsonl" "wss://127.0.0.1:$PORT/ws?target=synthetic" >"$OUT/wsprobe-inhibit-unit.txt" 2>&1 &
  wp=$!
  if s=$(wait_inhibit held 10); then
    p=$(inhibit_line | awk '{print $4}')
    res "unit inhibitor while a viewer streams" OK "listed $s s after the viewer opened: $(inhibit_line); holder cgroup: $(cat "/proc/$p/cgroup" 2>&1 | tr '\n' ' ')"
  else
    res "unit inhibitor while a viewer streams" FAIL "not listed in $s s; log: $(new_log | grep 'keep awake' | tail -n 2)"
  fi
  wait "$wp"
  frames=$(jq -s '[.[] | select(.summary) | .frames] | add // 0' "$OUT/wsprobe-inhibit-unit.jsonl" 2>/dev/null || echo 0)
  res "synthetic stream from the unit (wsprobe 20 s)" INFO "$frames frames; $(tail -c 150 "$OUT/wsprobe-inhibit-unit.txt")"
  if s=$(wait_inhibit gone 30); then
    res "unit inhibitor after the viewer closes" OK "gone $s s after wsprobe exited"
  else
    res "unit inhibitor after the viewer closes" FAIL "still listed $s s on: $(inhibit_line)"
  fi
  res "unit log, keep awake lines" INFO "$(new_log | grep 'keep awake' | tr '\n' ';')"
  res "unit keep-awake warnings with the rule on" "$(new_log | grep -q 'warning: keep awake' && echo FAIL || echo OK)" "$(new_log | grep -c 'warning: keep awake')"
  (cd "$SRC" && timeout 120 make agent-uninstall) >>"$OUT/agent-install-inhibit.txt" 2>&1
  rm -f "$SRC/$name.crt" "$SRC/$name.key"
}

# ---- seat: stock polkit with a local console session -------------------------
# polkit 127 judges a process that is in no session by its user's display
# session (sd_uid_get_display). An autologin on tty1 gives the runner user a
# local session on seat0. With no polkit rule, does the lock come, and does it
# go again after that session logs out?
need_ffmpeg() {
  command -v ffmpeg >/dev/null || { sudo apt-get update -qq && sudo apt-get install -y -qq --no-install-recommends ffmpeg; } >"$OUT/apt-ffmpeg.txt" 2>&1
  res "ffmpeg for the synthetic target" INFO "$(command -v ffmpeg || echo "missing: $(tail -n 2 "$OUT/apt-ffmpeg.txt")")"
}
seat_session() {
  local s
  for s in $(loginctl list-sessions --no-legend 2>/dev/null | awk '{print $1}'); do
    if [ "$(loginctl show-session "$s" -p TTY --value 2>/dev/null)" = tty1 ] &&
      [ "$(loginctl show-session "$s" -p Name --value 2>/dev/null)" = "$(id -un)" ]; then
      echo "$s"
      return 0
    fi
  done
  return 1
}
sess_props() { loginctl show-session "$1" -p Seat -p VTNr -p TTY -p Active -p State -p Type -p Class -p Remote 2>&1 | tr '\n' ' '; }
user_display() { loginctl show-user "$(id -un)" -p Display -p Sessions 2>&1 | tr '\n' ' '; }
lock_try() { # TAG -> "shell=yes|no unit=yes|no": systemd-inhibit from the job shell, then from a user unit
  local r1=no r2=no p
  systemd-inhibit --what=sleep:idle --who="$1-shell" --why=probe --mode=block sleep 6 >"$OUT/$1-shell.txt" 2>&1 &
  p=$!
  sleep 2
  systemd-inhibit --list 2>/dev/null | grep -q "$1-shell" && r1=yes
  wait "$p"
  systemd-run --user --quiet --collect --unit="$1-unit" systemd-inhibit --what=sleep:idle --who="$1-unit" \
    --why=probe --mode=block sleep 6 >"$OUT/$1-unit.txt" 2>&1
  sleep 2
  systemd-inhibit --list 2>/dev/null | grep -q "$1-unit" && r2=yes
  echo "shell=$r1 unit=$r2; shell said: $(head -c 120 "$OUT/$1-shell.txt")"
}
viewer_lock() { # TOKEN SCHEME [SECONDS] -> "held N s after a viewer opened" or "not held in SECONDS s"
  local s wp n=${3:-10}
  "$OUT/bin/wsprobe" -for "$((n + 2))s" -token "$1" -out "$OUT/wsprobe-seat-$RUN.jsonl" "$2://127.0.0.1:$PORT/ws?target=synthetic" >"$OUT/wsprobe-seat-$RUN.txt" 2>&1 &
  wp=$!
  RUN=$((RUN + 1))
  if s=$(wait_inhibit held "$n"); then echo "held $s s after a viewer opened: $(inhibit_line)"; else echo "not held in $n s"; fi
  kill "$wp" 2>/dev/null
  wait "$wp" 2>/dev/null
}
run_seat() {
  local s i r name=probe.tailnet-0000.ts.net utoken
  need_ffmpeg
  res "seats" INFO "$(loginctl list-seats --no-legend 2>&1 | tr '\n' ' ')"
  res "seat0" INFO "$(loginctl show-seat seat0 -p CanTTY -p CanGraphical -p ActiveSession 2>&1 | tr '\n' ' ')"
  res "tty1 and the active VT" INFO "$(ls -l /dev/tty1 2>&1); active: $(cat /sys/class/tty/tty0/active 2>&1)"
  res "polkit rules.d" INFO "$(ls /etc/polkit-1/rules.d/ 2>&1 | tr '\n' ' ')"
  res "display session before autologin" INFO "$(user_display)"
  res "stock polkit, no local session" INFO "$(lock_try seat-none)"
  sudo mkdir -p /etc/systemd/system/getty@tty1.service.d
  printf '[Service]\nExecStart=\nExecStart=-/sbin/agetty --autologin %s --noclear %%I $TERM\n' "$(id -un)" |
    sudo tee /etc/systemd/system/getty@tty1.service.d/autologin.conf >/dev/null
  sudo systemctl daemon-reload
  sudo systemctl restart getty@tty1 >"$OUT/getty.txt" 2>&1
  sudo chvt 1 >>"$OUT/getty.txt" 2>&1
  s=
  for i in $(seq 1 30); do s=$(seat_session) && break; sleep 1; done
  if [ -z "$s" ]; then
    res "autologin session on tty1" FAIL "none in 30 s: $(tail -c 200 "$OUT/getty.txt"); $(systemctl status getty@tty1 --no-pager 2>&1 | tail -n 3 | tr '\n' ' ')"
    return
  fi
  res "autologin session on tty1" OK "session $s: $(sess_props "$s")"
  res "display session with tty1 logged in" INFO "$(user_display)"
  res "stock polkit, tty1 logged in" INFO "$(lock_try seat-tty1)"

  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=$name" \
    -keyout "$SRC/$name.key" -out "$SRC/$name.crt" >"$OUT/cert-seat.txt" 2>&1
  mark_log
  (cd "$SRC" && timeout 300 make agent-install) >"$OUT/agent-install-seat.txt" 2>&1
  wait_tls 90
  utoken=$(cat ~/.cache/loupe/token 2>/dev/null)
  res "loupe under the unit, stock polkit, tty1 logged in" INFO "$(viewer_lock "$utoken" wss)"

  sudo systemctl stop getty@tty1 >>"$OUT/getty.txt" 2>&1
  for i in $(seq 1 20); do seat_session >/dev/null || break; sleep 1; done
  res "display session after tty1 logs out" INFO "$(user_display)"
  res "stock polkit, tty1 logged out" INFO "$(lock_try seat-gone)"
  res "loupe under the unit, stock polkit, tty1 logged out" INFO "$(viewer_lock "$utoken" wss)"

  # The same loupe, not restarted, after tty1 logs in again. It was refused
  # just now, so it should ask again within a minute.
  sudo systemctl start getty@tty1 >>"$OUT/getty.txt" 2>&1
  sudo chvt 1 >>"$OUT/getty.txt" 2>&1
  s=
  for i in $(seq 1 30); do s=$(seat_session) && break; sleep 1; done
  res "tty1 logs in again" "$([ -n "$s" ] && echo OK || echo FAIL)" "session ${s:-none}; $(user_display)"
  r=$(viewer_lock "$utoken" wss 75)
  res "loupe under the unit, tty1 logged in again, no restart" "$(echo "$r" | grep -q '^held' && echo OK || echo FAIL)" "$r"
  sudo systemctl stop getty@tty1 >>"$OUT/getty.txt" 2>&1
  res "unit log, keep awake lines (seat)" INFO "$(new_log | grep 'keep awake' | tr '\n' ';')"
  (cd "$SRC" && timeout 120 make agent-uninstall) >>"$OUT/agent-install-seat.txt" 2>&1
  rm -f "$SRC/$name.crt" "$SRC/$name.key"
}

# ---- vm: reboot with linger, and real suspend, in a nested Ubuntu guest -------
# The runner can't reboot or suspend itself, but it has KVM, so a QEMU guest
# can. The guest has S3 turned on, and QMP reads its run state from outside, so
# no login inside the guest is open while logind decides whether it is idle.
VM=$OUT/vm
GPORT=28456
GIMG=https://cloud-images.ubuntu.com/resolute/current/resolute-server-cloudimg-amd64.img
g() { ssh -i "$VM/key" -p 2222 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null \
  -o ConnectTimeout=5 -o LogLevel=ERROR loupe@127.0.0.1 "$@"; }
qmp() { # COMMAND -> the reply's "return" as JSON
  python3 -I - "$VM/qmp.sock" "$1" <<'EOF'
import json, socket, sys
s = socket.socket(socket.AF_UNIX)
s.connect(sys.argv[1])
f = s.makefile('rw')
def rd():
    while True:
        m = json.loads(f.readline())
        if 'event' not in m:
            return m
rd()
for c in ('qmp_capabilities', sys.argv[2]):
    f.write(json.dumps({'execute': c}) + '\n')
    f.flush()
    r = rd()
print(json.dumps(r.get('return', r)))
EOF
}
vm_status() { qmp query-status 2>/dev/null | jq -r .status; }
is_suspended() { [ "$(vm_status)" = suspended ]; }
is_running() { [ "$(vm_status)" = running ]; }
gtls_up() { curl -kfsS -o /dev/null --max-time 3 "https://127.0.0.1:$GPORT/healthz" 2>/dev/null; }
gtls_down() { ! gtls_up; }
g_up() { g true 2>/dev/null; }
wait_until() { # SECONDS CMD... -> prints seconds taken
  local t=$(now)
  while [ $(($(now) - t)) -lt "$1" ]; do
    "${@:2}" && { echo $(($(now) - t)); return 0; }
    sleep 1
  done
  echo "over $1"
  return 1
}
# Watches the run state for SECONDS; prints when it first left "running", or "running throughout".
watch_state() {
  local t=$(now) st
  while [ $(($(now) - t)) -lt "$1" ]; do
    st=$(vm_status)
    [ "$st" != running ] && { echo "$st after $(($(now) - t)) s"; return 0; }
    sleep 2
  done
  echo "running throughout $1 s"
}
# A non-tty login keeps logind's idle hint false, so setup steps can't be
# interrupted by IdleAction. It is off during every observation window. Killing
# only the local ssh leaves the guest's sleep running and its session open, so
# keeper_off kills it in the guest.
KEEPER=
keeper_on() { [ -n "$KEEPER" ] && return; g 'exec sleep 3001' </dev/null >/dev/null 2>&1 & KEEPER=$!; sleep 2; }
keeper_off() {
  [ -n "$KEEPER" ] || return 0
  g "pkill -f '^sleep 3001\$'" >/dev/null 2>&1
  kill "$KEEPER" 2>/dev/null
  wait "$KEEPER" 2>/dev/null
  KEEPER=
  sleep 3
}
glock_wait() { # SECONDS -> "held N s" or "none in SECONDS s", polling over ssh; keeper on
  local t=$(now) l
  while [ $(($(now) - t)) -lt "$1" ]; do
    l=$(glock)
    [ "$l" != none ] && [ -n "$l" ] && { echo "held $(($(now) - t)) s: $l"; return 0; }
    sleep 5
  done
  echo "none in $1 s"
  return 1
}
# A root service in no session logs logind's idle hint, every session and the
# inhibitors every 5 s, so a window that does not end in sleep says why.
idlelog_start() {
  g 'cat > /tmp/idlelog.sh' <<'EOF'
while :; do
  echo "== $(date -u +%T) $(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager IdleHint)"
  for s in $(loginctl list-sessions --no-legend | awk '{print $1}'); do
    echo "  session $s $(loginctl show-session "$s" -p Class -p Type -p State -p IdleHint -p Remote -p Service | tr '\n' ' ')"
  done
  systemd-inhibit --list 2>/dev/null | grep -Ev '^(WHO|$)|listed' | sed 's/^/  inhibit /'
  sleep 5
done
EOF
  g 'sudo systemd-run --unit=probe-idlelog /bin/sh /tmp/idlelog.sh' >"$OUT/guest-idlelog-start.txt" 2>&1
}
WAKES=0
gview() { # SECONDS TAG -> starts a viewer against the guest, sets VP
  "$OUT/bin/wsprobe" -for "$1s" -token "$GTOKEN" -out "$OUT/wsprobe-vm-$2.jsonl" "wss://127.0.0.1:$GPORT/ws?target=synthetic" >"$OUT/wsprobe-vm-$2.txt" 2>&1 &
  VP=$!
}
gframes() { jq -s '[.[] | select(.summary) | .frames] | add // 0' "$OUT/wsprobe-vm-$1.jsonl" 2>/dev/null || echo 0; }
glock() { g "systemd-inhibit --list 2>/dev/null | grep -E '^ *loupe ' || echo none" 2>&1 | head -c 200; }
wake() { # TAG
  local s
  qmp system_wakeup >/dev/null
  WAKES=$((WAKES + 1))
  s=$(wait_until 30 is_running)
  res "wake ($1)" "$(is_running && echo OK || echo FAIL)" "running $s s after system_wakeup"
  s=$(wait_until 60 gtls_up)
  res "loupe after resume ($1)" "$(gtls_up && echo OK || echo FAIL)" "/healthz $s s after system_wakeup"
}

vm_boot() {
  local s
  mkdir -p "$VM"
  if [ -e /dev/kvm ] && ! { [ -r /dev/kvm ] && [ -w /dev/kvm ]; }; then
    echo 'KERNEL=="kvm", GROUP="kvm", MODE="0666", OPTIONS+="static_node=kvm"' |
      sudo tee /etc/udev/rules.d/99-loupe-kvm.rules >/dev/null
    sudo udevadm control --reload-rules
    sudo udevadm trigger --name-match=kvm
    sleep 2
  fi
  { sudo apt-get update -qq && sudo apt-get install -y -qq --no-install-recommends qemu-system-x86 qemu-utils cloud-image-utils; } >"$OUT/apt-qemu.txt" 2>&1 ||
    { res "qemu install" FAIL "$(tail -c 300 "$OUT/apt-qemu.txt")"; return 1; }
  res "qemu" INFO "$(qemu-system-x86_64 --version | head -1)"
  curl -fsSL -o "$VM/base.img" "$GIMG" || { res "guest image" FAIL "download failed"; return 1; }
  qemu-img create -q -f qcow2 -F qcow2 -b "$VM/base.img" "$VM/disk.qcow2" 20G
  ssh-keygen -q -t ed25519 -N '' -f "$VM/key"
  cat >"$VM/user-data" <<EOF
#cloud-config
users:
  - name: loupe
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    ssh_authorized_keys:
      - $(cat "$VM/key.pub")
EOF
  printf 'instance-id: loupe-probe\nlocal-hostname: loupe-probe\n' >"$VM/meta-data"
  cloud-localds "$VM/seed.img" "$VM/user-data" "$VM/meta-data"
  qemu-system-x86_64 -enable-kvm -cpu host -smp 2 -m 4096 -machine pc -global PIIX4_PM.disable_s3=0 \
    -drive file="$VM/disk.qcow2",if=virtio -drive file="$VM/seed.img",if=virtio,format=raw \
    -netdev user,id=n0,hostfwd=tcp:127.0.0.1:2222-:22,hostfwd=tcp:127.0.0.1:$GPORT-:18456 \
    -device virtio-net-pci,netdev=n0 -qmp unix:"$VM/qmp.sock",server=on,wait=off \
    -serial file:"$OUT/guest-serial.log" -display none -daemonize -pidfile "$VM/qemu.pid" >"$OUT/qemu.txt" 2>&1 ||
    { res "guest boots" FAIL "$(tail -c 300 "$OUT/qemu.txt")"; return 1; }
  s=$(wait_until 300 g_up) || { res "guest boots" FAIL "no ssh in $s s; serial: $(tail -c 300 "$OUT/guest-serial.log")"; return 1; }
  res "guest boots" OK "ssh $s s after qemu started"
  g 'cloud-init status --wait' >"$OUT/guest-cloud-init.txt" 2>&1
  g 'sudo apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends make ffmpeg polkitd jq' >"$OUT/guest-apt.txt" 2>&1 ||
    res "guest packages" FAIL "$(tail -c 300 "$OUT/guest-apt.txt")"
  res "guest" INFO "$(g '. /etc/os-release; echo "$PRETTY_NAME, $(uname -srm), $(systemctl --version | head -1), polkit $(pkaction --version 2>&1)"' 2>&1)"
  res "guest sleep states" INFO "$(g 'echo "state: $(cat /sys/power/state); mem_sleep: $(cat /sys/power/mem_sleep)"' 2>&1)"
}

vm_install() {
  local name=probe.tailnet-0000.ts.net s
  cp "$LOUPE" "$SRC/loupe"
  # The runner's own run log would read as the guest's.
  tar -C "$SRC" --exclude=.git --exclude='*.log' -czf "$VM/src.tgz" .
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=$name" \
    -keyout "$VM/$name.key" -out "$VM/$name.crt" >"$OUT/cert-vm.txt" 2>&1
  g 'mkdir -p ~/loupe && tar -xzf - -C ~/loupe' <"$VM/src.tgz"
  g "cat > ~/loupe/$name.crt" <"$VM/$name.crt"
  g "cat > ~/loupe/$name.key" <"$VM/$name.key"
  # The guest has no Go: -o build installs the binary copied in.
  g 'sudo loginctl enable-linger loupe && cd ~/loupe && make -o build agent-install' >"$OUT/guest-agent-install.txt" 2>&1
  s=$(wait_until 90 gtls_up)
  res "guest: make agent-install" "$(gtls_up && echo OK || echo FAIL)" "/healthz $s s; $(tail -c 200 "$OUT/guest-agent-install.txt")"
  GTOKEN=$(g 'cat ~/.cache/loupe/token' 2>/dev/null)
}

vm_reboot() {
  local s
  g 'sudo systemctl reboot' >/dev/null 2>&1
  s=$(wait_until 60 gtls_down)
  res "guest reboot begins" INFO "/healthz gone $s s after systemctl reboot"
  s=$(wait_until 300 gtls_up)
  res "loupe after a reboot, before any login" "$(gtls_up && echo OK || echo FAIL)" "/healthz $s s after it went down; no ssh until then"
  res "guest after reboot" INFO "$(g 'echo "linger: $(loginctl show-user loupe -p Linger --value); unit active since: $(systemctl --user show loupe -p ActiveEnterTimestamp --value); this login since: $(loginctl show-session "$XDG_SESSION_ID" -p Timestamp --value); sessions: $(loginctl list-sessions --no-legend | wc -l)"' 2>&1)"
  gview 10 reboot
  wait "$VP"
  res "stream from the guest after reboot (10 s)" INFO "$(gframes reboot) frames"
}

vm_suspend() {
  local s r slept=no
  keeper_on
  # KillUserProcesses makes each ssh login end with its command, so no
  # leftover session holds the idle hint false. loupe runs under the user
  # manager (linger), which it does not touch.
  g 'sudo mkdir -p /etc/systemd/logind.conf.d && printf "[Login]\nIdleAction=suspend\nIdleActionSec=60\nKillUserProcesses=yes\n" | sudo tee /etc/systemd/logind.conf.d/50-probe.conf >/dev/null && echo deep | sudo tee /sys/power/mem_sleep >/dev/null && sudo systemctl restart systemd-logind && sleep 2 && echo "mem_sleep: $(cat /sys/power/mem_sleep); $(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager IdleAction) $(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager IdleActionUSec)"' >"$OUT/guest-idle.txt" 2>&1
  res "guest idle action" INFO "$(tr '\n' ' ' <"$OUT/guest-idle.txt")"
  idlelog_start

  # 0: does the detector see a suspend at all, and does loupe come back?
  g 'sudo systemd-run --quiet --on-active=5 --unit=probe-suspend systemctl suspend' >"$OUT/guest-forced-suspend.txt" 2>&1
  s=$(watch_state 60)
  res "detector: forced systemctl suspend" "$(echo "$s" | grep -q suspended && echo OK || echo FAIL)" "$s"
  if is_suspended; then
    wake forced
    keeper_off
    keeper_on
    gview 10 forced
    wait "$VP"
    res "stream from the guest after a forced suspend (10 s)" INFO "$(gframes forced) frames"
  fi

  # A: stock polkit. The unit is in no session, so its lock should be refused,
  # and the guest should idle-sleep with a viewer open.
  keeper_off
  gview 150 stock
  s=$(watch_state 150)
  res "stock polkit: guest with a viewer open" INFO "$s"
  echo "$s" | grep -q suspended && slept=yes
  kill "$VP" 2>/dev/null
  wait "$VP" 2>/dev/null
  if is_suspended; then wake stock; fi
  keeper_on
  res "stock polkit: lock and log" INFO "lock: $(glock); log: $(g "grep 'keep awake' ~/loupe/loupe-run.log | tail -n 3" 2>&1 | tr '\n' ';')"

  # B1: the rule from getting-started.md, added while this loupe runs after its
  # refusal. It should ask again within a minute of the refusal.
  g "sudo tee /etc/polkit-1/rules.d/49-loupe.rules >/dev/null" <<'RULE'
polkit.addRule(function(action, subject) {
  if (action.id == "org.freedesktop.login1.inhibit-block-sleep" &&
      subject.user == "loupe") {
    return polkit.Result.YES;
  }
});
RULE
  gview 80 rule-norestart
  r=$(glock_wait 75)
  res "rule added, loupe not restarted: lock with a viewer" "$(echo "$r" | grep -q '^held' && echo OK || echo FAIL)" "$r"
  kill "$VP" 2>/dev/null
  wait "$VP" 2>/dev/null

  # C: the same loupe under the rule. With a viewer open the guest should stay
  # up; once it closes, it should idle-sleep. Only meaningful if A slept.
  gview 200 rule
  r=$(glock_wait 15)
  res "polkit rule: lock while the viewer streams" INFO "$r"
  keeper_off
  s=$(watch_state 150)
  if [ "$slept" = yes ]; then
    res "polkit rule: guest with a viewer open" "$(echo "$s" | grep -q throughout && echo OK || echo FAIL)" "$s"
  else
    res "polkit rule: guest with a viewer open" INFO "$s; not a result: the stock control did not sleep"
  fi
  wait "$VP"
  res "stream from the guest under the rule (200 s)" INFO "$(gframes rule) frames"
  s=$(watch_state 180)
  res "polkit rule: guest after the viewer closes" "$(echo "$s" | grep -q suspended && echo OK || echo FAIL)" "$s"
  if is_suspended; then
    wake rule
    keeper_on
    gview 15 resume
    r=$(glock_wait 10)
    res "polkit rule: lock with a viewer after resume" "$(echo "$r" | grep -q '^held' && echo OK || echo FAIL)" "$r"
    wait "$VP"
    res "stream from the guest after resume (15 s)" INFO "$(gframes resume) frames"
  fi
  keeper_on
  g "grep 'keep awake' ~/loupe/loupe-run.log" >"$OUT/guest-keepawake.txt" 2>&1
  g 'sudo journalctl -b --no-pager -o short-iso -u systemd-logind' >"$OUT/guest-logind.txt" 2>&1
  g 'sudo journalctl -k -b --no-pager -o short-iso' >"$OUT/guest-kernel.txt" 2>&1
  g 'sudo journalctl -b --no-pager -o cat -u probe-idlelog' >"$OUT/guest-idlelog.txt" 2>&1
  g 'cat ~/loupe/loupe-run.log' >"$OUT/guest-loupe-run.log" 2>&1
  res "guest wakes" INFO "$WAKES system_wakeup calls"
  res "guest keep-awake lines" INFO "$(tr '\n' ';' <"$OUT/guest-keepawake.txt" | tail -c 600)"
  res "guest logind idle and sleep lines" INFO "$(grep -Ei 'idle|suspend|sleep|inhibit' "$OUT/guest-logind.txt" | tail -n 10 | tr '\n' ';')"
  res "guest kernel suspend lines" INFO "$(grep -cE 'PM: suspend entry' "$OUT/guest-kernel.txt") suspend entries, $(grep -cE 'PM: suspend exit' "$OUT/guest-kernel.txt") exits"
  keeper_off
}

run_vm() {
  vm_boot || return
  vm_install
  gtls_up || return
  vm_reboot
  gtls_up && vm_suspend
  kill "$(cat "$VM/qemu.pid" 2>/dev/null)" 2>/dev/null
}

# ---- run -------------------------------------------------------------------
facts
systemd_user
build
if [ "${PROBE_SET:-all}" = vm ]; then
  run_seat
  run_vm
  cp "$SRC/loupe-run.log" "$OUT/" 2>/dev/null
  rm -f "$VM/base.img" "$VM/disk.qcow2" "$VM/src.tgz" "$VM/key" "$VM"/*.ts.net.key
  cat "$SUM" >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
  echo "done $(el)"
  exit 0
fi
if [ "${PROBE_SET:-all}" = inhibit ]; then
  run_inhibit
  stop_loupe
  run_inhibit_unit
  cp "$SRC/loupe-run.log" "$OUT/" 2>/dev/null
  journalctl --no-pager -o short-iso --user-unit=loupe.service >"$OUT/journal-unit-user.txt" 2>&1
  cat "$SUM" >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
  echo "done $(el)"
  exit 0
fi
if [ "${PROBE_SET:-all}" = vet2 ]; then
  run_vet2
  stop_loupe
  cp ~/.cache/loupe/*.log "$OUT/" 2>/dev/null
  cp "$SRC/loupe-run.log" "$OUT/" 2>/dev/null
  journalctl --no-pager -o short-iso --user-unit=loupe.service >"$OUT/journal-unit-user.txt" 2>&1
  cat "$SUM" >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
  echo "done $(el)"
  exit 0
fi
android_setup

ENVS=("PATH=$SDK/platform-tools:$PATH")
LBASE=(-no-simulators -no-ios-devices -addr "127.0.0.1:$PORT" -emulator-pause "$PAUSE_S" -emulator-shutdown "$SHUT_S")

# A: loupe as a Linux user would start it. With no DISPLAY, loupe's own
# defaults pick the GPU mode and the Qt platform.
LFLAGS=("${LBASE[@]}" -trace "$OUT/trace-1.jsonl")
start_loupe "${ENVS[@]}"
if ! boot defaults; then
  api POST "/api/devices/shutdown?target=$T" "$OUT/shutdown-defaults.json" --max-time 60 >/dev/null
  stop_loupe
  kill_emu
  # B: the same settings, given explicitly.
  ENVS+=("QT_QPA_PLATFORM=offscreen")
  LBASE+=(-gpu swiftshader_indirect)
  LFLAGS=("${LBASE[@]}" -trace "$OUT/trace-2.jsonl")
  start_loupe "${ENVS[@]}"
  boot explicit || { res "giving up" FAIL "no boot"; cp ~/.cache/loupe/*.log "$OUT/" 2>/dev/null; cat "$SUM" >>"${GITHUB_STEP_SUMMARY:-/dev/null}"; exit 0; }
fi

check_claims_ui_input
check_stream
LFLAGS=("${LBASE[@]}" -trace "$OUT/trace-$((RUN + 1)).jsonl")
check_ps_after_restart "${ENVS[@]}"
check_pause_and_stop
check_reset

# adb restart with lsof present, then (fresh process, since a restart is
# allowed once per 10 minutes) with lsof hidden.
check_adb_restart "lsof $(command -v lsof >/dev/null && echo present || echo missing)"
if command -v lsof >/dev/null; then
  LSOF=$(command -v lsof)
  stop_loupe
  sudo mv "$LSOF" "$LSOF.probe-off"
  LFLAGS=("${LBASE[@]}" -trace "$OUT/trace-$((RUN + 1)).jsonl")
  start_loupe "${ENVS[@]}"
  check_port_holders_ss
  check_adb_restart "lsof hidden"
  sudo mv "$LSOF.probe-off" "$LSOF"
fi
api POST "/api/devices/shutdown?target=$T" "$OUT/shutdown-end.json" --max-time 60 >/dev/null
check_default_lookup
check_inhibit_warnings
check_systemd_unit

stop_loupe
cp ~/.cache/loupe/*.log "$OUT/" 2>/dev/null
cp "$SRC/loupe-run.log" "$OUT/" 2>/dev/null
cat "$SUM" >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
echo "done $(el)"
