#!/usr/bin/env bash
# linux-vet.sh: answer the open questions about loupe on a Linux host (#111),
# on a tester's own machine, and write a report safe to post on PR #177.
#
#   scripts/linux-vet.sh                     facts, phone, AVD and sleep-lock legs
#   scripts/linux-vet.sh --unit --feel       also the systemd unit and a short survey
#   scripts/linux-vet.sh --sleep             also idle sleep with and without a viewer
#   scripts/linux-vet.sh --soak 24           also a 24-hour soak
#   scripts/linux-vet.sh --selftest          redaction and parser fixtures, any OS
#
# Every leg but --unit runs against a spare loupe built from this checkout,
# on 127.0.0.1:18997 with a self-signed certificate, its own token and its own
# settings file. Each process is stopped by the PID this script started, never
# by name, because a live server is also called loupe.
#
# The report is built only from rows this script writes (meta, facts, rows,
# feel): counts, timings, versions and fixed codes, never UI text, screenshots,
# logs or response bodies. It is redacted, then checked, and is only offered
# for posting when the check finds nothing left to replace. --yes answers the
# consent prompt; it never posts.
set -uo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
helper=$repo/scripts/linux-vet-report.py
PORT=18997
PR=177
REPO_SLUG=bmcreations/loupe

out=""
want_phone=1
want_avd=1
want_inhibit=1
want_unit=0
want_sleep=0
sleep_timeout=""
soak_hours=""
want_feel=0
yes=0
phone_serial=""
avd_name=""
flags=""

usage() {
	cat <<'EOF'
usage: scripts/linux-vet.sh [options]

  --phone SERIAL       the phone to use (default: the first authorized one)
  --avd NAME           the AVD to boot (default: the first one not running)
  --no-phone           skip the phone leg (U1)
  --no-avd             skip the AVD leg (U2)
  --no-inhibit         skip the sleep-lock leg (U3)
  --unit               install the systemd user unit, check it, remove it (U4, U5)
  --sleep              let the machine idle past its sleep timeout twice (U9)
  --sleep-timeout SEC  the idle sleep timeout, when it can't be read
  --soak HOURS         sample the spare server for HOURS, cycling devices (U6)
  --feel               a few fixed-choice questions about using it (U8)
  --yes                answer the consent prompt (never posts the report)
  -o DIR               where the run goes (default .build/linux-vet/<time>)
  --selftest           run the redaction and parser fixtures, then exit
EOF
}

py() { python3 -I "$helper" "$@"; }
now() { date +%s; }
clean() { printf '%s' "$1" | tr '\t\n\r' '   '; }
die() {
	echo "linux-vet: $*" >&2
	exit 1
}

# ---- report rows ---------------------------------------------------------
# rows.tsv, facts.tsv, meta.tsv and feel.tsv are the only inputs to the report.
row() { # U CHECK RESULT DETAIL
	printf '%s\t%s\t%s\t%s\n' "$1" "$(clean "$2")" "$3" "$(clean "${4:-}")" >>"$run/rows.tsv"
	printf '[%s] %s %s: %s\n' "$3" "$1" "$2" "${4:-}"
}
fact() { # KEY VALUE
	printf '%s\t%s\n' "$(clean "$1")" "$(clean "${2:-}")" >>"$run/facts.tsv"
}
meta() { # KEY VALUE, last one wins in render
	printf '%s\t%s\n' "$1" "$(clean "$2")" >>"$run/meta.tsv"
}

# A four-part version reads as an IPv4 address to the redactor ("36.1.9.0"
# becomes "[ip]"), so versions keep three parts.
short_ver() { printf '%s' "$1" | cut -d. -f1-3; }

# adb devices -l, one "state<TAB>serial" per phone. Emulators are left out;
# state is device, unauthorized, nopermission, offline or other.
adb_parse() {
	awk '
		/^List of devices/ || /^\* daemon/ || NF < 2 { next }
		$1 ~ /^emulator-[0-9]+$/ { next }
		{
			st = $2
			if ($0 ~ /no permissions/) st = "nopermission"
			else if (st != "device" && st != "unauthorized" && st != "offline") st = "other"
			printf "%s\t%s\n", st, $1
		}'
}

# wsprobe JSON lines -> "frames<TAB>fps p50<TAB>stall seconds". fps p50 is the
# median of the per-second frame counts from second 2 on.
probe_stats() { # FILE
	jq -rs '
		([.[] | select(.summary == true)][0] // {}) as $s
		| ([.[] | select((.summary != true) and ((.sec // 0) >= 2)) | (.frames // 0)] | sort) as $f
		| [($s.frames // 0), (if ($f | length) > 0 then $f[(($f | length) / 2 | floor)] else 0 end), ($s.stallSeconds // 0)]
		| @tsv' "$1" 2>/dev/null || printf '0\t0\t0\n'
}

# Names from the options go in the secrets before any leg runs: meta flags
# holds them, and a run can stop before a leg lists them.
seed_names() {
	[ -z "$phone_serial" ] || echo "$phone_serial" >>"$st/serials.txt"
	[ -z "$avd_name" ] || echo "$avd_name" >>"$st/avds.txt"
}
# serial and avd rows of the secrets file, from every name the run saw.
name_secrets() {
	sort -u "$st/serials.txt" 2>/dev/null | sed '/^$/d; s/^/serial	/'
	sort -u "$st/avds.txt" 2>/dev/null | sed '/^$/d; s/^/avd	/'
}

# Render, redact and check. Returns 0 only when the check found nothing.
build_report() { # DIR SECRETS
	rm -f "$1/report.md"
	py render "$1" || return 1
	py redact "$2" "$1/report.raw.md" "$1/report.redacted.md" || return 1
	if py check "$2" "$1/report.redacted.md"; then
		mv "$1/report.redacted.md" "$1/report.md"
		return 0
	fi
	return 1
}

# ---- selftest ------------------------------------------------------------
# Runs anywhere bash, python3 and awk do: macOS, CI, a laptop with no device.
selftest() {
	local t pass=0 fail=0 got want s
	t=$(mktemp -d "${TMPDIR:-/tmp}/linux-vet-selftest.XXXXXX") || die "mktemp failed"
	ok() {
		pass=$((pass + 1))
		echo "ok - $1"
	}
	bad() {
		fail=$((fail + 1))
		echo "not ok - $1${2:+: $2}"
	}
	that() { # NAME COMMAND...: ok when COMMAND succeeds
		local n=$1
		shift
		if "$@"; then ok "$n"; else bad "$n"; fi
	}
	expect() { # NAME GOT WANT
		if [ "$2" = "$3" ]; then ok "$1"; else bad "$1" "got '$2', want '$3'"; fi
	}

	# Secrets as build_secrets writes them.
	s=$t/secrets.tsv
	{
		printf 'host\tvetbox-7731\n'
		printf 'user\ttesterjoe\n'
		printf 'home\t/home/testerjoe/\n'
		printf 'name\tJoe Testerman\n'
		printf 'name\tTesterman\n'
		printf 'email\tjoe.testerman@example.org\n'
		printf 'token\t%s\n' 0123456789abcdef0123456789abcdef0123456789abcdef
		printf 'tailnet\tvetbox-7731.tail0f00d.ts.net.\n'
		printf 'tailnet\ttail0f00d.ts.net\n'
		printf 'serial\tR58M12ABCDE\n'
		printf 'serial\temulator-5554\n'
		printf 'avd\tPixel_Vet_34\n'
	} >"$s"

	# A run folder written through the same functions a real run uses, with
	# every kind of leak planted in it.
	run=$t/run
	mkdir -p "$run"
	meta sha 1a2b3c4d5e6f
	meta branch feat/linux-host
	meta dirty 1
	meta flags "--avd Pixel_Vet_34 --phone R58M12ABCDE"
	meta started 2026-12-02T18:00:00Z
	meta duration "12 min"
	meta status complete
	{
	fact host vetbox-7731
	fact "fqdn" vetbox-7731.tail0f00d.ts.net
	fact kernel "Linux 6.8.0-45-generic"
	fact emulator "$(short_ver 36.1.9.0)"
	fact cpu "Intel(R) Core(TM) i7-1165G7 @ 2.80GHz"
	fact sdk /home/testerjoe/Android/Sdk
	fact "full sha" 0123456789abcdef0123456789abcdef01234567
	row U1 "adb sees phones" OK "R58M12ABCDE on usb; adb-R58M12ABCDE-x1y2._adb-tls-connect._tcp. too"
	row U1 "phone address" INFO "192.168.1.20, 127.0.0.1 and fe80::1ff:fe23:4567:890a, ::1"
	row U1 "wifi" INFO "mac 3c:22:fb:01:02:03"
	row U2 "boot avd:Pixel_Vet_34" OK "up in 41 s on emulator-5554"
	row U3 "who" INFO "Joe Testerman <joe.testerman@example.org> as testerjoe on VETBOX-7731, ping @someone"
	row U4 "unit link" INFO "https://vetbox-7731.tail0f00d.ts.net:18456/?token=abc123 Bearer abc.def"
	row U4 "tab	and
newline" OK "a	b"
	} >/dev/null
	printf 'Stream looked\tsmooth\n' >>"$run/feel.tsv"

	if build_report "$run" "$s"; then ok "a planted report redacts and passes the check"; else bad "a planted report redacts and passes the check"; fi
	if [ -f "$run/report.md" ]; then
		got=$(cat "$run/report.md")
		that "report starts with the marker" grep -q '^<!-- linux-vet v1 -->$' "$run/report.md"
		# shellcheck disable=SC2088 # a literal ~, as the redactor writes it
		for want in phone-1 avd-1 '~/Android/Sdk' '[ip]' '[mac]' '[email]' '[tailnet-name]' '[adb-mdns]' \
			'[host]' '[user]' '[name]' '[hex]' 'token=[token]' 'Bearer [token]' '&#64;someone' \
			'36.1.9' '6.8.0-45-generic' '127.0.0.1' '::1' 'emulator-5554'; do
			case $got in
			*"$want"*) ok "report keeps or labels '$want'" ;;
			*) bad "report keeps or labels '$want'" ;;
			esac
		done
		# '@ 2.80GHz' must have become '&#64; 2.80GHz', not an [email].
		case $got in *'&#64; 2.80GHz'*) ok "a CPU name's @ is escaped, not taken for an email" ;; *) bad "a CPU name's @ is escaped, not taken for an email" ;; esac
		for want in vetbox-7731 testerjoe Testerman joe.testerman R58M12ABCDE Pixel_Vet_34 tail0f00d \
			0123456789abcdef 192.168.1.20 3c:22:fb fe80:: abc123 '@someone'; do
			if grep -qiF -- "$want" "$run/report.md"; then bad "report holds no '$want'"; else ok "report holds no '$want'"; fi
		done
		that "tabs and newlines in a row are flattened" grep -q '^| U4 | tab and newline | OK | a b |$' "$run/report.md"
		that "feel answers are rendered" grep -q '^| Stream looked | smooth |$' "$run/report.md"
		py redact "$s" "$run/report.md" "$t/again.md"
		that "redaction is idempotent on its own output" cmp -s "$run/report.md" "$t/again.md"
	fi
	if py check "$s" "$run/report.raw.md" 2>/dev/null; then
		bad "check refuses the unredacted report"
	else
		ok "check refuses the unredacted report"
	fi
	# A leak redaction can't see, because it sits inside a longer word, still
	# fails the strict check.
	cp "$run/report.md" "$t/strict.md" 2>/dev/null || : >"$t/strict.md"
	printf 'xR58M12ABCDEx\n' >>"$t/strict.md"
	if py check "$s" "$t/strict.md" 2>/dev/null; then bad "check finds a serial inside a word"; else ok "check finds a serial inside a word"; fi

	# A run that stops before any leg still has the --phone and --avd names
	# in its flags, and they come out of the report.
	st=$t/st
	mkdir -p "$st" "$t/early"
	: >"$st/serials.txt"
	: >"$st/avds.txt"
	phone_serial=R58M12ABCDE avd_name=Pixel_Vet_34 seed_names
	name_secrets >"$t/early-secrets.tsv"
	printf 'flags\t--phone R58M12ABCDE --avd Pixel_Vet_34\nstatus\tstopped during the build leg (exit 1)\n' >"$t/early/meta.tsv"
	if build_report "$t/early" "$t/early-secrets.tsv"; then ok "a run stopped before any leg reports"; else bad "a run stopped before any leg reports"; fi
	that "an early stop still hides the --phone and --avd names" grep -q -- '--phone phone-1 --avd avd-1' "$t/early/report.md"

	# The redactor turns any four-part version into [ip]; short_ver avoids it.
	printf 'emulator 36.1.9.0\n' >"$t/ver.txt"
	py redact "$s" "$t/ver.txt" "$t/ver.out"
	expect "a four-part version is taken for an address" "$(cat "$t/ver.out")" "emulator [ip]"
	expect "short_ver keeps three parts" "$(short_ver 36.1.9.0)" "36.1.9"

	# An empty run renders every question as not run, and the report passes.
	mkdir -p "$t/empty"
	: >"$t/empty/rows.tsv"
	if build_report "$t/empty" "$s"; then ok "an empty run renders and passes"; else bad "an empty run renders and passes"; fi
	that "a leg not run says which flag runs it" grep -q '^| U6 | Soak | not run (pass --soak HOURS) |' "$t/empty/report.md"
	that "U7 without a row reads not run" grep -q '^| U7 | Machine and build | not run |' "$t/empty/report.md"

	# adb devices -l
	cat >"$t/adb.txt" <<'EOF'
* daemon not running; starting now at tcp:5037
* daemon started successfully
List of devices attached
R58M12ABCDE            device usb:1-2 product:a54xnsxx model:SM_A546B device:a54x transport_id:3
0123456789ABCDEF       unauthorized usb:1-3 transport_id:4
ZY22DEF                no permissions (missing udev rules? user is in the plugdev group); see [http://developer.android.com/tools/device.html] usb:1-4 transport_id:5
emulator-5554          device product:sdk_gphone64_x86_64 model:sdk_gphone64_x86_64 transport_id:1
adb-R58M12ABCDE-x1y2._adb-tls-connect._tcp device product:a54xnsxx model:SM_A546B transport_id:6
HT7A1B2C3              offline usb:1-5 transport_id:7
QQ9                    recovery usb:1-6 transport_id:8

EOF
	got=$(adb_parse <"$t/adb.txt" | tr '\t\n' ':,')
	expect "adb_parse reads every state and drops emulators" "$got" \
		"device:R58M12ABCDE,unauthorized:0123456789ABCDEF,nopermission:ZY22DEF,device:adb-R58M12ABCDE-x1y2._adb-tls-connect._tcp,offline:HT7A1B2C3,other:QQ9,"
	expect "adb_parse on no devices" "$(printf 'List of devices attached\n\n' | adb_parse)" ""

	# Soak summary
	cat >"$t/soak.jsonl" <<'EOF'
{"kind":"sample","t":1000,"rss":204800,"fds":40,"thr":20,"healthz":"200"}
{"kind":"cycle","target":"avd","ok":true,"boot_s":40,"fps":58}
{"kind":"sample","t":4600,"rss":215040,"fds":42,"thr":21,"healthz":"200"}
{"kind":"cycle","target":"avd","ok":false,"err":"boot-http-504"}
{"kind":"cycle","target":"phone","ok":true,"fps":60}
{"kind":"sample","t":8200,"rss":209920,"fds":41,"thr":20,"healthz":"000"}
not json
EOF
	got=$(py soak "$t/soak.jsonl" | tr '\t\n' '|;')
	expect "soak summary" "$got" \
		"samples|INFO|3 over 2.0 h;loupe RSS first, last, max|INFO|200 MB, 205 MB, 210 MB;loupe open files first, last, max|INFO|40, 41, 42;loupe threads first, last, max|INFO|20, 20, 21;/healthz misses|FAIL|1 of 3 samples;avd cycles|FAIL|1 of 2 worked; boot median 40 s, max 40 s; fps p50 median 58, min 58; failures: boot-http-504;phone cycles|OK|1 of 1 worked; fps p50 median 60, min 60;"
	expect "soak with no file prints nothing" "$(py soak "$t/none.jsonl")" ""

	# A PNG's IHDR: 1080x2400.
	printf '\211PNG\r\n\032\n\000\000\000\015IHDR\000\000\004\070\000\000\011\140\010\006\000\000\000' >"$t/shot.png"
	expect "ihdr reads a PNG's size" "$(py ihdr "$t/shot.png")" "1080x2400"
	printf 'not a png at all, no' >"$t/bad.png"
	if py ihdr "$t/bad.png" >/dev/null; then bad "ihdr refuses a file that is not a PNG"; else ok "ihdr refuses a file that is not a PNG"; fi

	if [ "$(uname -s)" = Linux ]; then
		got=$(py boottime)
		case $got in
		[0-9]*.[0-9] | -[0-9]*.[0-9]) ok "boottime prints seconds suspended ($got)" ;;
		*) bad "boottime prints seconds suspended" "$got" ;;
		esac
	else
		echo "skip - boottime needs CLOCK_BOOTTIME (Linux)"
	fi

	if command -v jq >/dev/null 2>&1; then
		cat >"$t/probe.jsonl" <<'EOF'
{"t":"x","sec":0,"frames":10}
{"t":"x","sec":1,"frames":30}
{"t":"x","sec":2,"frames":58}
{"t":"x","sec":3,"frames":60}
{"t":"x","sec":4,"frames":12}
{"t":"x","sec":5,"frames":59}
{"summary":true,"seconds":6,"frames":229,"stallSeconds":1}
EOF
		expect "probe_stats: frames, fps p50 from second 2, stalls" "$(probe_stats "$t/probe.jsonl" | tr '\t' ' ')" "229 59 1"
		: >"$t/empty.jsonl"
		expect "probe_stats on an empty probe" "$(probe_stats "$t/empty.jsonl" | tr '\t' ' ')" "0 0 0"
	else
		echo "skip - probe_stats needs jq"
	fi

	rm -rf "$t"
	echo "selftest: $pass passed, $fail failed"
	[ "$fail" -eq 0 ]
}

# ---- options -------------------------------------------------------------
while [ $# -gt 0 ]; do
	case $1 in
	--selftest)
		selftest
		exit
		;;
	--phone)
		phone_serial=${2:?--phone needs a serial}
		flags="$flags --phone $2"
		shift
		;;
	--avd)
		avd_name=${2:?--avd needs a name}
		flags="$flags --avd $2"
		shift
		;;
	--no-phone) want_phone=0 ;;
	--no-avd) want_avd=0 ;;
	--no-inhibit) want_inhibit=0 ;;
	--unit) want_unit=1 ;;
	--sleep) want_sleep=1 ;;
	--sleep-timeout)
		sleep_timeout=${2:?--sleep-timeout needs seconds}
		flags="$flags --sleep-timeout $2"
		shift
		;;
	--soak)
		soak_hours=${2:?--soak needs hours}
		flags="$flags --soak $2"
		shift
		;;
	--feel) want_feel=1 ;;
	--yes) yes=1 ;;
	-o)
		out=${2:?-o needs a directory}
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		usage >&2
		exit 2
		;;
	esac
	case $1 in --no-* | --unit | --sleep | --feel | --yes) flags="$flags $1" ;; esac
	shift
done
flags=${flags# }
case $soak_hours in *[!0-9.]* | .* | *.*.*) die "--soak takes hours, such as 168 or 0.5" ;; esac
case $sleep_timeout in "" | [0-9]*) ;; *) die "--sleep-timeout takes seconds" ;; esac

# ---- preflight -----------------------------------------------------------
[ "$(uname -s)" = Linux ] || die "this runs on a Linux host; --selftest runs anywhere"
missing=""
for tool in go jq openssl python3 adb curl awk; do
	command -v "$tool" >/dev/null 2>&1 || missing="$missing $tool"
done
[ -z "$missing" ] || die "missing:$missing. Install them and run again; this script downloads nothing."
[ -f "$helper" ] || die "missing $helper"

if [ -z "$out" ]; then
	out=$repo/.build/linux-vet/$(date -u +%Y%m%dT%H%M%SZ)
fi
run=$out
mkdir -p "$run/state" "$run/logs" "$run/bin" || die "can't create $run"
chmod 700 "$run"
st=$run/state
started=$(now)
leg=preflight
spare_pid=""
probe_pid=""
spare_n=0
token=""
unit_token=""
unit_installed=0
config_dirty=0
claimed=""
booted=""
snap_dir=""
snap_created=0
live18456=0
consented=0
cert_dns=""
cert_suffix=""
phone_ok=""
avd_ok=""
snap_avd=""

if curl -sk -o /dev/null -w '%{http_code}' --max-time 3 "https://127.0.0.1:$PORT/healthz" 2>/dev/null | grep -qv '^000$'; then
	die "something already answers on 127.0.0.1:$PORT; stop it first"
fi
code=$(curl -sk -o /dev/null -w '%{http_code}' --max-time 3 https://127.0.0.1:18456/healthz 2>/dev/null)
[ "$code" = 000 ] && code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 http://127.0.0.1:18456/healthz 2>/dev/null)
[ "$code" != 000 ] && live18456=1

# ---- consent -------------------------------------------------------------
cat <<EOF
linux-vet writes everything under $run.

What it changes on this machine:
  - Builds loupe and wsprobe from this checkout into that folder, with the Go
    module cache only (GOPROXY=off): nothing is downloaded.
  - Starts a spare loupe on 127.0.0.1:$PORT with its own token and settings.
    Claims it takes go in ~/.cache/loupe/claims.json, which every loupe on
    this machine shares; it releases them before it exits.
EOF
[ "$want_phone" = 1 ] && cat <<'EOF'
  - Phone: loupe pushes its scrcpy server and UI reader to /data/local/tmp,
    streams with clipboard_autosync on, presses Home, swipes up once and
    presses Home again.
EOF
[ "$want_avd" = 1 ] && cat <<'EOF'
  - AVD: boots one AVD that is not running, twice, through the spare's API,
    and stops it each time. A cold boot leaves a loupe-warm snapshot of
    1.7-2 GB in the AVD's folder; the run deletes it if the AVD had none.
    No AVD is reset, wiped or deleted.
EOF
[ "$want_inhibit" = 1 ] && echo "  - Sleep lock: opens a test-pattern stream so loupe asks logind not to sleep."
[ "$want_unit" = 1 ] && cat <<'EOF'
  - --unit: only if nothing listens on :18456 and no loupe unit exists, runs
    make agent-install (which runs make build in this checkout), checks it,
    then make agent-uninstall. A missing tailscale certificate is only issued
    after its own yes, because issuing one publishes the machine's tailnet
    name in public Certificate Transparency logs.
EOF
[ "$want_sleep" = 1 ] && echo "  - --sleep: leaves the machine idle past its sleep timeout twice; it is expected to sleep once, and you wake it."
[ -n "$soak_hours" ] && echo "  - --soak: keeps the spare up for $soak_hours h, booting the AVD and streaming every 30 minutes."
cat <<EOF

The report names no host, user, serial, AVD or address, and holds no screen
contents or logs. You read it before anything is posted, and nothing is
posted without a yes at the prompt; --yes never posts.
EOF
[ "$live18456" = 1 ] && echo "
Note: a loupe already answers on :18456. It may notice the same devices."
if [ "$yes" != 1 ]; then
	[ -t 0 ] || die "not a terminal: pass --yes to agree to the above"
	printf '\nGo ahead? [y/N] '
	read -r a
	case $a in y | Y | yes) ;; *) die "stopped; nothing was changed" ;; esac
fi
consented=1

# ---- spare server --------------------------------------------------------
curl_cfg=$st/curl.cfg
base=https://127.0.0.1:$PORT

api() { # METHOD PATH OUTFILE [curl args...] -> HTTP status, 000 when unreachable
	local m=$1 p=$2 f=$3
	shift 3
	curl -sS -k -K "$curl_cfg" -X "$m" -o "$f" -w '%{http_code}' --max-time 30 "$@" "$base$p" 2>>"$run/logs/curl.err" || true
}
api_json() { # METHOD PATH OUTFILE JSON
	api "$1" "$2" "$3" -H 'Content-Type: application/json' --data "$4"
}
code_of() { jq -r '.code // empty' "$1" 2>/dev/null; }

targets() { api GET /api/targets "$st/targets.json" >/dev/null; }
# A field of one target from the last targets(), as a string; "" if absent.
tfield() { # ID FIELD
	jq -r --arg t "$1" --arg f "$2" \
		'[.. | objects | select(.id? == $t)][0] | if . == null then "" else (.[$f] | tostring) end' \
		"$st/targets.json" 2>/dev/null
}

start_spare() { # [env args...]: env for the server, such as -u DISPLAY
	stop_spare
	spare_n=$((spare_n + 1))
	env "$@" LOUPE_FEEDBACK=0 "$run/bin/loupe" -addr "127.0.0.1:$PORT" \
		-tls-cert "$st/tls.crt" -tls-key "$st/tls.key" -token "$token" \
		-config "$st/config.json" -trace "$run/trace-$spare_n.jsonl" \
		$synthetic -no-simulators -no-ios-devices >"$run/logs/spare-$spare_n.log" 2>&1 &
	spare_pid=$!
	trace=$run/trace-$spare_n.jsonl
	local i
	for i in $(seq 1 120); do
		kill -0 "$spare_pid" 2>/dev/null || {
			spare_pid=""
			return 1
		}
		[ "$(curl -sk -o /dev/null -w '%{http_code}' --max-time 2 "$base/healthz")" = 200 ] && return 0
		sleep 0.5
	done
	return 1
}
stop_spare() {
	[ -n "$spare_pid" ] || return 0
	kill "$spare_pid" 2>/dev/null
	local i
	for i in $(seq 1 40); do
		kill -0 "$spare_pid" 2>/dev/null || break
		sleep 0.25
	done
	kill -9 "$spare_pid" 2>/dev/null
	wait "$spare_pid" 2>/dev/null
	spare_pid=""
}

run_probe() { # TARGET SECONDS OUTFILE [HOST:PORT [TOKEN]]: a WebSocket viewer for SECONDS
	"$run/bin/wsprobe" -for "${2}s" -token "${5:-$token}" -out "$3" "wss://${4:-127.0.0.1:$PORT}/ws?target=$1" >"$3.log" 2>&1 &
	probe_pid=$!
	wait "$probe_pid"
	probe_pid=""
}

# Not in $(...): claimed must survive for on_exit. A refusal leaves its
# status and code in claim_err.
claim() { # ID
	local s
	claim_err=""
	s=$(api POST "/api/claims?target=$1" "$st/claim.json")
	if [ "$s" = 200 ]; then
		claimed="$claimed $1"
		return 0
	fi
	claim_err="HTTP $s $(code_of "$st/claim.json")"
	return 1
}
release() { # ID
	api DELETE "/api/claims?target=$1" "$st/release.json" >/dev/null
	claimed=$(printf '%s' " $claimed " | sed "s| $1 | |g")
}
tap_button() { api_json POST "/api/input?target=$1" "$st/input.json" "{\"action\":\"button\",\"button\":\"$2\"}"; }

named_nodes() { # FILE
	jq '[.. | objects | select(has("center")) | select((.text // "") != "" or (.desc // "") != "" or (.id // "") != "")] | length' "$1" 2>/dev/null || echo 0
}
# What the screen is made of, without its text: a clock or a notification
# changes text on its own, a swipe moves nodes.
ui_shape() { # FILE
	jq -c '[.. | objects | select(has("center")) | [(.id // ""), (.desc // "" | length > 0), .center]] | sort' "$1" 2>/dev/null | cksum | cut -d' ' -f1
}
wait_ui() { # ID SECONDS -> named node count, 0 if none came
	local i n=0
	for i in $(seq 1 "$2"); do
		if [ "$(api GET "/api/ui?target=$1&interactive=1" "$st/ui.json" --max-time 20)" = 200 ]; then
			n=$(named_nodes "$st/ui.json")
			[ "${n:-0}" -gt 0 ] && break
		fi
		sleep 1
	done
	echo "${n:-0}"
}

# ---- facts (U7) ----------------------------------------------------------
sdk_dir() {
	local d
	for d in "${ANDROID_HOME:-}" "${ANDROID_SDK_ROOT:-}" "$HOME/Android/Sdk"; do
		[ -n "$d" ] && [ -d "$d" ] && {
			echo "$d"
			return
		}
	done
}

leg_facts() {
	leg=facts
	local v sdk n=0 g
	fact kernel "$(uname -sr)"
	fact arch "$(uname -m)"
	# shellcheck source=/dev/null
	fact distro "$(. /etc/os-release 2>/dev/null && echo "${PRETTY_NAME:-?}")"
	fact cpu "$(sed -n 's/^model name[[:space:]]*: //p' /proc/cpuinfo | head -n 1)"
	fact cores "$(nproc 2>/dev/null)"
	fact "memory" "$(awk '/^MemTotal/ {printf "%.0f GB", $2 / 1048576}' /proc/meminfo)"
	fact gpu "$(lspci 2>/dev/null | grep -Ei 'vga|3d controller|display' | sed 's/^[0-9a-fA-F:.]* //' | paste -sd ';' -)"
	fact session "${XDG_SESSION_TYPE:-none}, desktop ${XDG_CURRENT_DESKTOP:-none}"
	fact "DISPLAY, WAYLAND_DISPLAY" "$([ -n "${DISPLAY:-}" ] && echo set || echo unset), $([ -n "${WAYLAND_DISPLAY:-}" ] && echo set || echo unset)"
	fact systemd "$(systemctl --version 2>/dev/null | head -n 1)"
	fact polkit "$(pkaction --version 2>/dev/null | head -n 1)"
	fact go "$(go version 2>/dev/null | awk '{print $3, $4}')"
	fact adb "$(adb version 2>/dev/null | sed -n 's/^Version //p' | head -n 1)"
	sdk=$(sdk_dir)
	if [ -n "$sdk" ] && [ -x "$sdk/emulator/emulator" ]; then
		v=$("$sdk/emulator/emulator" -version 2>/dev/null | sed -n 's/.*version \([0-9.]*\).*/\1/p' | head -n 1)
		fact emulator "$(short_ver "$v")"
	else
		fact emulator "not found"
	fi
	fact "rmem_max, wmem_max" "$(cat /proc/sys/net/core/rmem_max 2>/dev/null), $(cat /proc/sys/net/core/wmem_max 2>/dev/null)"
	fact "logind IdleAction" "$(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager IdleAction 2>/dev/null | awk '{print $2}' | tr -d '"')"
	fact linger "$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null)"
	fact tailscale "$(command -v tailscale >/dev/null && echo installed || echo absent)"
	fact ffmpeg "$(command -v ffmpeg >/dev/null && echo installed || echo absent)"
	fact "loupe on :18456" "$([ "$live18456" = 1 ] && echo yes || echo no)"
	n=$(wc -l <"$run/facts.tsv")

	if [ -r /dev/kvm ] && [ -w /dev/kvm ]; then
		row U7 "/dev/kvm readable and writable" OK "yes"
	else
		g=no
		id -nG | tr ' ' '\n' | grep -qx kvm && g=yes
		row U7 "/dev/kvm readable and writable" FAIL "no; in the kvm group: $g"
	fi
	v=$(cat /proc/sys/net/core/rmem_max 2>/dev/null || echo 0)
	if [ "${v:-0}" -ge 7500000 ]; then
		row U7 "UDP buffer cap for QUIC" OK "rmem_max $v"
	else
		row U7 "UDP buffer cap for QUIC" INFO "rmem_max ${v:-?}, below quic-go's 7 MiB: loupe logs a warning and streams anyway"
	fi
	row U7 "machine facts" INFO "$n facts, in the table below"
}

# ---- phone (U1) ----------------------------------------------------------
leg_phone() {
	leg=phone
	local list s nd nu np no w h shot h0 h1 h2 code ps frames fps stalls
	adb devices -l >"$st/adb.txt" 2>/dev/null
	list=$(adb_parse <"$st/adb.txt")
	printf '%s\n' "$list" | cut -f2 | sed '/^$/d' >>"$st/serials.txt"
	nd=$(printf '%s\n' "$list" | grep -c '^device	')
	nu=$(printf '%s\n' "$list" | grep -c '^unauthorized	')
	np=$(printf '%s\n' "$list" | grep -c '^nopermission	')
	no=$(printf '%s\n' "$list" | grep -c '^offline	')
	if [ -n "$phone_serial" ]; then
		echo "$phone_serial" >>"$st/serials.txt"
		s=$(printf '%s\n' "$list" | awk -F'\t' -v s="$phone_serial" '$2 == s {print $1}')
		[ "$s" = device ] || {
			row U1 "adb sees the phone given" FAIL "state ${s:-absent}; $nd authorized, $nu unauthorized, $np no permissions, $no offline"
			return
		}
		s=$phone_serial
	else
		s=$(printf '%s\n' "$list" | awk -F'\t' '$1 == "device" {print $2; exit}')
	fi
	if [ -z "$s" ]; then
		if [ $((nu + np + no)) -gt 0 ]; then
			row U1 "adb sees an authorized phone" FAIL "$nu unauthorized (accept the prompt on the phone), $np no permissions (udev rule), $no offline"
		else
			row U1 "adb sees an authorized phone" SKIP "no phone attached"
		fi
		return
	fi
	row U1 "adb sees an authorized phone" OK "$nd authorized, $nu unauthorized, $np no permissions, $no offline"
	case $s in *._adb-tls-connect.*) row U1 "phone transport" INFO "wireless debugging" ;; *) row U1 "phone transport" INFO "usb" ;; esac

	local i kind=""
	for i in $(seq 1 30); do
		targets
		kind=$(tfield "$s" kind)
		[ -n "$kind" ] && break
		sleep 1
	done
	if [ "$kind" != device ]; then
		row U1 "loupe lists the phone" FAIL "${kind:-not listed} after 30 s"
		return
	fi
	row U1 "loupe lists the phone" OK "kind device, available $(tfield "$s" available)"

	if ! claim "$s"; then
		row U1 "claim the phone" SKIP "refused: $claim_err"
		return
	fi

	code=$(api GET "/api/screenshot?target=$s" "$st/shot.png" --max-time 30)
	shot=$(py ihdr "$st/shot.png" 2>/dev/null)
	rm -f "$st/shot.png"
	if [ "$code" = 200 ] && [ -n "$shot" ]; then
		row U1 "screenshot" OK "$shot PNG"
	else
		row U1 "screenshot" FAIL "HTTP $code"
	fi

	code=$(tap_button "$s" home)
	sleep 2
	api GET "/api/ui?target=$s&interactive=1" "$st/ui.json" --max-time 20 >/dev/null
	h0=$(ui_shape "$st/ui.json")
	row U1 "UI tree" "$([ "$(named_nodes "$st/ui.json")" -gt 0 ] && echo OK || echo FAIL)" "$(named_nodes "$st/ui.json") named nodes on the home screen; Home press HTTP $code"
	sleep 2
	api GET "/api/ui?target=$s&interactive=1" "$st/ui.json" --max-time 20 >/dev/null
	h1=$(ui_shape "$st/ui.json")
	w=${shot%x*}
	h=${shot#*x}
	if [ -z "$shot" ]; then
		w=1080
		h=2400
	fi
	code=$(api_json POST "/api/input?target=$s" "$st/input.json" \
		"{\"action\":\"swipe\",\"x\":$((w / 2)),\"y\":$((h * 4 / 5)),\"x2\":$((w / 2)),\"y2\":$((h * 3 / 10)),\"ms\":300}")
	sleep 2
	api GET "/api/ui?target=$s&interactive=1" "$st/ui.json" --max-time 20 >/dev/null
	h2=$(ui_shape "$st/ui.json")
	if [ "$code" != 200 ]; then
		row U1 "input reaches the phone" FAIL "swipe HTTP $code $(code_of "$st/input.json")"
	elif [ "$h0" != "$h1" ]; then
		row U1 "input reaches the phone" INFO "the home screen changed on its own, so a swipe proves nothing; swipe HTTP 200"
	elif [ "$h1" != "$h2" ]; then
		row U1 "input reaches the phone" OK "a swipe up changed the UI tree"
	else
		row U1 "input reaches the phone" FAIL "swipe answered 200 and the UI tree did not change"
	fi
	tap_button "$s" home >/dev/null

	run_probe "$s" 20 "$run/probe-phone.jsonl"
	ps=$(probe_stats "$run/probe-phone.jsonl")
	frames=$(echo "$ps" | cut -f1)
	fps=$(echo "$ps" | cut -f2)
	stalls=$(echo "$ps" | cut -f3)
	row U1 "stream over /ws (20 s)" "$([ "${frames:-0}" -gt 0 ] && echo OK || echo FAIL)" "$frames frames, fps p50 $fps, $stalls stalled seconds"
	release "$s"
	phone_ok=$s
}

# ---- AVD (U2) ------------------------------------------------------------
qemu_pid() { # AVD NAME
	pgrep -f "qemu-system[^ ]* .*(-avd |@)$1( |\$)" | head -n 1
}
foreign_headless() {
	pgrep -f 'qemu-system[^ ]*-headless|qemu-system.* -no-window' | wc -l | tr -d ' '
}
arg_after() { # PID FLAG -> the argument after FLAG in PID's cmdline
	tr '\0' '\n' <"/proc/$1/cmdline" 2>/dev/null | awk -v f="$2" 'p {print; exit} $0 == f {p = 1}'
}
env_of() { # PID NAME
	tr '\0' '\n' <"/proc/$1/environ" 2>/dev/null | sed -n "s/^$2=//p" | head -n 1
}
wait_gone() { # AVD NAME SECONDS -> seconds taken, 1 if still there
	local i
	for i in $(seq 0 "$2"); do
		[ -z "$(qemu_pid "$1")" ] && {
			echo "$i"
			return 0
		}
		sleep 1
	done
	echo "$2"
	return 1
}
# Not in $(...): booted must survive for on_exit. The outcome is in stop_msg.
stop_avd() { # ID NAME
	local s g
	s=$(api POST "/api/devices/shutdown?target=$1" "$st/shutdown.json" --max-time 120)
	if g=$(wait_gone "$2" 120); then
		booted=$(printf '%s' " $booted " | sed "s| $1 | |g")
		stop_msg="stopped in $g s (HTTP $s)"
		return 0
	fi
	stop_msg="still running $g s after shutdown (HTTP $s $(code_of "$st/shutdown.json"))"
	return 1
}

pick_avd() {
	targets
	jq -r '.. | objects | select((.id? // "") | startswith("avd:")) | .id' "$st/targets.json" 2>/dev/null |
		sed 's/^avd://' >>"$st/avds.txt"
	if [ -n "$avd_name" ]; then
		echo "$avd_name" >>"$st/avds.txt"
		echo "$avd_name"
		return
	fi
	jq -r '[.. | objects | select(((.id? // "") | startswith("avd:")) and (.bootsOnOpen == true))][0].id // empty' \
		"$st/targets.json" 2>/dev/null | sed 's/^avd://'
}

avd_dir() { # NAME
	local ini=${ANDROID_AVD_HOME:-$HOME/.android/avd}/$1.ini
	sed -n 's/^path=//p' "$ini" 2>/dev/null | head -n 1
}

pause_check() { # ID NAME
	local i s p
	s=$(api_json PUT /api/config "$st/config-put.json" '{"emulatorPauseSec":30}')
	if [ "$s" != 200 ]; then
		row U2 "pause when idle" FAIL "PUT /api/config HTTP $s"
		return
	fi
	config_dirty=1
	release "$1"
	p=""
	for i in $(seq 1 24); do
		sleep 5
		targets
		[ "$(tfield "$1" paused)" = true ] && {
			p=$((i * 5))
			break
		}
	done
	if [ -n "$p" ]; then
		row U2 "pause when idle (emulatorPauseSec 30)" OK "paused about $p s after the claim was released"
		api GET "/api/ui?target=$1&interactive=1" "$st/ui.json" --max-time 30 >/dev/null
		p=""
		for i in $(seq 1 15); do
			targets
			[ "$(tfield "$1" paused)" != true ] && { # omitted once resumed
				p=$((i * 2))
				break
			}
			sleep 2
		done
		row U2 "a UI read resumes it" "$([ -n "$p" ] && echo OK || echo FAIL)" "$([ -n "$p" ] && echo "resumed within $p s" || echo "still paused after 30 s")"
	else
		row U2 "pause when idle (emulatorPauseSec 30)" FAIL "not paused 120 s after the claim was released"
	fi
	s=$(api_json PUT /api/config "$st/config-put.json" '{"emulatorPauseSec":0,"emulatorShutdownSec":30}')
	p=""
	for i in $(seq 1 36); do
		sleep 5
		[ -z "$(qemu_pid "$2")" ] && {
			p=$((i * 5))
			break
		}
	done
	if [ -n "$p" ]; then
		booted=$(printf '%s' " $booted " | sed "s| $1 | |g")
		row U2 "idle shutdown (emulatorShutdownSec 30)" OK "stopped about $p s after the setting"
	else
		row U2 "idle shutdown (emulatorShutdownSec 30)" FAIL "still running 180 s after the setting (PUT HTTP $s)"
	fi
	s=$(api_json PUT /api/config "$st/config-put.json" '{"emulatorPauseSec":0,"emulatorShutdownSec":0}')
	[ "$s" = 200 ] && config_dirty=0
}

leg_avd() {
	leg=avd
	local name id arm s t0 t qp gpu qt dsp wl n ps frames fps stalls d foreign had fpsA=""
	name=$(pick_avd)
	if [ -z "$name" ]; then
		row U2 "an AVD to boot" SKIP "no stopped AVD listed (loupe lists every installed AVD as avd:<name>)"
		return
	fi
	id=avd:$name
	targets
	if [ -z "$(tfield "$id" kind)" ]; then
		row U2 "loupe lists the AVD" FAIL "not listed"
		return
	fi
	if [ "$(tfield "$id" bootsOnOpen)" != true ] || [ -n "$(qemu_pid "$name")" ]; then
		row U2 "an AVD to boot" SKIP "already running; the leg only boots a stopped AVD"
		return
	fi
	foreign=$(foreign_headless)
	snap_avd=$name
	snap_dir=$(avd_dir "$name")
	if [ -n "$snap_dir" ] && [ -d "$snap_dir/snapshots/loupe-warm" ]; then had=yes; else had=no; fi
	[ "$had" = no ] && [ -n "$snap_dir" ] && snap_created=1
	row U2 "the AVD before the run" INFO "loupe-warm snapshot: $had; other headless emulators running: $foreign"

	for arm in A B; do
		fps=""
		if [ "$arm" = A ]; then
			start_spare || {
				row U2 "arm A: spare server" FAIL "did not answer /healthz"
				continue
			}
		else
			start_spare -u DISPLAY -u WAYLAND_DISPLAY || {
				row U2 "arm B: spare server" FAIL "did not answer /healthz"
				continue
			}
		fi
		d="arm $arm ($([ "$arm" = A ] && echo "this shell's DISPLAY $([ -n "${DISPLAY:-}" ] && echo set || echo unset), WAYLAND_DISPLAY $([ -n "${WAYLAND_DISPLAY:-}" ] && echo set || echo unset)" || echo "no DISPLAY or WAYLAND_DISPLAY"))"
		if ! claim "$id"; then
			row U2 "$d: claim" SKIP "refused: $claim_err"
			continue
		fi
		[ -d "$snap_dir/snapshots/loupe-warm" ] && had="from loupe-warm" || had="cold"
		t0=$(now)
		booted="$booted $id"
		s=$(api POST "/api/devices/boot?target=$id&wait=420" "$st/boot.json" --max-time 450)
		t=$(($(now) - t0))
		if [ "$s" = 200 ]; then
			row U2 "$d: boot" OK "up in $t s, $had"
		else
			row U2 "$d: boot" FAIL "HTTP $s $(code_of "$st/boot.json") after $t s, $had"
		fi
		qp=$(qemu_pid "$name")
		if [ -n "$qp" ]; then
			gpu=$(arg_after "$qp" -gpu)
			qt=$(env_of "$qp" QT_QPA_PLATFORM)
			dsp=$([ -n "$(env_of "$qp" DISPLAY)" ] && echo set || echo unset)
			wl=$([ -n "$(env_of "$qp" WAYLAND_DISPLAY)" ] && echo set || echo unset)
			row U2 "$d: emulator process" INFO "-gpu ${gpu:-none}, QT_QPA_PLATFORM ${qt:-unset}, DISPLAY $dsp, WAYLAND_DISPLAY $wl, $(basename "$(tr '\0' '\n' <"/proc/$qp/cmdline" 2>/dev/null | head -n 1)")"
		else
			row U2 "$d: emulator process" FAIL "no qemu process for the AVD"
		fi
		if [ "$s" = 200 ]; then
			n=$(wait_ui "$id" 60)
			row U2 "$d: UI tree" "$([ "$n" -gt 0 ] && echo OK || echo FAIL)" "$n named nodes"
			run_probe "$id" 20 "$run/probe-avd-$arm.jsonl"
			ps=$(probe_stats "$run/probe-avd-$arm.jsonl")
			frames=$(echo "$ps" | cut -f1)
			fps=$(echo "$ps" | cut -f2)
			stalls=$(echo "$ps" | cut -f3)
			row U2 "$d: stream over /ws (20 s)" "$([ "${frames:-0}" -gt 0 ] && echo OK || echo FAIL)" "$frames frames, fps p50 $fps, $stalls stalled seconds"
			[ "$arm" = A ] && fpsA=$fps
		fi
		if [ "$arm" = B ] && [ "$s" = 200 ]; then
			if [ "$foreign" != 0 ] || [ "$live18456" = 1 ]; then
				row U2 "pause and idle shutdown" SKIP "another headless emulator or a loupe on :18456 runs, and idle timers act on every headless emulator"
			else
				pause_check "$id" "$name"
			fi
		fi
		if [ -n "$(qemu_pid "$name")" ]; then
			if stop_avd "$id" "$name"; then
				row U2 "$d: shutdown" OK "$stop_msg"
			else
				row U2 "$d: shutdown" FAIL "$stop_msg"
			fi
		fi
		release "$id"
	done
	[ -n "$fpsA" ] && [ -n "${fps:-}" ] && row U2 "fps p50, arm A then arm B" INFO "$fpsA, $fps"
	start_spare || row U2 "spare server after the AVD arms" FAIL "did not answer /healthz"
	avd_ok=$id
}

# ---- sleep lock (U3) -----------------------------------------------------
# The spare's own inhibitor: a systemd-inhibit that is the spare's child.
spare_inhibit() {
	local p
	for p in $(pgrep -P "$spare_pid" -x systemd-inhibit 2>/dev/null); do
		systemd-inhibit --list --no-legend 2>/dev/null | awk -v p="$p" '$1 == "loupe" && $4 == p {found = 1} END {exit !found}' && return 0
	done
	return 1
}
awake_rows() { # TRACE -> "on N, off N, refused N, other errors N"
	jq -rs '[.[] | select(.kind? == "awake")] as $a
		| "on \([$a[] | select(.on == true)] | length), released \([$a[] | select(.on == false and (.error == null))] | length), refused \([$a[] | select((.error // "") | test("refused|denied"; "i"))] | length), other errors \([$a[] | select(.error != null and ((.error // "") | test("refused|denied"; "i") | not))] | length)"' \
		"$1" 2>/dev/null
}

leg_inhibit() {
	leg=inhibit
	local i held="" gone="" sess
	if [ ! -d /run/systemd/system ] || ! command -v systemd-inhibit >/dev/null; then
		row U3 "logind sleep lock" SKIP "no systemd here, so loupe takes no lock"
		return
	fi
	if [ -z "$synthetic" ]; then
		row U3 "logind sleep lock" SKIP "needs ffmpeg for the test pattern"
		return
	fi
	if [ -n "${XDG_SESSION_ID:-}" ]; then
		sess=$(loginctl show-session "$XDG_SESSION_ID" -p Active -p Type -p Remote -p Class 2>/dev/null | tr '\n' ' ')
	fi
	row U3 "this shell's logind session" INFO "${sess:-none}"
	if spare_inhibit; then
		row U3 "no lock before a viewer" FAIL "already held"
	fi
	run_probe synthetic 20 "$run/probe-inhibit.jsonl" &
	probe_pid=$!
	for i in $(seq 1 15); do
		sleep 1
		spare_inhibit && {
			held=$i
			break
		}
	done
	wait "$probe_pid"
	probe_pid=""
	for i in $(seq 1 30); do
		spare_inhibit || {
			gone=$i
			break
		}
		sleep 1
	done
	if [ -n "$held" ]; then
		row U3 "lock while a viewer streams" OK "listed by systemd-inhibit --list $held s after the viewer opened"
	else
		row U3 "lock while a viewer streams" FAIL "not listed; trace: $(awake_rows "$trace")"
	fi
	if [ -n "$held" ]; then
		row U3 "lock released after the viewer closes" "$([ -n "$gone" ] && echo OK || echo FAIL)" "${gone:+gone within $gone s}${gone:-still held 30 s on}"
	fi
	row U3 "keep-awake rows in the trace" INFO "$(awake_rows "$trace")"
}

# ---- systemd unit (U4, U5) -----------------------------------------------
unit_file=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/loupe.service

unit_server_pid() {
	local main
	main=$(systemctl --user show loupe.service -p MainPID --value 2>/dev/null)
	# the supervisor runs a copy named .run/loupe-<sha>
	[ -n "$main" ] && [ "$main" != 0 ] && pgrep -P "$main" -f '/\.run/loupe-[0-9a-f]+ ' | head -n 1
}
wait_healthz() { # URL SECONDS -> seconds taken
	local i
	for i in $(seq 0 "$2"); do
		[ "$(curl -sk -o /dev/null -w '%{http_code}' --max-time 2 "$1/healthz")" = 200 ] && {
			echo "$i"
			return 0
		}
		sleep 1
	done
	echo "$2"
	return 1
}
unit_inhibit() {
	local p
	for p in $(systemd-inhibit --list --no-legend 2>/dev/null | awk '$1 == "loupe" {print $4}'); do
		grep -q 'loupe\.service' "/proc/$p/cgroup" 2>/dev/null && return 0
	done
	return 1
}

ask() { # QUESTION -> 0 on yes; never yes without a terminal
	[ -t 0 ] || return 1
	printf '%s [y/N] ' "$1"
	local a
	read -r a
	case $a in y | Y | yes) return 0 ;; *) return 1 ;; esac
}

leg_unit() {
	leg=unit
	local certs t s p i held=""
	if ! systemctl --user show-environment >/dev/null 2>&1; then
		row U4 "systemd user manager" SKIP "systemctl --user does not answer"
		return
	fi
	if [ "$live18456" = 1 ] || [ -f "$unit_file" ]; then
		row U4 "install the unit" SKIP "a loupe already answers on :18456 or a unit exists; the leg installs nothing over it"
		return
	fi
	if command -v tailscale >/dev/null && tailscale status --json >"$st/ts.json" 2>/dev/null; then
		cert_dns=$(jq -r '.Self.DNSName // empty' "$st/ts.json" | sed 's/\.$//')
		cert_suffix=$(jq -r '.MagicDNSSuffix // empty' "$st/ts.json")
	fi
	certs=""
	for p in "$repo"/*.ts.net.crt; do [ -f "$p" ] && certs=$p && break; done
	if [ -n "$certs" ]; then
		row U5 "tailscale certificate" INFO "one is already in the checkout; not issued again"
	elif ! command -v tailscale >/dev/null; then
		row U5 "tailscale certificate" SKIP "tailscale is not installed"
		row U4 "install the unit" SKIP "the supervisor serves TLS from a *.ts.net certificate"
		return
	elif [ -z "$cert_dns" ]; then
		row U5 "tailscale certificate" SKIP "tailscale has no name for this machine (logged out?)"
		row U4 "install the unit" SKIP "the supervisor serves TLS from a *.ts.net certificate"
		return
	elif ! ask "Issue a tailscale certificate? Its name goes into public Certificate Transparency logs."; then
		row U5 "tailscale certificate" SKIP "not issued: no yes at the prompt"
		row U4 "install the unit" SKIP "the supervisor serves TLS from a *.ts.net certificate"
		return
	else
		(cd "$repo" && tailscale cert "$cert_dns") >"$run/logs/tailscale-cert.log" 2>&1
		s=$?
		if [ "$s" = 0 ]; then
			row U5 "tailscale cert as this user" OK "issued"
		elif grep -qi 'access denied' "$run/logs/tailscale-cert.log"; then
			row U5 "tailscale cert as this user" FAIL "Access denied: needs sudo tailscale set --operator=\$USER"
		elif grep -qi 'https' "$run/logs/tailscale-cert.log"; then
			row U5 "tailscale cert as this user" FAIL "refused: HTTPS certificates are off for the tailnet"
		else
			row U5 "tailscale cert as this user" FAIL "exit $s"
		fi
		[ "$s" = 0 ] || {
			row U4 "install the unit" SKIP "no certificate"
			return
		}
	fi

	GOPROXY=off make -C "$repo" agent-install >"$run/logs/agent-install.log" 2>&1
	s=$?
	[ -f "$unit_file" ] && unit_installed=1
	if [ "$s" != 0 ]; then
		row U4 "make agent-install" FAIL "exit $s"
		return
	fi
	row U4 "make agent-install" OK "unit written and started$(grep -q 'linger is off' "$run/logs/agent-install.log" && echo "; warned that linger is off")"
	if t=$(wait_healthz https://127.0.0.1:18456 90); then
		row U4 "unit serves TLS on :18456" OK "/healthz 200 within $t s"
	else
		row U4 "unit serves TLS on :18456" FAIL "no /healthz 200 in $t s; ActiveState $(systemctl --user show loupe.service -p ActiveState --value)"
		return
	fi
	if [ -f "$HOME/.cache/loupe/token" ]; then
		unit_token=$(cat "$HOME/.cache/loupe/token")
		p=$(stat -c %a "$HOME/.cache/loupe/token")
		row U4 "token file" "$([ "$p" = 600 ] && echo OK || echo FAIL)" "mode $p"
		s=$(curl -sk -o /dev/null -w '%{http_code}' --max-time 10 -H "Authorization: Bearer $unit_token" https://127.0.0.1:18456/api/version)
		row U4 "/api/version with the token" "$([ "$s" = 200 ] && echo OK || echo FAIL)" "HTTP $s"
	else
		row U4 "token file" FAIL "no ~/.cache/loupe/token"
	fi
	if [ -d /run/systemd/system ] && command -v systemd-inhibit >/dev/null && [ -n "$unit_token" ]; then
		run_probe synthetic 20 "$run/probe-unit.jsonl" 127.0.0.1:18456 "$unit_token" &
		probe_pid=$!
		for i in $(seq 1 15); do
			sleep 1
			unit_inhibit && {
				held=$i
				break
			}
		done
		wait "$probe_pid"
		probe_pid=""
		if [ -n "$held" ]; then
			row U3 "lock from the unit while a viewer streams" OK "held $held s after the viewer opened"
		else
			row U3 "lock from the unit while a viewer streams" FAIL "not held; $(grep -c 'keep awake' "$repo/loupe-run.log" 2>/dev/null) keep-awake warnings in loupe-run.log (see the polkit rule in docs/getting-started.md)"
		fi
	fi
	p=$(unit_server_pid)
	if [ -n "$p" ]; then
		kill -9 "$p" 2>/dev/null
		sleep 2
		if t=$(wait_healthz https://127.0.0.1:18456 60); then
			row U4 "the supervisor restarts a killed server" OK "/healthz back within $((t + 2)) s"
		else
			row U4 "the supervisor restarts a killed server" FAIL "no /healthz in 60 s"
		fi
	fi
	systemctl --user restart loupe.service
	if t=$(wait_healthz https://127.0.0.1:18456 60); then
		row U4 "systemctl --user restart" OK "/healthz back within $t s"
	else
		row U4 "systemctl --user restart" FAIL "no /healthz in 60 s"
	fi
	row U4 "linger" INFO "$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null)"
	uninstall_unit
	[ "$unit_installed" = 0 ] && row U4 "make agent-uninstall" OK "unit removed"
}
uninstall_unit() {
	[ "$unit_installed" = 1 ] || return 0
	make -C "$repo" agent-uninstall >"$run/logs/agent-uninstall.log" 2>&1
	[ -f "$unit_file" ] || unit_installed=0
}

# ---- idle sleep (U9) -----------------------------------------------------
idle_timeout() {
	local ty sec act usec
	if [ -n "$sleep_timeout" ]; then
		echo "$sleep_timeout --sleep-timeout"
		return
	fi
	ty=$(gsettings get org.gnome.settings-daemon.plugins.power sleep-inactive-ac-type 2>/dev/null | tr -d "'")
	sec=$(gsettings get org.gnome.settings-daemon.plugins.power sleep-inactive-ac-timeout 2>/dev/null | awk '{print $NF}')
	if [ "$ty" = suspend ] && [ "${sec:-0}" -gt 0 ] 2>/dev/null; then
		echo "$sec GNOME"
		return
	fi
	act=$(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager IdleAction 2>/dev/null | awk '{print $2}' | tr -d '"')
	usec=$(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager IdleActionUSec 2>/dev/null | awk '{print $2}')
	case $act in suspend | hibernate | hybrid-sleep | suspend-then-hibernate)
		[ "${usec:-0}" -gt 0 ] 2>/dev/null && echo "$((usec / 1000000)) logind"
		;;
	esac
}
idle_wait() { # SECONDS: wall clock, so a suspend in between counts
	local end=$(($(now) + $1))
	while [ "$(now)" -lt "$end" ]; do sleep 5; done
}

leg_sleep() {
	leg="sleep"
	local to src span b0 b1 dv dc
	if [ -z "$synthetic" ]; then
		row U9 "idle sleep" SKIP "needs ffmpeg for the test pattern"
		return
	fi
	read -r to src <<<"$(idle_timeout)"
	if [ -z "$to" ]; then
		row U9 "idle sleep" SKIP "no idle suspend configured (GNOME or logind); pass --sleep-timeout SEC"
		return
	fi
	span=$((to + 180))
	echo "
Idle sleep: the machine suspends after $to s idle ($src). Two phases of $((span / 60)) min each:
  1. a viewer streams; the machine should stay awake.
  2. no viewer; the machine should sleep. Wake it after that and the run goes on.
Leave the keyboard and mouse alone until both are done."
	b0=$(py boottime)
	run_probe synthetic "$span" "$run/probe-sleep.jsonl"
	b1=$(py boottime)
	dv=$(awk -v a="$b0" -v b="$b1" 'BEGIN {printf "%.0f", b - a}')
	b0=$(py boottime)
	idle_wait "$span"
	b1=$(py boottime)
	dc=$(awk -v a="$b0" -v b="$b1" 'BEGIN {printf "%.0f", b - a}')
	row U9 "idle timeout" INFO "$to s from $src"
	if [ "$dc" -le 5 ]; then
		row U9 "suspend while a viewer streams" INFO "inconclusive: the control phase did not sleep either (suspended $dv s with a viewer, $dc s without)"
	elif [ "$dv" -le 5 ]; then
		row U9 "suspend while a viewer streams" OK "stayed awake $span s with a viewer; slept $dc s in the control without one"
	else
		row U9 "suspend while a viewer streams" FAIL "suspended $dv s with a viewer open; $dc s in the control"
	fi
}

# ---- soak (U6) -----------------------------------------------------------
soak_sample() { # FILE
	local rss thr fds hz
	rss=$(awk '/^VmRSS/ {print $2}' "/proc/$spare_pid/status" 2>/dev/null)
	thr=$(awk '/^Threads/ {print $2}' "/proc/$spare_pid/status" 2>/dev/null)
	fds=$(find "/proc/$spare_pid/fd" -mindepth 1 -maxdepth 1 2>/dev/null | wc -l | tr -d ' ')
	hz=$(curl -sk -o /dev/null -w '%{http_code}' --max-time 5 "$base/healthz")
	printf '{"kind":"sample","t":%s,"rss":%s,"fds":%s,"thr":%s,"healthz":"%s"}\n' \
		"$(now)" "${rss:-null}" "${fds:-null}" "${thr:-null}" "$hz" >>"$1"
}
soak_cycle_avd() { # ID NAME FILE
	local s t0 t err="" ps
	targets
	if [ "$(tfield "$1" bootsOnOpen)" != true ]; then
		printf '{"kind":"cycle","target":"avd","ok":false,"err":"busy"}\n' >>"$3"
		return
	fi
	claim "$1" || {
		printf '{"kind":"cycle","target":"avd","ok":false,"err":"claim-refused"}\n' >>"$3"
		return
	}
	t0=$(now)
	booted="$booted $1"
	s=$(api POST "/api/devices/boot?target=$1&wait=420" "$st/boot.json" --max-time 450)
	t=$(($(now) - t0))
	if [ "$s" = 200 ]; then
		run_probe "$1" 10 "$st/probe-soak.jsonl"
		ps=$(probe_stats "$st/probe-soak.jsonl")
		[ "$(echo "$ps" | cut -f1)" -gt 0 ] || err="no-frames"
	else
		err=boot-http-$s
	fi
	stop_avd "$1" "$2" || err=${err:-stop-timeout}
	release "$1"
	if [ -z "$err" ]; then
		printf '{"kind":"cycle","target":"avd","ok":true,"boot_s":%s,"fps":%s}\n' "$t" "$(echo "$ps" | cut -f2)" >>"$3"
	else
		printf '{"kind":"cycle","target":"avd","ok":false,"err":"%s"}\n' "$err" >>"$3"
	fi
}
soak_cycle_phone() { # SERIAL FILE
	local ps
	claim "$1" || {
		printf '{"kind":"cycle","target":"phone","ok":false,"err":"claim-refused"}\n' >>"$2"
		return
	}
	run_probe "$1" 10 "$st/probe-soak.jsonl"
	release "$1"
	ps=$(probe_stats "$st/probe-soak.jsonl")
	if [ "$(echo "$ps" | cut -f1)" -gt 0 ]; then
		printf '{"kind":"cycle","target":"phone","ok":true,"fps":%s}\n' "$(echo "$ps" | cut -f2)" >>"$2"
	else
		printf '{"kind":"cycle","target":"phone","ok":false,"err":"no-frames"}\n' >>"$2"
	fi
}

leg_soak() {
	leg=soak
	local f=$run/soak.jsonl secs end next restarts=0 line
	secs=$(awk -v h="$soak_hours" 'BEGIN {printf "%d", h * 3600}')
	end=$(($(now) + secs))
	next=$(now)
	echo "Soak: $soak_hours h, sampling every minute, cycling devices every 30 minutes."
	while [ "$(now)" -lt "$end" ]; do
		if [ -z "$spare_pid" ] || ! kill -0 "$spare_pid" 2>/dev/null; then
			restarts=$((restarts + 1))
			start_spare
		fi
		soak_sample "$f"
		if [ "$(now)" -ge "$next" ]; then
			[ -n "${avd_ok:-}" ] && soak_cycle_avd "$avd_ok" "${avd_ok#avd:}" "$f"
			[ -n "${phone_ok:-}" ] && soak_cycle_phone "$phone_ok" "$f"
			next=$((next + 1800))
		fi
		sleep 60
	done
	py soak "$f" | while IFS=$(printf '\t') read -r c r line; do
		row U6 "$c" "$r" "$line"
	done
	row U6 "spare server restarts" "$([ "$restarts" = 0 ] && echo OK || echo FAIL)" "$restarts (the server exited and was started again)"
}

# ---- feel (U8) -----------------------------------------------------------
choose() { # QUESTION CHOICE...
	local q=$1 i=1 a c
	shift
	echo
	echo "$q"
	for c in "$@"; do
		echo "  $i) $c"
		i=$((i + 1))
	done
	while :; do
		printf 'number: '
		read -r a || return
		case $a in '' | *[!0-9]*) continue ;; esac
		[ "$a" -ge 1 ] && [ "$a" -le $# ] && break
	done
	eval "c=\${$a}"
	printf '%s\t%s\n' "$q" "$c" >>"$run/feel.tsv"
}

leg_feel() {
	leg=feel
	if [ ! -t 0 ]; then
		row U8 "survey" SKIP "needs a terminal"
		return
	fi
	echo "
A few questions about using loupe on this machine. Answers are fixed choices."
	choose "Video on the phone, from this host" "smooth" "the odd hitch" "choppy" "did not try"
	choose "Taps and swipes from the phone" "feel immediate" "slight lag" "laggy" "did not try"
	choose "Emulator picture" "fine" "glitches" "black or frozen" "did not try"
	choose "Setup on this distro" "easy" "some friction" "hard" "did not finish"
	choose "Would you run loupe on this host day to day" "yes" "with fixes" "no"
	row U8 "survey" INFO "$(wc -l <"$run/feel.tsv" | tr -d ' ') answers"
}

# ---- secrets, report, cleanup --------------------------------------------
build_secrets() { # FILE
	local f=$1 u n w
	u=$(id -un)
	n=$(getent passwd "$u" 2>/dev/null | cut -d: -f5 | cut -d, -f1)
	{
		for w in "$(hostname 2>/dev/null)" "$(hostname -f 2>/dev/null)" "$(uname -n)"; do
			[ -n "$w" ] && printf 'host\t%s\n' "$w"
		done
		printf 'user\t%s\n' "$u"
		printf 'home\t%s\n' "$HOME"
		if [ -n "$n" ]; then
			printf 'name\t%s\n' "$n"
			for w in $n; do printf 'name\t%s\n' "$w"; done
		fi
		w=$(git -C "$repo" config user.name 2>/dev/null) && [ -n "$w" ] && printf 'name\t%s\n' "$w"
		w=$(git -C "$repo" config user.email 2>/dev/null) && [ -n "$w" ] && printf 'email\t%s\n' "$w"
		[ -n "$token" ] && printf 'token\t%s\n' "$token"
		[ -n "$unit_token" ] && printf 'token\t%s\n' "$unit_token"
		if [ -z "$cert_dns" ] && command -v tailscale >/dev/null && tailscale status --json >"$st/ts.json" 2>/dev/null; then
			cert_dns=$(jq -r '.Self.DNSName // empty' "$st/ts.json" | sed 's/\.$//')
			cert_suffix=$(jq -r '.MagicDNSSuffix // empty' "$st/ts.json")
		fi
		[ -n "$cert_dns" ] && printf 'tailnet\t%s\n' "$cert_dns" && printf 'host\t%s\n' "${cert_dns%%.*}"
		[ -n "$cert_suffix" ] && printf 'tailnet\t%s\n' "$cert_suffix"
		adb devices 2>/dev/null | adb_parse | cut -f2 >>"$st/serials.txt"
		name_secrets
	} >"$f"
	chmod 600 "$f"
}

on_exit() {
	local rc=$? id
	trap - EXIT INT TERM
	[ "$consented" = 1 ] || exit "$rc"
	[ -n "$probe_pid" ] && kill "$probe_pid" 2>/dev/null
	echo
	echo "Cleaning up."
	for id in $claimed; do release "$id"; done
	for id in $booted; do
		[ -n "$(qemu_pid "${id#avd:}")" ] || continue
		if [ -n "$spare_pid" ]; then
			stop_avd "$id" "${id#avd:}" || echo "warning: $id: $stop_msg; stop it yourself (adb emu kill)"
			release "$id"
		else
			echo "warning: $id still runs and the spare server is gone; stop it yourself (adb emu kill)"
		fi
	done
	if [ "$config_dirty" = 1 ] && [ -n "$spare_pid" ]; then
		api_json PUT /api/config "$st/config-put.json" '{"emulatorPauseSec":0,"emulatorShutdownSec":0}' >/dev/null
	fi
	stop_spare
	if [ "$snap_created" = 1 ] && [ -n "$snap_dir" ] && [ -d "$snap_dir/snapshots/loupe-warm" ]; then
		if [ -n "$snap_avd" ] && [ -n "$(qemu_pid "$snap_avd")" ]; then
			echo "warning: the AVD still runs, so its new loupe-warm snapshot stays in $snap_dir/snapshots"
		else
			rm -rf -- "$snap_dir/snapshots/loupe-warm" && echo "removed the loupe-warm snapshot this run created"
		fi
	fi
	uninstall_unit
	[ "$unit_installed" = 1 ] && echo "warning: the loupe unit this run installed is still there: make agent-uninstall"
	rm -f "$curl_cfg"

	meta duration "$((($(now) - started) / 60)) min"
	if [ "$leg" = "done" ]; then meta status complete; else meta status "stopped during the $leg leg (exit $rc)"; fi
	build_secrets "$st/secrets.tsv"
	if build_report "$run" "$st/secrets.tsv"; then
		echo
		echo "----- $run/report.md -----"
		cat "$run/report.md"
		echo "-----"
		if [ "$yes" != 1 ] && [ "$leg" = "done" ] && [ -t 0 ] && command -v gh >/dev/null &&
			ask "Post this report as a comment on $REPO_SLUG#$PR?"; then
			gh pr comment "$PR" --repo "$REPO_SLUG" --body-file "$run/report.md"
		else
			echo "To post it once you have read it:"
			echo "  gh pr comment $PR --repo $REPO_SLUG --body-file '$run/report.md'"
		fi
	else
		echo "The redaction check failed, so there is no report.md to post."
		echo "report.raw.md in $run is for your eyes only. Please open an issue saying the check failed."
	fi
	exit "$rc"
}

# ---- run -----------------------------------------------------------------
curl_cfg_init() {
	local um
	um=$(umask)
	umask 077
	token=$(openssl rand -hex 24)
	{
		printf 'header = "Authorization: Bearer %s"\n' "$token"
		printf 'header = "X-Loupe-Agent: linux-vet"\n'
		printf 'header = "X-Loupe-Session: vet-%s"\n' "$$"
	} >"$curl_cfg"
	printf '{"emulatorPauseSec":0,"emulatorShutdownSec":0}\n' >"$st/config.json"
	umask "$um"
}

trap on_exit EXIT
trap 'exit 130' INT TERM
: >"$run/rows.tsv"
: >"$run/facts.tsv"
: >"$run/meta.tsv"
: >"$st/serials.txt"
: >"$st/avds.txt"
seed_names
meta sha "$(git -C "$repo" rev-parse --short=12 HEAD 2>/dev/null)"
meta branch "$(git -C "$repo" rev-parse --abbrev-ref HEAD 2>/dev/null)"
meta dirty "$(git -C "$repo" status --porcelain 2>/dev/null | wc -l | tr -d ' ')"
meta flags "$flags"
meta started "$(date -u +%Y-%m-%dT%H:%MZ)"
curl_cfg_init

leg_facts

leg=build
echo "Building loupe and wsprobe."
if ! (cd "$repo" && GOPROXY=off go build -o "$run/bin/loupe" ./cmd/loupe && GOPROXY=off go build -o "$run/bin/wsprobe" ./cmd/wsprobe) >"$run/logs/build.log" 2>&1; then
	row U7 "build loupe and wsprobe" FAIL "go build failed with the module cache only; run go mod download once and try again"
	exit 1
fi
row U7 "build loupe and wsprobe" OK "go build"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 \
	-subj /CN=127.0.0.1 -addext subjectAltName=IP:127.0.0.1 \
	-keyout "$st/tls.key" -out "$st/tls.crt" >"$run/logs/openssl.log" 2>&1 || die "openssl could not make a certificate"
synthetic=""
command -v ffmpeg >/dev/null && synthetic=-synthetic
leg=spare
if ! start_spare; then
	row U7 "spare loupe on 127.0.0.1:$PORT" FAIL "no /healthz 200 in 60 s"
	exit 1
fi
row U7 "spare loupe on 127.0.0.1:$PORT" OK "answers /healthz over TLS"

[ "$want_phone" = 1 ] && leg_phone
[ "$want_avd" = 1 ] && leg_avd
[ "$want_inhibit" = 1 ] && leg_inhibit
[ "$want_unit" = 1 ] && leg_unit
[ "$want_sleep" = 1 ] && leg_sleep
[ -n "$soak_hours" ] && leg_soak
[ "$want_feel" = 1 ] && leg_feel
leg="done"
