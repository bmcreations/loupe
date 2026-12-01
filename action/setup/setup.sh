#!/usr/bin/env bash
# The work behind action.yml, in two phases picked by $1:
#
#   resolve  decides the platform, the Android mode and the Xcode, and turns
#            KVM on, so action.yml can key the simcap cache before `up`
#   up       installs loupe, starts it on 127.0.0.1, brings up the device and
#            waits until its accessibility tree has something in it
#
# Inputs come from the environment (action.yml maps them):
#   IN_VERSION         release tag, latest, or source
#   IN_PLATFORM        auto, android or ios
#   IN_ANDROID_MODE    auto, emulator or redroid
#   IN_API_LEVEL       emulator image API level
#   IN_SYSTEM_IMAGE    emulator image tag, or a whole system-images;... package
#   IN_REDROID_IMAGE   Docker image for redroid
#   IN_IOS_DEVICE_TYPE simulator device type name or identifier, or empty
#   IN_IOS_RUNTIME     simulator runtime name, version or identifier, or empty
#   IN_XCODE           auto, keep, newest, a version, or a path to an Xcode app
#   IN_SIMCAP_REF      bmcreations/simcap commit; empty means SIMCAP_REF_DEFAULT
#   IN_SIMCAP_DIR      where the built simcap is cached
#   IN_PORT            port on 127.0.0.1
# `up` also reads RESOLVED_PLATFORM, RESOLVED_ANDROID_MODE and
# RESOLVED_SIMCAP_REF from `resolve`.
#
# Everything it writes goes under $RUNNER_TEMP/loupe: the binary in bin/,
# the server's log in loupe.log, and each answer it acted on.
#
# Never run this with `set -x`: it would print the token.
# Bash 3.2 compatible, for macOS runners.
set -euo pipefail

die() { echo "::error::$*" >&2; exit 2; }
note() { echo "loupe-setup: $*"; }
out() { echo "$1=$2" >>"$GITHUB_OUTPUT"; }
now() { date +%s; }

# The simcap-ref input's default in action.yml. A caller that passes an empty
# value (a matrix entry left out) gets this rather than nothing.
SIMCAP_REF_DEFAULT=38e65193dfdbf0ea9310bdafd782462d38187d22

DIR=${RUNNER_TEMP:?}/loupe
BIN=$DIR/bin/loupe
LOG=$DIR/loupe.log
mkdir -p "$DIR/bin"

# --- resolve ---------------------------------------------------------------

resolve() {
  local platform=${IN_PLATFORM:-auto}
  case "$RUNNER_OS" in
    Linux | macOS) ;;
    *) die "loupe setup runs on Linux and macOS runners, not $RUNNER_OS." ;;
  esac
  if [ "$platform" = auto ]; then
    if [ "$RUNNER_OS" = Linux ]; then platform=android; else platform=ios; fi
  fi
  case "$platform/$RUNNER_OS" in
    android/Linux) resolve_android ;;
    ios/macOS) resolve_ios ;;
    android/macOS)
      die "Android needs a Linux runner. GitHub's macOS runners have no nested virtualization, so no emulator runs at a usable speed there. Run this step in a job on ubuntu-latest (emulator with KVM) or ubuntu-24.04-arm (Redroid)." ;;
    ios/Linux)
      die "iOS simulators need a macOS runner: xcode-27, or macos-26 with a simcap-ref that builds on Xcode 26." ;;
    *) die "platform must be auto, android or ios, not '$platform'." ;;
  esac
  note "platform $platform"
  out platform "$platform"
}

kvm_usable() { [ -r /dev/kvm ] && [ -w /dev/kvm ]; }

enable_kvm() {
  [ -e /dev/kvm ] || return 0
  kvm_usable && return 0
  echo 'KERNEL=="kvm", GROUP="kvm", MODE="0666", OPTIONS+="static_node=kvm"' |
    sudo tee /etc/udev/rules.d/99-loupe-kvm.rules >/dev/null
  sudo udevadm control --reload-rules
  sudo udevadm trigger --name-match=kvm
  local _
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    kvm_usable && return 0
    sleep 0.5
  done
}

resolve_android() {
  local mode=${IN_ANDROID_MODE:-auto} arch
  arch=$(uname -m)
  case "$mode" in
    auto | emulator | redroid) ;;
    *) die "android-mode must be auto, emulator or redroid, not '$mode'." ;;
  esac
  if [ "$mode" != redroid ] && [ "$arch" = x86_64 ]; then
    enable_kvm
  fi
  if [ "$mode" = auto ]; then
    if [ "$arch" = x86_64 ] && kvm_usable; then mode=emulator; else mode=redroid; fi
  fi
  if [ "$mode" = emulator ]; then
    [ "$arch" = x86_64 ] ||
      die "android-mode emulator needs an x86_64 Linux runner with KVM, and this one is $arch. Use android-mode redroid, or auto."
    kvm_usable ||
      die "android-mode emulator needs a usable /dev/kvm, and this runner has none. There is no software emulator: use android-mode redroid, or auto."
  fi
  note "android-mode $mode on $arch"
  out android-mode "$mode"
}

xcode_version() { xcodebuild -version 2>/dev/null | awk 'NR == 1 { print $2 }'; }
xcode_build() { xcodebuild -version 2>/dev/null | awk '/Build version/ { print $3 }'; }

# The newest /Applications/Xcode_<version>.app whose major version is at
# least $1 (default any). A beta's name (Xcode_27.3_beta.app) is not all
# digits and dots, so it is left out.
newest_xcode() {
  local app
  for app in /Applications/Xcode_*.app; do
    [ -d "$app" ] || continue
    app=${app#/Applications/Xcode_}
    printf '%s\n' "${app%.app}"
  done | { grep -E '^[0-9][0-9.]*$' || true; } | sort -V |
    awk -F. -v min="${1:-0}" '$1 >= min { v = $0 } END { print v }'
}

select_xcode() { # $1 path to an Xcode app
  [ -d "$1/Contents/Developer" ] || die "xcode: $1 is not an Xcode app on this runner."
  sudo xcode-select -s "$1/Contents/Developer"
}

resolve_ios() {
  local want=${IN_XCODE:-auto} ver major newest
  ver=$(xcode_version)
  major=${ver%%.*}
  case "$want" in
    keep) ;;
    auto)
      # Older than 27 and a 27 installed: take it. Otherwise keep what is
      # selected, and the simcap build decides whether it is new enough.
      newest=$(newest_xcode 27)
      if [ "${major:-0}" -lt 27 ] && [ -n "$newest" ]; then
        select_xcode "/Applications/Xcode_$newest.app"
      fi ;;
    newest)
      newest=$(newest_xcode)
      [ -n "$newest" ] || die "xcode newest: no /Applications/Xcode_<version>.app on this runner."
      select_xcode "/Applications/Xcode_$newest.app" ;;
    /*) select_xcode "$want" ;;
    [0-9]*) select_xcode "/Applications/Xcode_$want.app" ;;
    *) die "xcode must be auto, keep, newest, a version such as 27.2, or a path to an Xcode app, not '$want'." ;;
  esac
  ver=$(xcode_version)
  [ -n "$ver" ] || die "xcodebuild -version failed; no Xcode is selected ($(xcode-select -p 2>&1))."
  note "Xcode $ver ($(xcode_build)) at $(xcode-select -p)"
  out xcode-version "$ver"
  out xcode-build "$(xcode_build)"
  out simcap-ref "${IN_SIMCAP_REF:-$SIMCAP_REF_DEFAULT}"
}

# --- up ----------------------------------------------------------------------

TOKEN=
TARGET=
FLAGS=()

# api METHOD PATH OUTFILE [curl args...]: prints the HTTP status, 000 when
# the request never got an answer. The token goes in on stdin, not argv.
api() {
  local method=$1 path=$2 file=$3
  shift 3
  printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" |
    curl -sS -K - -X "$method" -o "$file" -w '%{http_code}' "$@" \
      "http://127.0.0.1:$IN_PORT$path" 2>>"$DIR/curl.err" || true
}

diagnose() {
  echo "::group::loupe setup diagnostics"
  echo "--- loupe.log (last 80 lines)"
  tail -n 80 "$LOG" 2>/dev/null || echo "(no log)"
  local f
  for f in "$DIR"/boot.json "$DIR"/ui.json "$DIR"/curl.err; do
    [ -s "$f" ] || continue
    echo "--- $(basename "$f")"
    head -c 3000 "$f"
    echo
  done
  if [ -n "$TOKEN" ] && curl -fsS -o /dev/null "http://127.0.0.1:$IN_PORT/healthz" 2>/dev/null; then
    echo "--- GET /api/targets"
    api GET /api/targets "$DIR/targets.json" --max-time 20 >/dev/null
    head -c 3000 "$DIR/targets.json"
    echo
  fi
  for f in "$HOME"/.cache/loupe/*.log "$HOME"/Library/Caches/loupe/*.log; do
    [ -f "$f" ] || continue
    echo "--- $f (last 40 lines)"
    tail -n 40 "$f"
  done
  if docker inspect loupe-redroid >/dev/null 2>&1; then
    echo "--- docker logs loupe-redroid (last 40 lines)"
    docker logs --tail 40 loupe-redroid 2>&1
  fi
  echo "::endgroup::"
}

install_loupe() {
  local v=${IN_VERSION:-latest}
  if [ "$v" = source ]; then
    local root
    root=$(cd "$GITHUB_ACTION_PATH/../.." && pwd)
    [ -f "$root/go.mod" ] || die "version source builds the loupe checkout around this action, and $root has no go.mod."
    note "building loupe from $root"
    (cd "$root" && CGO_ENABLED=0 go build -trimpath \
      -ldflags "-X main.version=source-$(git rev-parse --short HEAD 2>/dev/null || echo unknown)" \
      -o "$BIN" ./cmd/loupe) || die "go build failed in $root."
  else
    local os arch asset base tmp want have
    case "$RUNNER_OS" in Linux) os=linux ;; macOS) os=darwin ;; esac
    case "$(uname -m)" in
      x86_64 | amd64) arch=amd64 ;;
      arm64 | aarch64) arch=arm64 ;;
      *) die "no loupe release for $(uname -m)." ;;
    esac
    asset=loupe_${os}_${arch}.tar.gz
    if [ "$v" = latest ]; then
      base=https://github.com/bmcreations/loupe/releases/latest/download
    else
      base=https://github.com/bmcreations/loupe/releases/download/$v
    fi
    tmp=$DIR/release
    rm -rf "$tmp"
    mkdir -p "$tmp/x"
    curl -fsSL --retry 3 -o "$tmp/$asset" "$base/$asset" ||
      die "could not download $asset for loupe $v from $base."
    curl -fsSL --retry 3 -o "$tmp/checksums.txt" "$base/checksums.txt" ||
      die "could not download checksums.txt for loupe $v."
    want=$(awk -v a="$asset" '$2 == a { print $1 }' "$tmp/checksums.txt")
    if command -v sha256sum >/dev/null; then
      have=$(sha256sum "$tmp/$asset" | awk '{ print $1 }')
    else
      have=$(shasum -a 256 "$tmp/$asset" | awk '{ print $1 }')
    fi
    [ -n "$want" ] && [ "$want" = "$have" ] ||
      die "$asset does not match checksums.txt (want ${want:-none}, got $have)."
    tar -xzf "$tmp/$asset" -C "$tmp/x"
    [ -f "$tmp/x/loupe" ] || die "$asset has no loupe binary at its root."
    cp "$tmp/x/loupe" "$BIN"
    chmod +x "$BIN"
  fi
  echo "$DIR/bin" >>"$GITHUB_PATH"
  note "loupe $("$BIN" version 2>&1 | head -n 1) at $BIN"
}

# Fails listing every flag in FLAGS that this loupe does not have, so an old
# version: says what it lacks instead of exiting on the first unknown flag.
check_flags() {
  local help f missing=""
  help=$("$BIN" -h 2>&1 || true)
  for f in "${FLAGS[@]}"; do
    case "$f" in
      -*) printf '%s\n' "$help" | grep -qE -- "^ +$f( |\$)" || missing="$missing $f" ;;
    esac
  done
  [ -z "$missing" ] ||
    die "loupe ${IN_VERSION:-latest} lacks flags this action passes:$missing. Use a newer version: input."
}

# start_loupe [NAME=value...]: the assignments go only into loupe's own
# environment. nohup and disown let the server outlive this step; the runner
# stops it when the job ends.
start_loupe() {
  check_flags
  TOKEN=$(openssl rand -hex 24)
  echo "::add-mask::$TOKEN"
  : >"$LOG"
  (
    export LOUPE_TOKEN="$TOKEN" LOUPE_FEEDBACK=0
    local kv
    for kv in "$@"; do export "${kv?}"; done
    exec nohup "$BIN" ${FLAGS[@]+"${FLAGS[@]}"} </dev/null >>"$LOG" 2>&1
  ) &
  local pid=$! t0
  disown "$pid" 2>/dev/null || true
  echo "$pid" >"$DIR/loupe.pid"
  t0=$(now)
  until curl -fsS -o /dev/null --max-time 2 "http://127.0.0.1:$IN_PORT/healthz" 2>/dev/null; do
    if ! kill -0 "$pid" 2>/dev/null; then
      diagnose
      die "loupe exited before it answered /healthz; its log is above."
    fi
    if [ $(($(now) - t0)) -ge 60 ]; then
      diagnose
      die "loupe did not answer /healthz within 60 s."
    fi
    sleep 1
  done
  note "loupe up on 127.0.0.1:$IN_PORT (pid $pid) after $(($(now) - t0)) s"
}

# boot ID WAIT MAX_SECONDS: POST /api/devices/boot and take the target id
# from the answer.
boot() {
  local code
  note "booting $1 through loupe"
  code=$(api POST "/api/devices/boot?target=$1&wait=$2" "$DIR/boot.json" --max-time "$3")
  if [ "$code" != 200 ]; then
    diagnose
    die "loupe could not boot $1 (HTTP $code); the answer and log tails are above."
  fi
  TARGET=$(jq -r '.id // empty' "$DIR/boot.json" 2>/dev/null || true)
  TARGET=${TARGET:-$1}
}

# Polls /api/ui until a node has a text, desc or id. The first read after a
# boot can be a 502 or an empty root.
wait_ui() {
  local t0 code n=0
  t0=$(now)
  while :; do
    code=$(api GET "/api/ui?target=$TARGET" "$DIR/ui.json" --max-time 60)
    if [ "$code" = 200 ]; then
      n=$(jq '[.. | objects | select(has("center"))
        | select((.text // "") != "" or (.desc // "") != "" or (.id // "") != "")] | length' \
        "$DIR/ui.json" 2>/dev/null || echo 0)
      [ "${n:-0}" -gt 0 ] && break
    fi
    if [ $(($(now) - t0)) -ge 300 ]; then
      diagnose
      die "$TARGET booted, but /api/ui gave no named node within 300 s (last HTTP $code)."
    fi
    sleep 2
  done
  note "UI tree of $TARGET ready after $(($(now) - t0)) s ($n named nodes)"
}

# Checks /api/targets lists exactly $TARGET.
check_listed() {
  local t0 code
  t0=$(now)
  while :; do
    code=$(api GET /api/targets "$DIR/targets.json" --max-time 20)
    if [ "$code" = 200 ] && jq -e --arg t "$TARGET" '[.. | objects | select(.id? == $t)] | length > 0' \
      "$DIR/targets.json" >/dev/null 2>&1; then
      return 0
    fi
    if [ $(($(now) - t0)) -ge 60 ]; then
      diagnose
      die "/api/targets does not list $TARGET (HTTP $code)."
    fi
    sleep 2
  done
}

sdk_root() {
  local sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}
  [ -n "$sdk" ] && [ -d "$sdk" ] || return 1
  echo "$sdk"
}

up_emulator() {
  local sdk sdkm avdm img t0 boot_s
  sdk=$(sdk_root) || die "android-mode emulator needs the Android SDK, and ANDROID_HOME is unset or missing."
  sdkm=$sdk/cmdline-tools/latest/bin/sdkmanager
  avdm=$sdk/cmdline-tools/latest/bin/avdmanager
  [ -x "$sdkm" ] || die "no sdkmanager at $sdkm."
  case "$IN_SYSTEM_IMAGE" in
    system-images\;*) img=$IN_SYSTEM_IMAGE ;;
    *) img="system-images;android-$IN_API_LEVEL;$IN_SYSTEM_IMAGE;x86_64" ;;
  esac
  note "installing emulator, platform-tools and $img"
  yes 2>/dev/null | "$sdkm" --licenses >/dev/null 2>&1 || true
  "$sdkm" --install emulator platform-tools "$img" 2>&1 | tr '\r' '\n' | grep -v '%' >"$DIR/sdkmanager.log" ||
    true
  [ -d "$sdk/system-images/$(echo "$img" | cut -d';' -f2-4 | tr ';' '/')" ] || {
    tail -n 20 "$DIR/sdkmanager.log"
    die "sdkmanager did not install $img."
  }
  # The emulator needs libpulse even with -no-audio.
  sudo apt-get install -y -qq libpulse0 >/dev/null 2>&1 || note "apt could not install libpulse0; carrying on"

  export ANDROID_AVD_HOME=$HOME/.android/avd
  mkdir -p "$ANDROID_AVD_HOME"
  echo no | "$avdm" create avd -n loupe-ci -k "$img" -d pixel_6 --force \
    -p "$ANDROID_AVD_HOME/loupe-ci.avd" >"$DIR/avdmanager.log" 2>&1 || {
    tail -n 20 "$DIR/avdmanager.log"
    die "avdmanager could not create the loupe-ci AVD from $img."
  }

  FLAGS=(-addr "127.0.0.1:$IN_PORT" -adb "$sdk/platform-tools/adb"
    -emulator-pause 0 -emulator-shutdown 0 -gpu swiftshader_indirect)
  # QT_QPA_PLATFORM=offscreen lets the emulator's hidden Qt window start with
  # no display; it is set on loupe's process only, which passes it on.
  start_loupe QT_QPA_PLATFORM=offscreen "ANDROID_AVD_HOME=$ANDROID_AVD_HOME" \
    "ANDROID_HOME=$sdk" "ANDROID_SDK_ROOT=$sdk" "PATH=$sdk/emulator:$sdk/platform-tools:$PATH"
  t0=$(now)
  boot avd:loupe-ci 10m 660
  boot_s=$(($(now) - t0))
  note "loupe booted $TARGET in $boot_s s"
  wait_ui
  BOOT_SECONDS=$(($(now) - t0))
}

# The adb that runs `adb connect` must be the one loupe runs, or the two
# restart each other's server and drop the connection.
find_adb() {
  local sdk
  if sdk=$(sdk_root) && "$sdk/platform-tools/adb" version >/dev/null 2>&1; then
    echo "$sdk/platform-tools/adb"
    return
  fi
  if command -v adb >/dev/null && adb version >/dev/null 2>&1; then
    command -v adb
    return
  fi
  # Google ships no platform-tools for Linux arm64; Ubuntu's adb runs there.
  sudo apt-get install -y -qq adb >/dev/null 2>&1 || true
  if ! /usr/bin/adb version >/dev/null 2>&1; then
    die "no working adb, and apt could not install one."
  fi
  echo /usr/bin/adb
}

up_redroid() {
  local adb serial=127.0.0.1:15555 t0 booted=
  command -v docker >/dev/null || die "android-mode redroid needs Docker on the runner."
  adb=$(find_adb)
  note "adb $adb"
  sudo modprobe binder_linux devices="binder,hwbinder,vndbinder" 2>"$DIR/modprobe.err" ||
    die "Redroid needs the binder_linux kernel module, and modprobe failed: $(head -c 300 "$DIR/modprobe.err")"
  t0=$(now)
  note "starting $IN_REDROID_IMAGE"
  docker run -d --privileged --name loupe-redroid -p 127.0.0.1:15555:5555 \
    "$IN_REDROID_IMAGE" >"$DIR/docker-run.txt" 2>&1 || {
    cat "$DIR/docker-run.txt"
    die "docker run $IN_REDROID_IMAGE failed."
  }
  while [ $(($(now) - t0)) -lt 300 ]; do
    "$adb" connect "$serial" >/dev/null 2>&1 || true
    if [ "$("$adb" -s "$serial" shell getprop sys.boot_completed 2>/dev/null | tr -d '\r')" = 1 ]; then
      booted=1
      break
    fi
    sleep 3
  done
  [ -n "$booted" ] || {
    diagnose
    die "Redroid did not finish booting within 300 s."
  }
  note "Redroid booted in $(($(now) - t0)) s"

  FLAGS=(-addr "127.0.0.1:$IN_PORT" -adb "$adb" -emulator-pause 0 -emulator-shutdown 0)
  start_loupe
  TARGET=$serial
  check_listed
  wait_ui
  BOOT_SECONDS=$(($(now) - t0))
}

build_simcap() {
  local src=$DIR/simcap-src
  note "building simcap at $RESOLVED_SIMCAP_REF"
  rm -rf "$src"
  git init -q "$src"
  git -C "$src" remote add origin https://github.com/bmcreations/simcap.git
  git -C "$src" fetch -q --depth 1 origin "$RESOLVED_SIMCAP_REF" || die "could not fetch simcap at $RESOLVED_SIMCAP_REF."
  git -C "$src" checkout -q FETCH_HEAD
  local ver
  ver=$(xcode_version)
  make -C "$src" simcap >"$DIR/simcap-build.log" 2>&1 || {
    tail -n 40 "$DIR/simcap-build.log"
    if [ "${ver%%.*}" -lt 27 ] 2>/dev/null; then
      die "simcap did not build at $RESOLVED_SIMCAP_REF with Xcode $ver. This simcap-ref needs Xcode 27: use a simcap-ref with Xcode 26 support (simcap#19) or an Xcode 27 runner (xcode-27)."
    fi
    die "simcap did not build at $RESOLVED_SIMCAP_REF with Xcode $ver; the build log's tail is above."
  }
  note "simcap built with Xcode $ver"
  mkdir -p "$IN_SIMCAP_DIR"
  cp "$src/.build/simcap" "$IN_SIMCAP_DIR/simcap"
}

up_ios() {
  local simcap=$IN_SIMCAP_DIR/simcap rt dt rtname dtname udid t0 boot_s
  if [ -x "$simcap" ]; then
    note "simcap from cache at $simcap"
  else
    build_simcap
  fi

  xcrun simctl list runtimes -j >"$DIR/runtimes.json"
  # A device-specific runtime (iOS-27-2-iPhone19-4) lists no device types, so
  # one with types wins a tie on version.
  if [ -n "$IN_IOS_RUNTIME" ]; then
    jq --arg w "$IN_IOS_RUNTIME" '[.runtimes[] | select(.platform == "iOS" and .isAvailable)
      | select(.identifier == $w or .name == $w or .version == $w)]
      | sort_by((.supportedDeviceTypes // []) | length > 0) | last' \
      "$DIR/runtimes.json" >"$DIR/runtime.json"
  else
    jq '[.runtimes[] | select(.platform == "iOS" and .isAvailable)
      | select([.supportedDeviceTypes[]? | select(.name | test("^iPhone [0-9]+$"))] | length > 0)]
      | sort_by(.version | split(".") | map(tonumber)) | last' \
      "$DIR/runtimes.json" >"$DIR/runtime.json"
  fi
  rt=$(jq -r '.identifier // empty' "$DIR/runtime.json")
  [ -n "$rt" ] || die "no available iOS simulator runtime matches '${IN_IOS_RUNTIME:-newest with a numbered iPhone}'. Installed: $(jq -r '[.runtimes[] | select(.platform == "iOS") | .name] | join(", ")' "$DIR/runtimes.json")."
  rtname=$(jq -r '.name' "$DIR/runtime.json")
  if [ -n "$IN_IOS_DEVICE_TYPE" ]; then
    dt=$(jq -r --arg w "$IN_IOS_DEVICE_TYPE" '[.supportedDeviceTypes[]? | select(.identifier == $w or .name == $w)]
      | first | .identifier // empty' "$DIR/runtime.json")
  else
    dt=$(jq -r '[.supportedDeviceTypes[]? | select(.name | test("^iPhone [0-9]+$"))]
      | sort_by(.name | ltrimstr("iPhone ") | tonumber) | last | .identifier // empty' "$DIR/runtime.json")
  fi
  [ -n "$dt" ] || die "$rtname supports no device type '${IN_IOS_DEVICE_TYPE:-iPhone <n>}'."
  dtname=$(jq -r --arg d "$dt" '.supportedDeviceTypes[] | select(.identifier == $d) | .name' "$DIR/runtime.json")

  # A simulator the runner image already created boots far faster than a new
  # one. Prefer one that is up, then one that is shut down.
  xcrun simctl list devices -j >"$DIR/devices.json"
  udid=$(jq -r --arg r "$rt" --arg d "$dt" '[.devices[$r][]? | select(.deviceTypeIdentifier == $d and .isAvailable != false)]
    | (map(select(.state == "Booted")) + map(select(.state == "Shutdown"))) | first | .udid // empty' "$DIR/devices.json")
  if [ -n "$udid" ]; then
    note "using the runner's $dtname on $rtname ($udid)"
  else
    udid=$(xcrun simctl create loupe-ci "$dt" "$rt" 2>"$DIR/simctl-create.err" | tr -d '[:space:]') || true
    [[ "$udid" =~ ^[0-9A-F-]{36}$ ]] || die "simctl create $dtname on $rtname failed: $(tail -n 1 "$DIR/simctl-create.err")"
    note "created $dtname on $rtname ($udid)"
  fi

  FLAGS=(-addr "127.0.0.1:$IN_PORT" -simcap "$simcap" -simulator-slim -no-ios-devices
    -emulator-pause 0 -emulator-shutdown 0)
  start_loupe
  t0=$(now)
  boot "sim:$udid" 14m 900
  boot_s=$(($(now) - t0))
  note "loupe booted $TARGET in $boot_s s"
  wait_ui
  BOOT_SECONDS=$(($(now) - t0))
}

up() {
  : "${RESOLVED_PLATFORM:?resolve did not run}"
  command -v jq >/dev/null || die "jq is required."
  BOOT_SECONDS=
  install_loupe
  case "$RESOLVED_PLATFORM" in
    android)
      case "${RESOLVED_ANDROID_MODE:?}" in
        emulator) up_emulator ;;
        redroid) up_redroid ;;
      esac ;;
    ios) up_ios ;;
  esac
  check_listed
  note "ready: target $TARGET, $BOOT_SECONDS s from boot to a named UI node"
  out server "http://127.0.0.1:$IN_PORT"
  out token "$TOKEN"
  out target "$TARGET"
  out boot-seconds "$BOOT_SECONDS"
  out log "$LOG"
  {
    echo "### loupe setup"
    echo
    echo "| | |"
    echo "|---|---|"
    echo "| server | \`http://127.0.0.1:$IN_PORT\` |"
    echo "| target | \`$TARGET\` |"
    echo "| boot to UI | $BOOT_SECONDS s |"
    echo "| loupe | $("$BIN" version 2>&1 | head -n 1) |"
  } >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
}

case "${1:-}" in
  resolve) resolve ;;
  up) up ;;
  *) die "usage: setup.sh resolve|up" ;;
esac
