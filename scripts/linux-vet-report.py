#!/usr/bin/env python3
"""Redaction, report rendering and small helpers for scripts/linux-vet.sh.

  redact SECRETS IN OUT   write IN to OUT with secrets and identifiers replaced
  check SECRETS FILE      exit 1 if FILE still holds anything redact would change
  render DIR              write DIR/report.raw.md from DIR's meta, facts, rows, feel
  soak FILE               summarize soak.jsonl as check<TAB>result<TAB>detail lines
  boottime                seconds spent suspended since boot (Linux)
  ihdr PNG                a PNG's size as WxH

SECRETS is a TSV of kind<TAB>value: host, user, home, name, email, token,
tailnet, serial, avd. Run it with python3 -I so nothing next to it is imported.
"""
import json
import re
import sys
import time

MARKER = "<!-- linux-vet v1 -->"
LIMIT = 64000

# Values too common to be identifying, and too common to replace without
# wrecking the report. A host called "ubuntu" stays "ubuntu".
GENERIC = set("""
localhost ubuntu debian fedora arch nixos linux android root user admin loupe
runner dev kvm test guest pi home host desktop laptop server pc vm emulator
phone device gnome kde systemd sleep idle none unknown default docker qemu token
name redacted tailnet email mac ip hex long adb-mdns
""".split())

LABELS = {
    "home": "~",
    "host": "[host]",
    "user": "[user]",
    "name": "[name]",
    "token": "[token]",
    "tailnet": "[tailnet-name]",
    "email": "[email]",
}

# Kinds whose values must not appear anywhere after redaction, even inside a
# longer word, once they are 6 characters or longer.
STRICT = {"token", "tailnet", "serial", "home", "host", "user", "name", "email", "avd"}

H = r"[0-9A-Fa-f]{1,4}"
V6 = (r"(?:(?:%s:){7}%s|(?:%s:){1,7}:(?:%s(?::%s){0,6})?|::%s(?::%s){0,6})"
      % (H, H, H, H, H, H, H))


def _ipv4(m):
    ip = m.group(1)
    parts = [int(p) for p in ip.split(".")]
    if any(p > 255 for p in parts):
        return ip
    if parts[0] == 127 or ip == "0.0.0.0":
        return ip
    return "[ip]"


def _ipv6(m):
    ip = m.group(1)
    if ip in ("::1", "::"):
        return ip
    return "[ip]"


PATTERNS = [
    (re.compile(r"[A-Za-z0-9._%+-]+(?:@|&#64;)[A-Za-z0-9.-]+\.[A-Za-z]{2,}"), "[email]"),
    (re.compile(r"(?<![A-Za-z0-9-])[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.ts\.net\b"), "[tailnet-name]"),
    (re.compile(r"adb-[A-Za-z0-9-]+\._adb-tls-(?:connect|pairing)\._tcp\.?"), "[adb-mdns]"),
    (re.compile(r"(?<![0-9A-Fa-f:-])(?:[0-9A-Fa-f]{2}[:-]){5}[0-9A-Fa-f]{2}(?![0-9A-Fa-f:-])"), "[mac]"),
    (re.compile(r"(?<![\d.])(\d{1,3}(?:\.\d{1,3}){3})(?!\d)(?!\.\d)"), _ipv4),
    (re.compile(r"(?<![0-9A-Za-z:.])(%s)(?![0-9A-Za-z:])" % V6), _ipv6),
    (re.compile(r"(?i)token=[^\s&\"'|]+"), "token=[token]"),
    (re.compile(r"Bearer\s+\S+"), "Bearer [token]"),
    (re.compile(r"(?<![0-9A-Fa-f])[0-9A-Fa-f]{32,}(?![0-9A-Fa-f])"), "[hex]"),
    (re.compile(r"(?<![A-Za-z0-9_-])[A-Za-z0-9_-]{40,}(?![A-Za-z0-9_-])"), "[long]"),
    (re.compile(r"/home/(?!\[user\])[^/\s|]+"), "/home/[user]"),
    (re.compile(r"/Users/(?!\[user\])[^/\s|]+"), "/Users/[user]"),
]


def load_secrets(path):
    """Return [(kind, value, label)], longest value first."""
    rows = []
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            for line in f:
                line = line.rstrip("\n")
                if "\t" not in line:
                    continue
                kind, val = line.split("\t", 1)
                val = val.strip()
                if kind == "tailnet":
                    val = val.rstrip(".")
                if kind == "home":
                    val = val.rstrip("/")
                if len(val) < 3 or val.lower() in GENERIC:
                    continue
                if kind == "serial" and re.fullmatch(r"emulator-\d+", val):
                    continue
                rows.append((kind, val))
    except FileNotFoundError:
        pass
    seen = {}
    counters = {"serial": 0, "avd": 0}
    out = []
    for kind, val in rows:
        key = val.lower()
        if key in seen:
            continue
        if kind == "serial":
            counters["serial"] += 1
            label = "phone-%d" % counters["serial"]
        elif kind == "avd":
            counters["avd"] += 1
            label = "avd-%d" % counters["avd"]
        else:
            label = LABELS.get(kind, "[redacted]")
        seen[key] = True
        out.append((kind, val, label))
    out.sort(key=lambda r: -len(r[1]))
    return out


def redact(text, secrets):
    for _kind, val, label in secrets:
        rx = re.compile(r"(?<![A-Za-z0-9])" + re.escape(val) + r"(?![A-Za-z0-9])", re.IGNORECASE)
        text = rx.sub(lambda _m, label=label: label, text)
    for rx, rep in PATTERNS:
        text = rx.sub(rep, text)
    # A bare @name in a GitHub comment notifies that account.
    text = text.replace("@", "&#64;")
    return text


def read(path):
    with open(path, encoding="utf-8", errors="replace") as f:
        return f.read()


def cmd_redact(secrets_path, src, dst):
    text = redact(read(src), load_secrets(secrets_path))
    with open(dst, "w", encoding="utf-8") as f:
        f.write(text)
    return 0


def cmd_check(secrets_path, path):
    secrets = load_secrets(secrets_path)
    text = read(path)
    bad = []
    lines = text.split("\n")
    for i, line in enumerate(lines, 1):
        if redact(line, secrets) != line:
            bad.append("line %d: holds something redaction replaces" % i)
    low = [l.lower() for l in lines]
    for kind, val, _label in secrets:
        if kind not in STRICT or len(val) < 6:
            continue
        v = val.lower()
        for i, line in enumerate(low, 1):
            if v in line:
                bad.append("line %d: holds a %s value" % (i, kind))
    for b in bad[:20]:
        print(b, file=sys.stderr)
    return 1 if bad else 0


def tsv(path, ncols):
    rows = []
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            for line in f:
                line = line.rstrip("\n")
                if not line:
                    continue
                parts = line.split("\t")
                parts += [""] * (ncols - len(parts))
                rows.append(parts[:ncols - 1] + ["\t".join(parts[ncols - 1:])])
    except FileNotFoundError:
        pass
    return rows


def cell(s):
    s = s.replace("\\", "\\\\").replace("|", "\\|").replace("<", "&lt;")
    return s.replace("\n", " ").strip() or " "


UNKNOWNS = [
    ("U1", "USB phone", ""),
    ("U2", "AVD and GPU mode", ""),
    ("U3", "Sleep lock under polkit", ""),
    ("U4", "systemd user unit", "--unit"),
    ("U5", "Tailscale certificate", "--unit"),
    ("U6", "Soak", "--soak HOURS"),
    ("U7", "Machine and build", ""),
    ("U8", "How it feels", "--feel"),
    ("U9", "Idle sleep", "--sleep"),
]


def cmd_render(d):
    meta = dict((k, v) for k, v in tsv(d + "/meta.tsv", 2))
    facts = tsv(d + "/facts.tsv", 2)
    rows = tsv(d + "/rows.tsv", 4)
    feel = tsv(d + "/feel.tsv", 2)

    out = [MARKER, "### linux-vet report", ""]
    head = [
        ("loupe", "`%s` on `%s`, %s uncommitted file(s)" % (
            meta.get("sha", "?"), meta.get("branch", "?"), meta.get("dirty", "?"))),
        ("flags", "`%s`" % (meta.get("flags") or "(none)")),
        ("started", "%s, ran %s" % (meta.get("started", "?"), meta.get("duration", "?"))),
        ("status", meta.get("status", "?")),
    ]
    out += ["| | |", "| --- | --- |"]
    out += ["| %s | %s |" % (k, cell(v)) for k, v in head]
    out += ["", "Every leg ran against a spare loupe on 127.0.0.1:18997 with its own token and "
            "config, apart from the unit leg, which used :18456. Details are counts, sizes, "
            "timings and versions; names, addresses and serials are replaced.", ""]

    counts = {}
    for u, _c, r, _d in rows:
        counts.setdefault(u, {}).setdefault(r, 0)
        counts[u][r] += 1
    out += ["| | Question | OK | FAIL | INFO | SKIP |", "| --- | --- | --- | --- | --- | --- |"]
    for u, title, flag in UNKNOWNS:
        c = counts.get(u)
        if not c:
            note = "not run (pass %s)" % flag if flag else "not run"
            out.append("| %s | %s | %s | | | |" % (u, title, note))
            continue
        out.append("| %s | %s | %s | %s | %s | %s |" % (
            u, title, c.get("OK", ""), c.get("FAIL", ""), c.get("INFO", ""), c.get("SKIP", "")))
    out.append("")

    if rows:
        order = dict((u, i) for i, (u, _t, _f) in enumerate(UNKNOWNS))
        ranked = sorted(enumerate(rows), key=lambda e: (order.get(e[1][0], 99), e[0]))
        out += ["| | Check | Result | Detail |", "| --- | --- | --- | --- |"]
        body = ["| %s | %s | %s | %s |" % (u, cell(c), r, cell(dt)) for _i, (u, c, r, dt) in ranked]
        out += body
        out.append("")

    if feel:
        out += ["| Question | Answer |", "| --- | --- |"]
        out += ["| %s | %s |" % (cell(q), cell(a)) for q, a in feel]
        out.append("")

    if facts:
        out += ["<details><summary>Machine facts</summary>", "", "| Fact | Value |", "| --- | --- |"]
        out += ["| %s | %s |" % (cell(k), cell(v)) for k, v in facts]
        out += ["", "</details>", ""]

    text = "\n".join(out)
    if len(text) > LIMIT:
        cut = text[:LIMIT]
        cut = cut[:cut.rfind("\n")]
        text = cut + "\n\n(cut at %d characters; the full report is in the run folder)\n" % LIMIT
    with open(d + "/report.raw.md", "w", encoding="utf-8") as f:
        f.write(text)
    return 0


def _pct(vals, q):
    if not vals:
        return None
    vals = sorted(vals)
    return vals[min(len(vals) - 1, int(round(q * (len(vals) - 1))))]


def cmd_soak(path):
    samples, cycles = [], []
    try:
        with open(path, encoding="utf-8", errors="replace") as f:
            for line in f:
                try:
                    rec = json.loads(line)
                except ValueError:
                    continue
                if rec.get("kind") == "sample":
                    samples.append(rec)
                elif rec.get("kind") == "cycle":
                    cycles.append(rec)
    except FileNotFoundError:
        return 0
    rows = []
    if samples:
        span = (samples[-1].get("t", 0) - samples[0].get("t", 0)) / 3600.0
        rows.append(("samples", "INFO", "%d over %.1f h" % (len(samples), span)))
        for key, unit, div in (("rss", "MB", 1024.0), ("fds", "", 1), ("thr", "", 1)):
            vals = [s.get(key) for s in samples if isinstance(s.get(key), (int, float))]
            if vals:
                fmt = (lambda v: "%.0f %s" % (v / div, unit)) if unit else (lambda v: "%d" % v)
                rows.append(("loupe %s first, last, max" % {"rss": "RSS", "fds": "open files", "thr": "threads"}[key],
                             "INFO", "%s, %s, %s" % (fmt(vals[0]), fmt(vals[-1]), fmt(max(vals)))))
        bad = [s for s in samples if str(s.get("healthz")) != "200"]
        rows.append(("/healthz misses", "FAIL" if bad else "OK", "%d of %d samples" % (len(bad), len(samples))))
    for tgt in ("avd", "phone"):
        cs = [c for c in cycles if c.get("target") == tgt]
        if not cs:
            continue
        ok = [c for c in cs if c.get("ok")]
        detail = "%d of %d worked" % (len(ok), len(cs))
        boots = [c["boot_s"] for c in ok if isinstance(c.get("boot_s"), (int, float))]
        fps = [c["fps"] for c in ok if isinstance(c.get("fps"), (int, float))]
        if boots:
            detail += "; boot median %d s, max %d s" % (_pct(boots, 0.5), max(boots))
        if fps:
            detail += "; fps p50 median %.0f, min %.0f" % (_pct(fps, 0.5), min(fps))
        errs = sorted(set(c.get("err", "") for c in cs if not c.get("ok") and c.get("err")))
        if errs:
            detail += "; failures: " + ", ".join(errs[:4])
        rows.append(("%s cycles" % tgt, "OK" if len(ok) == len(cs) else "FAIL", detail))
    for c, r, d in rows:
        print("%s\t%s\t%s" % (c, r, d))
    return 0


def cmd_boottime():
    b = time.clock_gettime(time.CLOCK_BOOTTIME)
    m = time.clock_gettime(time.CLOCK_MONOTONIC)
    print("%.1f" % (b - m))
    return 0


def cmd_ihdr(path):
    try:
        with open(path, "rb") as f:
            head = f.read(24)
    except OSError:
        return 1
    if len(head) < 24 or head[:8] != b"\x89PNG\r\n\x1a\n":
        return 1
    print("%dx%d" % (int.from_bytes(head[16:20], "big"), int.from_bytes(head[20:24], "big")))
    return 0


def main(argv):
    if len(argv) < 2:
        print(__doc__, file=sys.stderr)
        return 2
    mode, args = argv[1], argv[2:]
    table = {
        "redact": (cmd_redact, 3),
        "check": (cmd_check, 2),
        "render": (cmd_render, 1),
        "soak": (cmd_soak, 1),
        "boottime": (cmd_boottime, 0),
        "ihdr": (cmd_ihdr, 1),
    }
    if mode not in table or len(args) != table[mode][1]:
        print(__doc__, file=sys.stderr)
        return 2
    return table[mode][0](*args)


if __name__ == "__main__":
    sys.exit(main(sys.argv))
