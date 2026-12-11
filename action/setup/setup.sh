#!/usr/bin/env bash
# The work behind action.yml, in two phases picked by $1:
#
#   resolve  decides the platform and the Xcode, and turns KVM on, so
#            action.yml can key the simcap cache before `up`
#   up       installs loupe, starts it on 127.0.0.1, brings up the device and
#            waits until its accessibility tree has something in it
#
# Inputs come from the environment (action.yml maps them):
#   IN_VERSION         release tag, latest, or source
#   IN_PLATFORM        auto, android or ios
#   IN_ANDROID_PROFILE android CLI device profile (medium_phone, ...)
#   IN_IOS_DEVICE_TYPE simulator device type name or identifier, or empty
#   IN_IOS_RUNTIME     simulator runtime name, version or identifier, or empty
#   IN_XCODE           auto, keep, newest, a version, or a path to an Xcode app
#   IN_SIMCAP_REF      bmcreations/simcap commit; empty means SIMCAP_REF_DEFAULT
#   IN_SIMCAP_DIR      where the built simcap is cached
#   IN_PORT            port on 127.0.0.1 (or all interfaces with live: tailscale)
#   IN_LIVE            none, tailscale, or cloudflare
#   IN_TAILSCALE_AUTHKEY optional reusable ephemeral Tailscale auth key
#   IN_TAILSCALE_HOSTNAME optional Tailscale hostname override
#   IN_WAIT            true (default) to wait for boot+UI, false for async boot
#   IN_CLOUDFLARE_TOKEN optional Named Cloudflare Tunnel token (avoids 429s)
#   IN_CLOUDFLARE_URL  public https:// origin for the Named Cloudflare Tunnel
#   IN_TOKEN           optional fixed access token (empty generates one per job)
#   IN_PRINT_TOKEN_LINK true to include ?token= in job summary (private repos only)
#   IN_REPO_PRIVATE    github.event.repository.private (true/false)
# `up` also reads RESOLVED_PLATFORM and RESOLVED_SIMCAP_REF from `resolve`.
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
SIMCAP_REF_DEFAULT=d6f26afe3609e71001f8461efefa0ccce8e317a1

# Google's android CLI for linux_x86_64, pinned with its sha256 from Homebrew's
# android-cli cask. There is no linux_arm64 checksum, and no emulator without
# KVM anyway.
ANDROID_CLI_VERSION=1.1.16919734
ANDROID_CLI_SHA256=2aabb936c5e67d580ba164a9ee6c01e5142db55e2cd567b5c57a25d92b1b84cf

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
      die "Android needs an x86_64 Linux runner with KVM. GitHub's macOS runners have no nested virtualization, so no emulator runs at a usable speed there. Run this step in a job on ubuntu-latest." ;;
    ios/Linux)
      die "iOS simulators need a macOS runner: macos-26 (Xcode 26) or xcode-27." ;;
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
  local arch
  arch=$(uname -m)
  [ "$arch" = x86_64 ] ||
    die "Android needs an x86_64 Linux runner with KVM, and this one is $arch. Use ubuntu-latest."
  enable_kvm
  kvm_usable ||
    die "Android needs a usable /dev/kvm, and this runner has none. There is no software emulator. Use ubuntu-latest."
  note "emulator with KVM on $arch"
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
  local want=${IN_XCODE:-auto} ver newest
  ver=$(xcode_version)
  case "$want" in
    keep) ;;
    auto)
      # The newest installed Xcode 27, even when an older 27 is selected.
      # Without one, keep what is selected; simcap builds on Xcode 26 too.
      newest=$(newest_xcode 27)
      if [ -n "$newest" ] && [ "$newest" != "$ver" ]; then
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
SDK=
ANDROID_CLI=
TARGET=
SIM_UDID=
SERVER_URL=
VIEWER_BASE=
VIEWER_URL=
LISTEN_ADDR=
TLS_CERT=
TLS_KEY=
CURL_RESOLVE=()
FLAGS=()

# api METHOD PATH OUTFILE [curl args...]: prints the HTTP status, 000 when
# the request never got an answer. The token goes in on stdin, not argv.
api() {
  local method=$1 path=$2 file=$3
  shift 3
  printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" |
    curl -sS -K - -X "$method" -o "$file" -w '%{http_code}' \
      ${CURL_RESOLVE[@]+"${CURL_RESOLVE[@]}"} "$@" \
      "$SERVER_URL$path" 2>>"$DIR/curl.err" || true
}

diagnose() {
  echo "::group::loupe setup diagnostics"
  echo "--- loupe.log (last 80 lines)"
  tail -n 80 "$LOG" 2>/dev/null || echo "(no log)"
  local f
  for f in "$DIR"/boot.json "$DIR"/ui.json "$DIR"/curl.err "$DIR"/cloudflared.log; do
    [ -s "$f" ] || continue
    echo "--- $(basename "$f")"
    head -c 3000 "$f"
    echo
  done
  if [ -n "$TOKEN" ] && [ -n "$SERVER_URL" ] &&
    curl -fsS -o /dev/null ${CURL_RESOLVE[@]+"${CURL_RESOLVE[@]}"} "$SERVER_URL/healthz" 2>/dev/null; then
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

# join_tailscale installs prebuilt Tailscale (Homebrew bottle on macOS in ~8 s
# rather than compiling from source) and joins the tailnet using a 0600 file
# containing IN_TAILSCALE_AUTHKEY. Skipped if Tailscale is already connected.
join_tailscale() {
  echo "::add-mask::$IN_TAILSCALE_AUTHKEY"
  local ts_bin tsd_bin sock keyfile hname
  if command -v tailscale >/dev/null 2>&1; then
    local state fqdn
    state=$(tailscale status --json 2>/dev/null | jq -r '.BackendState // empty' || true)
    fqdn=$(tailscale status --json 2>/dev/null | jq -r '.Self.DNSName // empty' | sed 's/\.$//' || true)
    if [ "$state" = "Running" ] && [ -n "$fqdn" ]; then
      note "Tailscale already connected as $fqdn"
      return 0
    fi
  fi

  note "joining Tailscale with prebuilt binary"
  if [ "$RUNNER_OS" = "macOS" ]; then
    if ! command -v tailscale >/dev/null 2>&1; then
      HOMEBREW_NO_AUTO_UPDATE=1 HOMEBREW_NO_INSTALL_CLEANUP=1 brew install tailscale >"$DIR/ts-install.log" 2>&1 || {
        tail -n 20 "$DIR/ts-install.log"
        die "brew install tailscale failed."
      }
    fi
    ts_bin=$(command -v tailscale || echo /opt/homebrew/bin/tailscale)
    tsd_bin=$(command -v tailscaled || echo /opt/homebrew/bin/tailscaled)
    sock=/var/run/tailscaled.socket
    sudo mkdir -p /var/run/tailscale "$DIR/tailscale-state"
    (sudo nohup "$tsd_bin" --tun=utun --statedir="$DIR/tailscale-state" --socket="$sock" </dev/null) >"$DIR/tailscaled.log" 2>&1 &
  else
    if ! command -v tailscale >/dev/null 2>&1; then
      curl -fsSL https://tailscale.com/install.sh | sh >"$DIR/ts-install.log" 2>&1 || {
        tail -n 20 "$DIR/ts-install.log"
        die "tailscale install script failed."
      }
    fi
    ts_bin=$(command -v tailscale)
    tsd_bin=$(command -v tailscaled)
    sock=/var/run/tailscale/tailscaled.sock
    sudo mkdir -p /var/run/tailscale "$DIR/tailscale-state"
    (sudo nohup "$tsd_bin" --statedir="$DIR/tailscale-state" --socket="$sock" </dev/null) >"$DIR/tailscaled.log" 2>&1 &
  fi

  local _
  for _ in $(seq 1 30); do
    [ -S "$sock" ] && break
    sleep 0.5
  done
  [ -S "$sock" ] || {
    tail -n 20 "$DIR/tailscaled.log" 2>/dev/null || true
    die "tailscaled socket $sock did not appear within 15 s."
  }

  hname=${IN_TAILSCALE_HOSTNAME:-loupe-ci-${GITHUB_RUN_ID:-$$}}
  keyfile=$DIR/ts-authkey
  (umask 077; printf '%s' "$IN_TAILSCALE_AUTHKEY" >"$keyfile")
  if ! (sudo "$ts_bin" up --auth-key="file:$keyfile" --hostname="$hname" --accept-dns=false) >"$DIR/ts-up.log" 2>&1; then
    rm -f "$keyfile"
    tail -n 20 "$DIR/ts-up.log"
    die "tailscale up failed (ensure your auth key is Reusable + Ephemeral)."
  fi
  rm -f "$keyfile"
  note "Tailscale connected as $hname"
}

# prepare_live configures LISTEN_ADDR, SERVER_URL, TLS_CERT/TLS_KEY (for
# tailscale), and validates the print-token-link guardrail before loupe starts.
prepare_live() {
  local mode=${IN_LIVE:-none}
  case "$mode" in
    none | tailscale | cloudflare) ;;
    *) die "live must be none, tailscale, or cloudflare, not '$mode'." ;;
  esac
  case "${IN_WAIT:-true}" in
    true | false) ;;
    *) die "wait must be true or false, not '${IN_WAIT:-}'." ;;
  esac

  if [ "${IN_PRINT_TOKEN_LINK:-false}" = "true" ]; then
    if [ "${IN_REPO_PRIVATE:-false}" != "true" ]; then
      die "print-token-link: true is refused on public repositories (it would expose a token that drives the runner's device to anyone viewing the run). Set token: \${{ secrets.LOUPE_CI_TOKEN }} instead."
    fi
    if [ "$mode" = "none" ]; then
      die "print-token-link: true requires live: tailscale or live: cloudflare."
    fi
  fi

  if [ "$mode" = "cloudflare" ] && [ -n "${IN_CLOUDFLARE_TOKEN:-}" ]; then
    echo "::add-mask::$IN_CLOUDFLARE_TOKEN"
    [ -n "${IN_CLOUDFLARE_URL:-}" ] ||
      die "cloudflare-url is required when cloudflare-token is set (e.g. https://ci-loupe.example.com)."
    case "$IN_CLOUDFLARE_URL" in
      https://*) ;;
      *) die "cloudflare-url must start with https://, not '$IN_CLOUDFLARE_URL'." ;;
    esac
  fi

  LISTEN_ADDR="127.0.0.1:$IN_PORT"
  SERVER_URL="http://127.0.0.1:$IN_PORT"

  if [ "$mode" = "tailscale" ]; then
    if [ -n "${IN_TAILSCALE_AUTHKEY:-}" ]; then
      join_tailscale
    fi
    command -v tailscale >/dev/null ||
      die "live: tailscale requires Tailscale on the runner. Pass tailscale-authkey (fast ~10 s prebuilt install) or add tailscale/github-action@v4 before this step."
    local fqdn
    fqdn=$(tailscale status --json 2>"$DIR/ts-status.err" | jq -r '.Self.DNSName // empty' | sed 's/\.$//') || true
    [ -n "$fqdn" ] ||
      die "tailscale status returned no MagicDNS name. Enable MagicDNS and HTTPS certificates in your Tailscale admin console, and verify Tailscale connected."
    TLS_CERT="$DIR/tailscale.crt"
    TLS_KEY="$DIR/tailscale.key"
    note "issuing Tailscale TLS certificate for $fqdn"
    if ! tailscale cert --cert-file "$TLS_CERT" --key-file "$TLS_KEY" "$fqdn" >"$DIR/ts-cert.log" 2>&1; then
      (sudo tailscale cert --cert-file "$TLS_CERT" --key-file "$TLS_KEY" "$fqdn") >>"$DIR/ts-cert.log" 2>&1 || {
        tail -n 20 "$DIR/ts-cert.log"
        die "tailscale cert failed for $fqdn. Enable HTTPS certificates in Tailscale admin -> DNS."
      }
      sudo chown "$(id -u):$(id -g)" "$TLS_CERT" "$TLS_KEY"
    fi
    chmod 600 "$TLS_KEY"
    # Map $fqdn -> 127.0.0.1 locally so subsequent steps (loupe CLI, curl, etc.)
    # resolve SERVER_URL over loopback with a matching TLS SNI even when
    # tailscale ran with --accept-dns=false to avoid disturbing runner DNS.
    if ! grep -qF " $fqdn" /etc/hosts 2>/dev/null; then
      printf '127.0.0.1 %s\n' "$fqdn" | sudo tee -a /etc/hosts >/dev/null || true
    fi
    LISTEN_ADDR=":$IN_PORT"
    SERVER_URL="https://$fqdn:$IN_PORT"
    VIEWER_BASE="$SERVER_URL"
    CURL_RESOLVE=(--resolve "$fqdn:$IN_PORT:127.0.0.1")
  fi
}

# publish_live_viewer opens the Cloudflare tunnel (when live: cloudflare) and
# emits the live viewer notice annotation as soon as loupe is listening, before
# any blocking device boot wait.
publish_live_viewer() {
  [ -z "$VIEWER_URL" ] || return 0
  if [ "${IN_LIVE:-none}" = "cloudflare" ] && [ -z "$VIEWER_BASE" ]; then
    start_cloudflare_tunnel
  fi
  if [ -n "$VIEWER_BASE" ] && [ -n "$TARGET" ]; then
    VIEWER_URL="$VIEWER_BASE/?target=$TARGET"
    note "live viewer: $VIEWER_URL"
    # Emit a notice annotation so the live viewer URL is visible at the top of
    # the run page immediately while the job is still running (job summaries
    # only render once a job finishes). Never include the token in annotations.
    echo "::notice title=loupe live viewer::$VIEWER_URL"
  fi
}

install_cloudflared() {
  if command -v cloudflared >/dev/null 2>&1; then
    CLOUDFLARED=$(command -v cloudflared)
    return 0
  fi
  local bin=$DIR/bin/cloudflared url tmp
  case "$RUNNER_OS/$(uname -m)" in
    macOS/arm64) url="https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-arm64.tgz" ;;
    macOS/x86_64) url="https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-darwin-amd64.tgz" ;;
    Linux/x86_64) url="https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-amd64" ;;
    Linux/aarch64 | Linux/arm64) url="https://github.com/cloudflare/cloudflared/releases/latest/download/cloudflared-linux-arm64" ;;
    *) die "no cloudflared binary for $RUNNER_OS/$(uname -m)." ;;
  esac
  note "downloading cloudflared"
  if [[ "$url" == *.tgz ]]; then
    tmp=$DIR/cloudflared-dl
    rm -rf "$tmp"
    mkdir -p "$tmp"
    curl -fsSL --retry 3 -o "$tmp/cf.tgz" "$url" || die "could not download cloudflared from $url."
    tar -xzf "$tmp/cf.tgz" -C "$tmp"
    [ -f "$tmp/cloudflared" ] || die "cloudflared archive contained no cloudflared binary."
    cp "$tmp/cloudflared" "$bin"
  else
    curl -fsSL --retry 3 -o "$bin" "$url" || die "could not download cloudflared from $url."
  fi
  chmod +x "$bin"
  CLOUDFLARED=$bin
}

start_cloudflare_tunnel() {
  local log=$DIR/cloudflared.log pid="" t0 url="" host="" ip="" attempt
  CLOUDFLARED=
  install_cloudflared

  if [ -n "${IN_CLOUDFLARE_TOKEN:-}" ]; then
    url="${IN_CLOUDFLARE_URL%/}"
    : >"$log"
    note "starting Named Cloudflare Tunnel for $url -> http://127.0.0.1:$IN_PORT"
    (
      export TUNNEL_TOKEN="$IN_CLOUDFLARE_TOKEN"
      exec nohup "$CLOUDFLARED" tunnel --no-autoupdate run --url "http://127.0.0.1:$IN_PORT" </dev/null >>"$log" 2>&1
    ) &
    pid=$!
    disown "$pid" 2>/dev/null || true
    echo "$pid" >"$DIR/cloudflared.pid"

    t0=$(now)
    until grep -q "Registered tunnel connection" "$log" 2>/dev/null; do
      if ! kill -0 "$pid" 2>/dev/null; then
        diagnose
        die "cloudflared exited before registering the Named Cloudflare Tunnel; its log is above."
      fi
      if [ $(($(now) - t0)) -ge 45 ]; then
        diagnose
        die "Named Cloudflare Tunnel did not register within 45 s; its log is above."
      fi
      sleep 1
    done

    t0=$(now)
    until curl -fsS -o /dev/null --max-time 5 "$url/healthz" 2>/dev/null; do
      if [ $(($(now) - t0)) -ge 30 ]; then
        note "warning: $url/healthz did not answer 200 within 30 s (check tunnel public hostname points to http://127.0.0.1:$IN_PORT); continuing"
        break
      fi
      sleep 1
    done
    VIEWER_BASE="$url"
    note "Named Cloudflare Tunnel live at $VIEWER_BASE (pid $pid)"
    return 0
  fi

  # Anonymous trycloudflare.com quick tunnel: occasionally returns HTTP 429 on
  # shared GitHub Actions macOS NAT IPs; retry up to 3 times with backoff.
  for attempt in 1 2 3; do
    : >"$log"
    url=""
    note "starting Cloudflare quick tunnel to http://127.0.0.1:$IN_PORT (attempt $attempt/3)"
    (exec nohup "$CLOUDFLARED" tunnel --no-autoupdate --url "http://127.0.0.1:$IN_PORT" </dev/null >>"$log" 2>&1) &
    pid=$!
    disown "$pid" 2>/dev/null || true
    echo "$pid" >"$DIR/cloudflared.pid"

    t0=$(now)
    while :; do
      url=$(grep -oE 'https://[a-z0-9-]+\.trycloudflare\.com' "$log" 2>/dev/null | head -n 1 || true)
      if [ -n "$url" ] && grep -q "Registered tunnel connection" "$log" 2>/dev/null; then
        break
      fi
      if ! kill -0 "$pid" 2>/dev/null; then
        url=""
        break
      fi
      if [ $(($(now) - t0)) -ge 45 ]; then
        kill "$pid" 2>/dev/null || true
        url=""
        break
      fi
      sleep 1
    done

    [ -n "$url" ] && break
    if [ "$attempt" -lt 3 ]; then
      note "cloudflared attempt $attempt did not register ($(tail -n 1 "$log" 2>/dev/null || echo exited)); retrying in $((attempt * 5))s"
      sleep $((attempt * 5))
    fi
  done

  if [ -z "$url" ]; then
    diagnose
    die "cloudflared quick tunnel failed after 3 attempts (shared runner NAT IPs often hit trycloudflare.com 429 rate limits). Pass cloudflare-token + cloudflare-url for a Named Cloudflare Tunnel, or use live: tailscale."
  fi

  # Wait for Cloudflare's 1.1.1.1 to publish the DNS record before touching the
  # runner's resolver, preventing macOS/Linux negative NXDOMAIN caching.
  host="${url#https://}"
  local resolve_args=()
  if command -v dig >/dev/null 2>&1; then
    t0=$(now)
    while :; do
      ip=$(dig +short @1.1.1.1 A "$host" 2>/dev/null | grep -E '^[0-9]+\.' | head -n 1 || true)
      [ -n "$ip" ] && break
      [ $(($(now) - t0)) -ge 30 ] && break
      sleep 1
    done
    [ -n "$ip" ] && resolve_args=(--resolve "$host:443:$ip")
  else
    sleep 5
  fi

  # Wait until Cloudflare edge routes /healthz through the tunnel.
  t0=$(now)
  until curl -fsS -o /dev/null --max-time 5 ${resolve_args[@]+"${resolve_args[@]}"} "$url/healthz" 2>/dev/null; do
    if [ $(($(now) - t0)) -ge 30 ]; then
      note "warning: $url/healthz did not answer 200 within 30 s; continuing"
      break
    fi
    sleep 1
  done
  VIEWER_BASE="$url"
  note "Cloudflare tunnel live at $VIEWER_BASE (pid $pid)"
}

# start_loupe [NAME=value...]: the assignments go only into loupe's own
# environment. nohup and disown let the server outlive this step; the runner
# stops it when the job ends.
start_loupe() {
  if [ -n "$TLS_CERT" ]; then
    FLAGS+=(-tls-cert "$TLS_CERT" -tls-key "$TLS_KEY")
  fi
  check_flags
  if [ -n "${IN_TOKEN:-}" ]; then
    TOKEN=$IN_TOKEN
  else
    TOKEN=$(openssl rand -hex 24)
  fi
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
  until curl -fsS -o /dev/null --max-time 2 ${CURL_RESOLVE[@]+"${CURL_RESOLVE[@]}"} "$SERVER_URL/healthz" 2>/dev/null; do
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
  note "loupe up on $SERVER_URL (pid $pid) after $(($(now) - t0)) s"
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

# boot_async ID: POST /api/devices/boot?wait=0 so loupe finishes booting on a
# background goroutine while later build steps run in parallel.
boot_async() {
  local code
  note "starting background boot of $1 through loupe (wait: false)"
  code=$(api POST "/api/devices/boot?target=$1&wait=0" "$DIR/boot.json" --max-time 60)
  if [ "$code" != 200 ] && [ "$code" != 202 ]; then
    diagnose
    die "loupe could not start background boot of $1 (HTTP $code); the answer and log tails are above."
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

# Downloads the pinned android CLI into $DIR/bin, which is on PATH for later
# steps, and checks it against ANDROID_CLI_SHA256.
install_android_cli() {
  local cli=$DIR/bin/android have
  if [ ! -x "$cli" ]; then
    note "installing the android CLI $ANDROID_CLI_VERSION"
    curl -fsSL --retry 3 -o "$cli.download" \
      "https://dl.google.com/android/cli/$ANDROID_CLI_VERSION/linux_x86_64/android" ||
      die "could not download the android CLI $ANDROID_CLI_VERSION."
    have=$(sha256sum "$cli.download" | awk '{ print $1 }')
    [ "$have" = "$ANDROID_CLI_SHA256" ] ||
      die "the android CLI $ANDROID_CLI_VERSION does not match its pinned sha256 (got $have)."
    chmod +x "$cli.download"
    mv "$cli.download" "$cli"
  fi
  ANDROID_CLI=$cli
}

# android CLI output, with progress bars cut to lines, into a log under $DIR.
android_cli() { # LOG ARGS...
  local log=$DIR/$1
  shift
  "$ANDROID_CLI" --sdk="$SDK" "$@" </dev/null 2>&1 | tr '\r' '\n' | grep -v '%' >"$log" || true
}

up_emulator() {
  local profile=${IN_ANDROID_PROFILE:-medium_phone} avd_home t0 boot_s
  SDK=$(sdk_root) || die "Android needs the Android SDK, and ANDROID_HOME is unset or missing."
  install_android_cli

  android_cli android-profiles.log emulator create --list-profiles
  grep -qxF "$profile" "$DIR/android-profiles.log" ||
    die "android-profile '$profile' is not a profile of the android CLI. It lists: $(tr '\n' ' ' <"$DIR/android-profiles.log")"

  # The CLI's exit status is not its verdict: check for what it should have
  # put on disk.
  note "installing emulator and platform-tools"
  android_cli android-sdk.log sdk install emulator platform-tools
  [ -x "$SDK/emulator/emulator" ] && [ -x "$SDK/platform-tools/adb" ] || {
    tail -n 20 "$DIR/android-sdk.log"
    die "android sdk install did not install the emulator and platform-tools into $SDK."
  }

  # The CLI names the AVD after the profile and creates it under
  # ANDROID_USER_HOME, ignoring ANDROID_AVD_HOME; loupe is pointed at the same
  # directory below.
  avd_home=${ANDROID_USER_HOME:-$HOME/.android}/avd
  if [ -f "$avd_home/$profile.ini" ]; then
    note "AVD $profile already exists"
  else
    note "creating AVD $profile, with its system image"
    android_cli android-create.log emulator create "$profile"
    [ -f "$avd_home/$profile.ini" ] || {
      tail -n 20 "$DIR/android-create.log"
      die "android emulator create $profile made no $avd_home/$profile.ini."
    }
  fi
  # The emulator needs libpulse even with -no-audio.
  sudo apt-get install -y -qq libpulse0 >/dev/null 2>&1 || note "apt could not install libpulse0; carrying on"

  FLAGS=(-addr "$LISTEN_ADDR" -adb "$SDK/platform-tools/adb" -android-cli "$ANDROID_CLI"
    -emulator-pause 0 -emulator-shutdown 0 -gpu swiftshader_indirect)
  # QT_QPA_PLATFORM=offscreen lets the emulator's hidden Qt window start with
  # no display; it is set on loupe's process only, which passes it on.
  start_loupe QT_QPA_PLATFORM=offscreen "ANDROID_AVD_HOME=$avd_home" \
    "ANDROID_HOME=$SDK" "ANDROID_SDK_ROOT=$SDK" "PATH=$SDK/emulator:$SDK/platform-tools:$PATH"
  TARGET="avd:$profile"
  publish_live_viewer
  if [ "${IN_WAIT:-true}" = "false" ]; then
    boot_async "avd:$profile"
    BOOT_SECONDS=0
  else
    t0=$(now)
    boot "avd:$profile" 10m 660
    boot_s=$(($(now) - t0))
    note "loupe booted $TARGET in $boot_s s"
    wait_ui
    BOOT_SECONDS=$(($(now) - t0))
  fi
}

# install_prebuilt_simcap fetches a release's prebuilt CoreDevice-26 arm64
# simcap binary when running on standard Xcode 16 / 26 arm64 runners with the
# default simcap-ref and a released loupe version. Returns 1 to fall back to
# source compilation otherwise.
install_prebuilt_simcap() {
  local v=${IN_VERSION:-latest} base asset tmp want have cd_bin
  [ "$v" != "source" ] || return 1
  [ "$RESOLVED_SIMCAP_REF" = "$SIMCAP_REF_DEFAULT" ] || return 1
  [ "$(uname -m)" = "arm64" ] || return 1
  cd_bin=/Library/Developer/PrivateFrameworks/CoreDevice.framework/CoreDevice
  # shellcheck disable=SC2016
  if xcrun nm -gU "$cd_bin" 2>/dev/null | grep -qF '_$s10CoreDevice0B15VisibilityClassO10simulatorsyA2CmFWC'; then
    return 1
  fi
  if [ "$v" = "latest" ]; then
    base=https://github.com/bmcreations/loupe/releases/latest/download
  else
    base=https://github.com/bmcreations/loupe/releases/download/$v
  fi
  asset=simcap_darwin_arm64_cd26.tar.gz
  tmp=$DIR/simcap-release
  rm -rf "$tmp"
  mkdir -p "$tmp/x"
  curl -fsSL --retry 2 --max-time 20 -o "$tmp/$asset" "$base/$asset" 2>/dev/null || return 1
  curl -fsSL --retry 2 --max-time 15 -o "$tmp/simcap_checksums.txt" "$base/simcap_checksums.txt" 2>/dev/null || return 1
  want=$(awk -v a="$asset" '$2 == a { print $1 }' "$tmp/simcap_checksums.txt")
  have=$(shasum -a 256 "$tmp/$asset" | awk '{ print $1 }')
  [ -n "$want" ] && [ "$want" = "$have" ] || {
    note "prebuilt $asset checksum mismatch; falling back to source build"
    return 1
  }
  tar -xzf "$tmp/$asset" -C "$tmp/x" || return 1
  [ -f "$tmp/x/simcap" ] || return 1
  mkdir -p "$IN_SIMCAP_DIR"
  cp "$tmp/x/simcap" "$IN_SIMCAP_DIR/simcap"
  chmod +x "$IN_SIMCAP_DIR/simcap"
  note "using prebuilt simcap from loupe $v (skipped Swift build)"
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
      die "simcap did not build at $RESOLVED_SIMCAP_REF with Xcode $ver. simcap commits before e9ac7337 (simcap#19) need Xcode 27: use the default simcap-ref or a later commit, or an Xcode 27 runner (xcode-27)."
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
  elif install_prebuilt_simcap; then
    :
  else
    build_simcap
  fi

  # One simctl list -j call fetches both runtimes and devices without waking
  # CoreSimulatorService twice on a cold runner.
  xcrun simctl list -j >"$DIR/simctl.json"
  # A device-specific runtime (iOS-27-2-iPhone19-4) lists no device types, so
  # one with types wins a tie on version.
  if [ -n "$IN_IOS_RUNTIME" ]; then
    jq --arg w "$IN_IOS_RUNTIME" '[.runtimes[] | select(.platform == "iOS" and .isAvailable)
      | select(.identifier == $w or .name == $w or .version == $w)]
      | sort_by((.supportedDeviceTypes // []) | length > 0) | last' \
      "$DIR/simctl.json" >"$DIR/runtime.json"
  else
    jq '[.runtimes[] | select(.platform == "iOS" and .isAvailable)
      | select([.supportedDeviceTypes[]? | select(.name | test("^iPhone [0-9]+$"))] | length > 0)]
      | sort_by(.version | split(".") | map(tonumber)) | last' \
      "$DIR/simctl.json" >"$DIR/runtime.json"
  fi
  rt=$(jq -r '.identifier // empty' "$DIR/runtime.json")
  [ -n "$rt" ] || die "no available iOS simulator runtime matches '${IN_IOS_RUNTIME:-newest with a numbered iPhone}'. Installed: $(jq -r '[.runtimes[] | select(.platform == "iOS") | .name] | join(", ")' "$DIR/simctl.json")."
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
  udid=$(jq -r --arg r "$rt" --arg d "$dt" '[.devices[$r][]? | select(.deviceTypeIdentifier == $d and .isAvailable != false)]
    | (map(select(.state == "Booted")) + map(select(.state == "Shutdown"))) | first | .udid // empty' "$DIR/simctl.json")
  if [ -n "$udid" ]; then
    note "using the runner's $dtname on $rtname ($udid)"
  else
    udid=$(xcrun simctl create loupe-ci "$dt" "$rt" 2>"$DIR/simctl-create.err" | tr -d '[:space:]') || true
    [[ "$udid" =~ ^[0-9A-F-]{36}$ ]] || die "simctl create $dtname on $rtname failed: $(tail -n 1 "$DIR/simctl-create.err")"
    note "created $dtname on $rtname ($udid)"
  fi
  SIM_UDID=$udid

  FLAGS=(-addr "$LISTEN_ADDR" -simcap "$simcap" -simulator-slim -no-ios-devices
    -emulator-pause 0 -emulator-shutdown 0)
  start_loupe
  TARGET="sim:$udid"
  publish_live_viewer
  if [ "${IN_WAIT:-true}" = "false" ]; then
    boot_async "sim:$udid"
    BOOT_SECONDS=0
  else
    t0=$(now)
    boot "sim:$udid" 14m 900
    boot_s=$(($(now) - t0))
    note "loupe booted $TARGET in $boot_s s"
    wait_ui
    BOOT_SECONDS=$(($(now) - t0))
  fi
}

up() {
  : "${RESOLVED_PLATFORM:?resolve did not run}"
  command -v jq >/dev/null || die "jq is required."
  BOOT_SECONDS=
  prepare_live
  install_loupe
  case "$RESOLVED_PLATFORM" in
    android) up_emulator ;;
    ios) up_ios ;;
  esac
  check_listed
  publish_live_viewer
  if [ "${IN_WAIT:-true}" = "false" ]; then
    note "ready: target $TARGET booting in background (wait: false)"
  else
    note "ready: target $TARGET, $BOOT_SECONDS s from boot to a named UI node"
  fi
  out server "$SERVER_URL"
  out token "$TOKEN"
  out target "$TARGET"
  out udid "$SIM_UDID"
  out viewer-url "$VIEWER_URL"
  out boot-seconds "$BOOT_SECONDS"
  out log "$LOG"
  {
    echo "### loupe setup"
    echo
    echo "| | |"
    echo "|---|---|"
    echo "| server | \`$SERVER_URL\` |"
    echo "| target | \`$TARGET\` |"
    if [ -n "$SIM_UDID" ]; then
      echo "| udid | \`$SIM_UDID\` |"
    fi
    if [ -n "$VIEWER_URL" ]; then
      if [ "${IN_PRINT_TOKEN_LINK:-false}" = "true" ]; then
        echo "| live viewer | [Watch live]($VIEWER_URL&token=$TOKEN) |"
      else
        echo "| live viewer | [$VIEWER_URL]($VIEWER_URL) |"
      fi
    fi
    echo "| boot to UI | $BOOT_SECONDS s |"
    echo "| loupe | $("$BIN" version 2>&1 | head -n 1) |"
  } >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
}

case "${1:-}" in
  resolve) resolve ;;
  up) up ;;
  *) die "usage: setup.sh resolve|up" ;;
esac
