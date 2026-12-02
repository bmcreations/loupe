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
  (cd "$SRC" && go build -o "$LOUPE" ./cmd/loupe && go build -o "$OUT/bin/wsprobe" ./cmd/wsprobe) >"$OUT/build.txt" 2>&1 ||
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
  until curl -fsS -o /dev/null --max-time 2 "$URL/healthz" 2>/dev/null; do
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

boot() { # NAME
  local code t=$(now) p
  code=$(api POST "/api/devices/boot?target=$T&wait=420" "$OUT/boot-$1.json" --max-time 450)
  if [ "$code" = 200 ]; then
    res "boot ($1)" OK "$(($(now) - t)) s"
    p=$(pgrep -f "qemu-system.*$AVD" | head -1)
    ps -ww -o pid=,args= -p "$(emu_pids | tr ' ' ',' | sed 's/,$//')" >"$OUT/emulator-args-$1.txt" 2>&1
    res "emulator command line ($1)" INFO "$(ps -o args= -p "${p:-0}" 2>&1 | grep -o -E -- '-gpu [^ ]+|-no-window|-no-audio' | tr '\n' ' '); env: $(tr '\0' '\n' <"/proc/${p:-0}/environ" 2>/dev/null | grep -E '^(QT_QPA_PLATFORM|DISPLAY|WAYLAND_DISPLAY)=' | tr '\n' ' ')"
    return 0
  fi
  res "boot ($1)" FAIL "HTTP $code in $(($(now) - t)) s: $(head -c 300 "$OUT/boot-$1.json"); emulator log: $(tail -n 5 ~/.cache/loupe/emulator-$AVD.log 2>/dev/null)"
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

# ---- run -------------------------------------------------------------------
facts
systemd_user
build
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
