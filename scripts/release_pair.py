#!/usr/bin/env python3
"""Plan and check the Loupe.zip and appcast.xml pair a loupe release carries.

Loupe.app reads releases/latest/download/appcast.xml, so whichever release is
the latest must carry a signed pair once any release has one. A tag that ships
no Loupe.app gets the previous pair, byte for byte, before it becomes the
latest. The appcast's enclosure names the versioned download
(/download/vX.Y.Z/Loupe.zip), so a carried feed still installs from the
release that built it.

    release_pair.py plan  --tag vX.Y.Z --releases releases.json [--latest vA.B.C]
    release_pair.py check --zip Loupe.zip --appcast appcast.xml
                          --release-url URL --feed URL --public-key KEY
                          [--version X.Y.Z] [--releases releases.json]
    release_pair.py version --zip Loupe.zip

plan prints one line, "<action> <tag or ->", and exits 0, or prints
"fail <code>" and exits 1. Actions:

    own        the tag's release has both files: check them, then mark it
    carry      copy the pair from the named release, check it, then mark it
    bootstrap  no release has either file: mark it the latest without a pair
    skip       leave the latest alone (prerelease, or older than the latest)

check exits 0 when the zip's Info.plist names the feed, key and version, the
appcast is a signed feed, the appcast has exactly one item for that version
and none newer, its enclosure points at /download/v<version>/Loupe.zip with
the zip's length, and its sparkle:edSignature verifies against the public key.
With --releases it also requires that release v<version> holds a Loupe.zip of
that length, so the enclosure resolves. Output names fixed codes only.

A signed feed ends in the block Sparkle's sign_update appends:

    <!-- sparkle-signatures:
    edSignature: <base64 Ed25519 signature>
    length: <byte count>
    -->

Loupe.app sets SURequireSignedFeed, so Sparkle 2.10.1 refuses the feed unless
that signature verifies over every byte before the block
(SPUExtractSignedFeed.m, SUAppcastDriver.m). check holds the block to the
exact form sign_update writes, at the end of the file, once, and requires
length to equal the byte count it covers; items are read from those signed
bytes only.

check needs the cryptography package (scripts/release-requirements.txt, in
the venv `make release-venv` builds); plan and version do not.
"""

import argparse
import base64
import json
import plistlib
import re
import sys
import xml.etree.ElementTree as ET
import zipfile
from pathlib import Path

SPARKLE = "http://www.andymatuschak.org/xml-namespaces/sparkle"
BUNDLE_ID = "dev.bmcreations.loupe.app"
PLIST_IN_ZIP = "Loupe.app/Contents/Info.plist"
PAIR = ("Loupe.zip", "appcast.xml")
RELEASE_TAG = re.compile(r"v(\d+)\.(\d+)\.(\d+)")


class Fail(Exception):
    def __init__(self, code):
        super().__init__(code)
        self.code = code


def version_key(text):
    m = re.fullmatch(r"(\d+)\.(\d+)\.(\d+)", text or "")
    if not m:
        raise Fail("bad-version")
    return tuple(int(p) for p in m.groups())


def tag_key(tag):
    m = RELEASE_TAG.fullmatch(tag or "")
    return tuple(int(p) for p in m.groups()) if m else None


# ---------------------------------------------------------------- plan


def pair_assets(release):
    names = {a.get("name") for a in release.get("assets", [])}
    return [n for n in PAIR if n in names]


def plan(tag, releases, latest=None):
    """Returns (action, source tag or None). Raises Fail(code)."""
    key = tag_key(tag)
    if key is None:
        return "skip", None
    own = next((r for r in releases if r.get("tag_name") == tag), None)
    if own is None or own.get("draft"):
        raise Fail("no-release")
    if own.get("prerelease"):
        return "skip", None
    if latest:
        latest_key = tag_key(latest)
        if latest_key is not None and latest_key > key:
            return "skip", None
    have = pair_assets(own)
    if len(have) == 2:
        return "own", tag
    if have:
        raise Fail("half-pair-own")
    older = [
        r for r in releases
        if not r.get("draft") and not r.get("prerelease")
        and tag_key(r.get("tag_name")) is not None
        and tag_key(r.get("tag_name")) < key
        and pair_assets(r)
    ]
    if not older:
        return "bootstrap", None
    source = max(older, key=lambda r: tag_key(r["tag_name"]))
    if len(pair_assets(source)) != 2:
        raise Fail("half-pair-source")
    return "carry", source["tag_name"]


# ---------------------------------------------------------------- check


def zip_facts(path):
    try:
        with zipfile.ZipFile(path) as z:
            info = plistlib.loads(z.read(PLIST_IN_ZIP))
    except (OSError, KeyError, zipfile.BadZipFile, plistlib.InvalidFileException, ValueError):
        raise Fail("zip-unreadable")
    return info


# The prefix SPUExtractAppcastContent searches for, and the whole block
# common_cli/Signing.swift's signAppcast appends after it.
FEED_PREFIX = b"<!-- sparkle-signatures:\n"
FEED_FOOTER = re.compile(
    rb"<!-- sparkle-signatures:\nedSignature: ([A-Za-z0-9+/]+={0,2})\nlength: ([0-9]+)\n-->\n")


def feed_content(data, public_key):
    """The signed bytes of a Sparkle feed: data before its signature block.

    Raises Fail when the block is missing (feed-unsigned), not in sign_update's
    exact form (feed-footer-malformed), covers a different byte count
    (feed-length-mismatch) or does not verify against public_key
    (feed-signature-mismatch)."""
    at = data.rfind(FEED_PREFIX)
    if at < 0:
        raise Fail("feed-unsigned")
    if data.count(FEED_PREFIX) != 1:
        raise Fail("feed-footer-malformed")
    content, footer = data[:at], data[at:]
    m = FEED_FOOTER.fullmatch(footer)
    if not m:
        raise Fail("feed-footer-malformed")
    try:
        signature = base64.b64decode(m.group(1), validate=True)
    except ValueError:
        raise Fail("feed-footer-malformed")
    if len(signature) != 64:
        raise Fail("feed-footer-malformed")
    if int(m.group(2)) != len(content):
        raise Fail("feed-length-mismatch")
    try:
        key_bytes = base64.b64decode(public_key, validate=True)
    except ValueError:
        raise Fail("signature-undecodable")
    if not ed25519_verify(key_bytes, content, signature):
        raise Fail("feed-signature-mismatch")
    return content


def appcast_items(path, public_key):
    try:
        data = Path(path).read_bytes()
    except OSError:
        raise Fail("appcast-unreadable")
    try:
        root = ET.fromstring(feed_content(data, public_key))
    except ET.ParseError:
        raise Fail("appcast-unreadable")
    out = []
    for item in root.iter("item"):
        v = item.find(f"{{{SPARKLE}}}version")
        out.append(((v.text or "").strip() if v is not None else "", item))
    return out


def check(zip_path, appcast_path, release_url, feed, public_key, version=None, releases=None):
    info = zip_facts(zip_path)
    if info.get("CFBundleIdentifier") != BUNDLE_ID:
        raise Fail("zip-not-loupe-app")
    zip_version = info.get("CFBundleVersion")
    if version is not None and zip_version != version:
        raise Fail("zip-version-mismatch")
    if info.get("CFBundleShortVersionString") != zip_version:
        raise Fail("zip-short-version-mismatch")
    if info.get("SUFeedURL") != feed:
        raise Fail("zip-feed-mismatch")
    if info.get("SUPublicEDKey") != public_key:
        raise Fail("zip-key-mismatch")
    try:
        want = version_key(zip_version)
    except Fail:
        raise Fail("zip-version-missing")

    items = appcast_items(appcast_path, public_key)
    mine = [item for v, item in items if v == zip_version]
    if len(mine) != 1:
        raise Fail("appcast-item-count")
    for v, _ in items:
        try:
            k = version_key(v)
        except Fail:
            raise Fail("appcast-bad-item-version")
        if k > want:
            raise Fail("appcast-newer-item")
    enclosure = mine[0].find("enclosure")
    if enclosure is None:
        raise Fail("appcast-no-enclosure")
    if enclosure.get("url") != f"{release_url}/download/v{zip_version}/Loupe.zip":
        raise Fail("enclosure-url-mismatch")
    data = Path(zip_path).read_bytes()
    if enclosure.get("length") != str(len(data)):
        raise Fail("enclosure-length-mismatch")
    signature = enclosure.get(f"{{{SPARKLE}}}edSignature")
    if not signature:
        raise Fail("enclosure-unsigned")
    try:
        key_bytes = base64.b64decode(public_key, validate=True)
        sig_bytes = base64.b64decode(signature, validate=True)
    except ValueError:
        raise Fail("signature-undecodable")
    if not ed25519_verify(key_bytes, data, sig_bytes):
        raise Fail("signature-mismatch")

    if releases is not None:
        origin = next((r for r in releases if r.get("tag_name") == f"v{zip_version}"), None)
        if origin is None or origin.get("draft"):
            raise Fail("enclosure-release-missing")
        asset = next((a for a in origin.get("assets", []) if a.get("name") == "Loupe.zip"), None)
        if asset is None:
            raise Fail("enclosure-asset-missing")
        if asset.get("size") != len(data):
            raise Fail("enclosure-asset-size-mismatch")
    return zip_version


# ---------------------------------------------------------------- Ed25519
# Verification needs only the public key, so CI can check a carried pair
# without the private key. The cryptography package does the arithmetic; it
# comes from scripts/release-requirements.txt (make release-venv). Without it
# check fails with crypto-unavailable rather than passing unchecked.


def ed25519_verify(public, msg, signature):
    """True when signature is public's Ed25519 signature of msg.

    Raises Fail("crypto-unavailable") when the cryptography package is
    missing. A key or signature of the wrong length, or a key that is not a
    curve point, is a mismatch."""
    try:
        from cryptography.exceptions import InvalidSignature
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    except ImportError:
        raise Fail("crypto-unavailable")
    if len(public) != 32 or len(signature) != 64:
        return False
    try:
        key = Ed25519PublicKey.from_public_bytes(public)
    except ValueError:
        return False
    try:
        key.verify(signature, msg)
    except InvalidSignature:
        return False
    return True


# ---------------------------------------------------------------- CLI


def load_releases(path):
    try:
        with open(path, encoding="utf-8") as f:
            data = json.load(f)
    except (OSError, ValueError):
        raise Fail("releases-unreadable")
    if not isinstance(data, list):
        raise Fail("releases-unreadable")
    return data


def main(argv=None):
    parser = argparse.ArgumentParser(prog="release_pair.py")
    sub = parser.add_subparsers(dest="cmd", required=True)
    p = sub.add_parser("plan")
    p.add_argument("--tag", required=True)
    p.add_argument("--releases", required=True)
    p.add_argument("--latest", default="")
    c = sub.add_parser("check")
    c.add_argument("--zip", required=True)
    c.add_argument("--appcast", required=True)
    c.add_argument("--release-url", required=True)
    c.add_argument("--feed", required=True)
    c.add_argument("--public-key", required=True)
    c.add_argument("--version")
    c.add_argument("--releases")
    z = sub.add_parser("version")
    z.add_argument("--zip", required=True)
    args = parser.parse_args(argv)
    try:
        if args.cmd == "version":
            v = zip_facts(args.zip).get("CFBundleVersion")
            if not isinstance(v, str):
                raise Fail("zip-version-missing")
            print(v)
        elif args.cmd == "plan":
            action, source = plan(args.tag, load_releases(args.releases), args.latest or None)
            print(f"{action} {source or '-'}")
        else:
            releases = load_releases(args.releases) if args.releases else None
            v = check(args.zip, args.appcast, args.release_url, args.feed,
                      args.public_key, args.version, releases)
            print(f"ok {v}")
    except Fail as f:
        print(f"fail {f.code}")
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
