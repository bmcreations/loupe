#!/usr/bin/env python3
"""A gh stand-in for the release script tests: never touches GitHub.

State lives in $FAKE_GH:
    releases.json      [{"tag_name", "draft", "prerelease"}], newest first
    assets/<tag>/<f>   each release's files
    latest             the latest release's tag, if any
    calls.log          one line per call

FAKE_GH_CORRUPT=1 makes an upload store one extra byte, as a bad copy would.
Covers only the calls release-promote.sh and release-publish.sh make.
"""

import json
import os
import shutil
import sys
from pathlib import Path

ROOT = os.environ["FAKE_GH"]


def die(msg):
    print(f"fake-gh: {msg}", file=sys.stderr)
    sys.exit(1)


def releases():
    with open(os.path.join(ROOT, "releases.json")) as f:
        out = json.load(f)
    for r in out:
        d = os.path.join(ROOT, "assets", r["tag_name"])
        names = sorted(os.listdir(d)) if os.path.isdir(d) else []
        r["assets"] = [{"name": n, "size": os.path.getsize(os.path.join(d, n))} for n in names]
    return out


def opt(args, name):
    vals = [args[i + 1] for i, a in enumerate(args) if a == name]
    return vals


def latest():
    p = os.path.join(ROOT, "latest")
    return Path(p).read_text().strip() if os.path.exists(p) else ""


def main(args):
    with open(os.path.join(ROOT, "calls.log"), "a") as log:
        log.write(" ".join(args) + "\n")
    if args[:1] == ["api"]:
        path = args[1]
        if path.endswith("/releases/latest"):
            tag = latest()
            if not tag:
                die("HTTP 404: Not Found")
            print(tag)
        elif "/releases?" in path:
            print(json.dumps(releases()))
        else:
            die(f"unknown api path {path}")
        return
    if args[:2] == ["release", "download"]:
        tag, dest = args[2], opt(args, "-D")[0]
        os.makedirs(dest, exist_ok=True)
        for name in opt(args, "-p"):
            src = os.path.join(ROOT, "assets", tag, name)
            if not os.path.exists(src):
                die(f"no asset {name} on {tag}")
            if os.path.exists(os.path.join(dest, name)):
                die(f"{name} already exists")
            shutil.copyfile(src, os.path.join(dest, name))
        return
    if args[:2] == ["release", "upload"]:
        tag = args[2]
        clobber = "--clobber" in args
        files = [a for a in args[3:] if not a.startswith("-") and a not in opt(args, "-R")]
        d = os.path.join(ROOT, "assets", tag)
        os.makedirs(d, exist_ok=True)
        for f in files:
            dst = os.path.join(d, os.path.basename(f))
            if os.path.exists(dst) and not clobber:
                die(f"asset {os.path.basename(f)} already exists")
            data = Path(f).read_bytes()
            if os.environ.get("FAKE_GH_CORRUPT") == "1":
                data += b"x"
            Path(dst).write_bytes(data)
        return
    if args[:2] == ["release", "edit"] and "--latest" in args:
        Path(os.path.join(ROOT, "latest")).write_text(args[2] + "\n")
        return
    if args[:2] == ["release", "view"]:
        r = next((r for r in releases() if r["tag_name"] == args[2]), None)
        if r is None:
            die("release not found")
        for a in r["assets"]:
            print(a["name"])
        return
    die(f"unsupported call: {' '.join(args)}")


if __name__ == "__main__":
    main(sys.argv[1:])
