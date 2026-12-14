#!/bin/bash
# mac-agent-order-check.sh AGENT
# Loupe.app's loupe-agent starts no loupe while anything answers on its port
# on 127.0.0.1 or [::1]: a brew or dev loupe already serving wins, and the
# agent exits 0. This stands that other loupe in on a free loopback port, once
# per family, and runs the agent the way launchd does (argv[0] relative to the
# bundle, working directory /) with HOME pointed at an empty directory. It must
# defer while the stand-in listens and start loupe once the stand-in has gone.
set -euo pipefail
AGENT=$(cd "$(dirname "$1")" && pwd -P)/$(basename "$1")
LOUPE=$(dirname "$AGENT")/loupe
dir=$(mktemp -d)
pid=
trap '[ -n "$pid" ] && kill "$pid" 2>/dev/null; rm -rf "$dir"' EXIT
mkdir "$dir/home"

run() {
	(cd / && HOME="$dir/home" LOUPE_AGENT_DRY_RUN=1 LOUPE_AGENT_PROBE_PORT=$port \
		bash -c 'exec -a Contents/Helpers/loupe-agent "$0"' "$AGENT")
}

for host in 127.0.0.1 ::1; do
	rm -f "$dir/port"
	# Listens on host only (no dual-stack for ::1), on a port the kernel picks.
	python3 -c '
import socket, sys, time
host, out = sys.argv[1], sys.argv[2]
fam = socket.AF_INET6 if ":" in host else socket.AF_INET
s = socket.socket(fam, socket.SOCK_STREAM)
if fam == socket.AF_INET6:
    s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
s.bind((host, 0))
s.listen(8)
open(out + ".tmp", "w").write(str(s.getsockname()[1]))
__import__("os").rename(out + ".tmp", out)
time.sleep(60)
' "$host" "$dir/port" &
	pid=$!
	for _ in $(seq 50); do [ -s "$dir/port" ] && break; sleep 0.1; done
	[ -s "$dir/port" ] || { echo "mac-agent-order-check: stand-in loupe on $host didn't start" >&2; exit 1; }
	port=$(cat "$dir/port")

	out=$(run | tail -n 1)
	case "$out" in
	*"not starting the bundled loupe: something already listens on"*) ;;
	*) echo "mac-agent-order-check: agent didn't defer to a loupe on $host:$port: $out" >&2; exit 1 ;;
	esac

	kill "$pid"; wait "$pid" 2>/dev/null || true; pid=
	out=$(run | tail -n 1)
	# The agent may print the path with /tmp where pwd -P gives /private/tmp.
	[ "${out%% *}" -ef "$LOUPE" ] || {
		echo "mac-agent-order-check: agent didn't start loupe once $host:$port was free: $out" >&2; exit 1; }
	echo "mac-agent-order-check: defers while $host:$port answers, starts loupe once it's gone"
done

# The dry runs wrote nothing under the stand-in home.
if [ -n "$(ls -A "$dir/home")" ]; then
	echo "mac-agent-order-check: a dry run wrote under HOME:" >&2
	find "$dir/home" >&2
	exit 1
fi
