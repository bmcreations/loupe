"""Fixtures for scripts/release_pair.py, release-promote.sh and
release-publish.sh. A stub gh (fake_gh.py) stands in for GitHub, and a test
key signs the fixtures: nothing here reads the release key or publishes.

Signing lives here, not in release_pair.py, which only verifies. Both use the
cryptography package; run through `make release-test`, which installs it
into .build/release-venv and passes that python3 to the scripts.

sparkle_signed_feed.xml was signed by Sparkle 2.10.1's own sign_update
(`sign_update -f <key file>`) with SECRET below as the key file's seed, so
the footer format and the signed bytes are Sparkle's, not this file's."""

import base64
import json
import os
import plistlib
import re
import subprocess
import sys
import tempfile
import unittest
import zipfile
from pathlib import Path
from unittest import mock

from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS = os.path.dirname(HERE)
REPO_ROOT = os.path.dirname(SCRIPTS)
sys.path.insert(0, SCRIPTS)
import release_pair as rp  # noqa: E402

URL = "https://github.com/example/loupe/releases"
FEED = URL + "/latest/download/appcast.xml"


def fixture_sign(seed, msg):
    """(public key, signature) for a throwaway 32-byte seed. Tests only."""
    key = Ed25519PrivateKey.from_private_bytes(seed)
    return key.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw), key.sign(msg)


SECRET = bytes(range(32))
PUBLIC = fixture_sign(SECRET, b"")[0]
KEY = base64.b64encode(PUBLIC).decode()
OTHER_SECRET = bytes(32)
OTHER_KEY = base64.b64encode(fixture_sign(OTHER_SECRET, b"")[0]).decode()
# Ed25519's group order: S + L verifies under a check that skips S < L.
L = 2**252 + 27742317777372353535851937790883648493


def make_zip(path, version, feed=FEED, key=KEY, bundle=rp.BUNDLE_ID):
    info = {"CFBundleIdentifier": bundle, "CFBundleVersion": version,
            "CFBundleShortVersionString": version, "SUFeedURL": feed, "SUPublicEDKey": key}
    with zipfile.ZipFile(path, "w") as z:
        z.writestr(rp.PLIST_IN_ZIP, plistlib.dumps(info))
        z.writestr("Loupe.app/Contents/MacOS/Loupe", f"loupe {version}".encode() * 64)


def item(version, url=None, length=None, signature=None):
    url = url or f"{URL}/download/v{version}/Loupe.zip"
    sig = f' sparkle:edSignature="{signature}"' if signature else ""
    return (f"<item><title>{version}</title><sparkle:version>{version}</sparkle:version>"
            f"<sparkle:shortVersionString>{version}</sparkle:shortVersionString>"
            f'<enclosure url="{url}" length="{length}" type="application/octet-stream"{sig}/></item>')


def footer(content, secret=SECRET):
    """The block Sparkle's signAppcast (common_cli/Signing.swift) appends."""
    sig = base64.b64encode(fixture_sign(secret, content)[1]).decode()
    return f"<!-- sparkle-signatures:\nedSignature: {sig}\nlength: {len(content)}\n-->\n".encode()


def signed_feed(content, secret=SECRET):
    return content + footer(content, secret)


# Sparkle's SPUExtractAppcastContent looks for this exact prefix.
SIGNATURES = b"<!-- sparkle-signatures:\n"


def feed_body(data):
    """data without its footer, as Sparkle's SPUExtractAppcastContent splits it."""
    i = data.rfind(SIGNATURES)
    return data if i < 0 else data[:i]


def resign_feed(path, secret=SECRET):
    """Re-sign the appcast at path after a test edits it."""
    Path(path).write_bytes(signed_feed(feed_body(Path(path).read_bytes()), secret))


def make_appcast(path, items, secret=SECRET):
    content = ('<?xml version="1.0" encoding="utf-8"?>\n'
               '<rss version="2.0" xmlns:sparkle="http://www.andymatuschak.org/xml-namespaces/sparkle">'
               "<channel><title>Loupe</title>" + "".join(items) + "</channel></rss>\n").encode()
    Path(path).write_bytes(signed_feed(content, secret))


def make_pair(d, version, older=(), feed_secret=SECRET, **zip_kw):
    """A signed pair for version in d, with items for older versions."""
    os.makedirs(d, exist_ok=True)
    z = os.path.join(d, "Loupe.zip")
    make_zip(z, version, **zip_kw)
    data = Path(z).read_bytes()
    sig = base64.b64encode(fixture_sign(SECRET, data)[1]).decode()
    items = [item(version, length=len(data), signature=sig)]
    items += [item(v, length=1, signature="AAAA") for v in older]
    make_appcast(os.path.join(d, "appcast.xml"), items, feed_secret)
    return z, os.path.join(d, "appcast.xml")


def release(tag, assets=(), draft=False, prerelease=False, sizes=None):
    sizes = sizes or {}
    return {"tag_name": tag, "draft": draft, "prerelease": prerelease,
            "assets": [{"name": n, "size": sizes.get(n, 1)} for n in assets]}


class Ed25519Tests(unittest.TestCase):
    # RFC 8032, 7.1, TEST 1.
    SK = bytes.fromhex("9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60")
    PK = bytes.fromhex("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a")
    SIG = bytes.fromhex("e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b")
    # Made by Go's crypto/ed25519 from a throwaway seed (sha256 of
    # "loupe release_pair test vector"), not by the code under test.
    GO_PK = bytes.fromhex("cd5982b2899ba6f611d185bf43a837688e3790fff2cc1c44b496da57cce2f486")
    GO_MSG = bytes.fromhex("4c6f7570652e7a6970207465737420766563746f723a206e6f7420612072656c65617365")
    GO_SIG = bytes.fromhex("216b8ab08dc80ec7f492256159de4f182d916666e5eec3ab39968b3c6bfe2f36b82cd322509d4ac3c2b3ee7774dc52af3995c2b30fc0a074189e0337701edc0d")

    def test_rfc8032_vector(self):
        self.assertEqual(fixture_sign(self.SK, b""), (self.PK, self.SIG))
        self.assertTrue(rp.ed25519_verify(self.PK, b"", self.SIG))

    def test_independent_vector(self):
        self.assertTrue(rp.ed25519_verify(self.GO_PK, self.GO_MSG, self.GO_SIG))
        self.assertFalse(rp.ed25519_verify(self.GO_PK, self.GO_MSG + b"!", self.GO_SIG))
        self.assertFalse(rp.ed25519_verify(self.PK, self.GO_MSG, self.GO_SIG))

    def test_rejects_changed_message_or_signature(self):
        self.assertFalse(rp.ed25519_verify(self.PK, b"x", self.SIG))
        bad = bytearray(self.SIG)
        bad[5] ^= 1
        self.assertFalse(rp.ed25519_verify(self.PK, b"", bytes(bad)))

    def test_rejects_wrong_lengths(self):
        self.assertFalse(rp.ed25519_verify(self.PK, b"", self.SIG[:63]))
        self.assertFalse(rp.ed25519_verify(self.PK, b"", self.SIG + b"\0"))
        self.assertFalse(rp.ed25519_verify(self.PK[:31], b"", self.SIG))
        self.assertFalse(rp.ed25519_verify(b"", b"", b""))

    def test_rejects_malleated_s(self):
        s = int.from_bytes(self.SIG[32:], "little") + L
        self.assertLess(s, 2**256)
        self.assertFalse(rp.ed25519_verify(self.PK, b"", self.SIG[:32] + s.to_bytes(32, "little")))

    def test_rejects_key_off_the_curve(self):
        # y = 2 has no x on edwards25519.
        self.assertFalse(rp.ed25519_verify((2).to_bytes(32, "little"), b"", self.SIG))

    def test_missing_library_fails_closed(self):
        hidden = {k: None for k in list(sys.modules) if k == "cryptography" or k.startswith("cryptography.")}
        with mock.patch.dict(sys.modules, hidden):
            with self.assertRaises(rp.Fail) as c:
                rp.ed25519_verify(self.PK, b"", self.SIG)
        self.assertEqual(c.exception.code, "crypto-unavailable")


class PlanTests(unittest.TestCase):
    PAIR = ("Loupe.zip", "appcast.xml")

    def test_own_pair(self):
        rs = [release("v0.13.0", self.PAIR), release("v0.12.0", self.PAIR)]
        self.assertEqual(rp.plan("v0.13.0", rs, "v0.12.0"), ("own", "v0.13.0"))

    def test_cli_only_tag_carries_the_previous_pair(self):
        rs = [release("v0.13.0", ["checksums.txt"]), release("v0.12.0", self.PAIR)]
        self.assertEqual(rp.plan("v0.13.0", rs, "v0.12.0"), ("carry", "v0.12.0"))

    def test_carries_from_a_tag_that_was_itself_carried(self):
        rs = [release("v0.14.0"), release("v0.13.0", self.PAIR), release("v0.12.0", self.PAIR)]
        self.assertEqual(rp.plan("v0.14.0", rs, "v0.13.0"), ("carry", "v0.13.0"))

    def test_bootstrap_when_no_release_has_a_pair(self):
        rs = [release("v0.13.0"), release("v0.12.0", ["checksums.txt"])]
        self.assertEqual(rp.plan("v0.13.0", rs, "v0.12.0"), ("bootstrap", None))
        self.assertEqual(rp.plan("v0.13.0", rs, None), ("bootstrap", None))

    def test_half_pair_fails_closed(self):
        rs = [release("v0.13.0"), release("v0.12.0", ["appcast.xml"]), release("v0.11.0", self.PAIR)]
        with self.assertRaises(rp.Fail) as c:
            rp.plan("v0.13.0", rs, "v0.12.0")
        self.assertEqual(c.exception.code, "half-pair-source")
        rs = [release("v0.13.0", ["Loupe.zip"]), release("v0.12.0", self.PAIR)]
        with self.assertRaises(rp.Fail) as c:
            rp.plan("v0.13.0", rs, "v0.12.0")
        self.assertEqual(c.exception.code, "half-pair-own")

    def test_prerelease_is_skipped(self):
        rs = [release("v0.13.0-rc1", prerelease=True), release("v0.12.0", self.PAIR)]
        self.assertEqual(rp.plan("v0.13.0-rc1", rs, "v0.12.0"), ("skip", None))
        rs = [release("v0.13.0", prerelease=True), release("v0.12.0", self.PAIR)]
        self.assertEqual(rp.plan("v0.13.0", rs, "v0.12.0"), ("skip", None))

    def test_tag_older_than_latest_is_skipped(self):
        rs = [release("v0.13.0", self.PAIR), release("v0.12.1"), release("v0.12.0", self.PAIR)]
        self.assertEqual(rp.plan("v0.12.1", rs, "v0.13.0"), ("skip", None))

    def test_drafts_prereleases_and_newer_tags_are_not_sources(self):
        rs = [release("v0.15.0", self.PAIR), release("v0.14.0"),
              release("v0.13.0", self.PAIR, draft=True),
              release("v0.12.5", self.PAIR, prerelease=True), release("v0.12.0", self.PAIR)]
        self.assertEqual(rp.plan("v0.14.0", rs, "v0.12.0"), ("carry", "v0.12.0"))

    def test_missing_or_draft_release_fails(self):
        with self.assertRaises(rp.Fail):
            rp.plan("v0.13.0", [release("v0.12.0", self.PAIR)], "v0.12.0")
        with self.assertRaises(rp.Fail):
            rp.plan("v0.13.0", [release("v0.13.0", draft=True)], None)


class CheckTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.d = self.tmp.name

    def tearDown(self):
        self.tmp.cleanup()

    def run_check(self, z, a, version=None, releases=None, key=KEY):
        return rp.check(z, a, URL, FEED, key, version, releases)

    def assertFails(self, code, *args, **kw):
        with self.assertRaises(rp.Fail) as c:
            self.run_check(*args, **kw)
        self.assertEqual(c.exception.code, code)

    def test_valid_pair(self):
        z, a = make_pair(self.d, "0.12.0", older=["0.11.0"])
        self.assertEqual(self.run_check(z, a, "0.12.0"), "0.12.0")

    def test_carried_pair_resolves_to_the_release_that_built_it(self):
        z, a = make_pair(self.d, "0.12.0")
        size = os.path.getsize(z)
        rs = [release("v0.13.0", ["Loupe.zip", "appcast.xml"], sizes={"Loupe.zip": size}),
              release("v0.12.0", ["Loupe.zip", "appcast.xml"], sizes={"Loupe.zip": size})]
        self.assertEqual(self.run_check(z, a, releases=rs), "0.12.0")
        self.assertFails("enclosure-release-missing", z, a, releases=rs[:1])
        rs[1]["assets"][0]["size"] = size + 1
        self.assertFails("enclosure-asset-size-mismatch", z, a, releases=rs)
        rs[1]["assets"] = []
        self.assertFails("enclosure-asset-missing", z, a, releases=rs)

    def test_version_mismatch(self):
        z, a = make_pair(self.d, "0.12.0")
        self.assertFails("zip-version-mismatch", z, a, "0.13.0")

    def test_enclosure_url_mismatch(self):
        z, a = make_pair(self.d, "0.12.0")
        text = Path(a).read_text().replace("/download/v0.12.0/", "/latest/download/")
        Path(a).write_text(text)
        resign_feed(a)
        self.assertFails("enclosure-url-mismatch", z, a)

    def test_length_mismatch(self):
        z, a = make_pair(self.d, "0.12.0")
        size = os.path.getsize(z)
        text = Path(a).read_text().replace(f'length="{size}"', f'length="{size + 1}"')
        Path(a).write_text(text)
        resign_feed(a)
        self.assertFails("enclosure-length-mismatch", z, a)

    def test_newer_item_or_duplicate_item(self):
        z, a = make_pair(self.d, "0.12.0", older=["0.13.0"])
        self.assertFails("appcast-newer-item", z, a)
        z, a = make_pair(self.d, "0.12.0", older=["0.12.0"])
        self.assertFails("appcast-item-count", z, a)

    def test_signature_must_verify_against_the_key(self):
        # The feed is signed by OTHER_KEY too; only the zip's signature is wrong.
        z, a = make_pair(self.d, "0.12.0", key=OTHER_KEY, feed_secret=OTHER_SECRET)
        self.assertFails("signature-mismatch", z, a, key=OTHER_KEY)
        z, a = make_pair(self.d, "0.12.0")
        with zipfile.ZipFile(z, "a") as f:
            f.writestr("extra", b"")
        size = os.path.getsize(z)
        text = Path(a).read_text()
        Path(a).write_text(re.sub(r'length="\d+"', f'length="{size}"', text, count=1))
        resign_feed(a)
        self.assertFails("signature-mismatch", z, a)

    def test_feed_key_and_bundle(self):
        z, a = make_pair(self.d, "0.12.0", feed=URL + "/download/appcast.xml")
        self.assertFails("zip-feed-mismatch", z, a)
        z, a = make_pair(self.d, "0.12.0", key=OTHER_KEY)
        self.assertFails("zip-key-mismatch", z, a)
        z, a = make_pair(self.d, "0.12.0", bundle="dev.bmcreations.handset")
        self.assertFails("zip-not-loupe-app", z, a)

    def test_cli_without_the_library_fails_closed(self):
        z, a = make_pair(self.d, "0.12.0")
        # -S leaves out site-packages, where cryptography lives.
        r = subprocess.run([sys.executable, "-S", os.path.join(SCRIPTS, "release_pair.py"), "check",
                            "--zip", z, "--appcast", a, "--release-url", URL, "--feed", FEED,
                            "--public-key", KEY], capture_output=True, text=True)
        self.assertEqual((r.returncode, r.stdout), (1, "fail crypto-unavailable\n"), r.stderr)

    def test_unreadable_files(self):
        z, a = make_pair(self.d, "0.12.0")
        Path(a).write_bytes(signed_feed(b"<rss>"))
        self.assertFails("appcast-unreadable", z, a)
        Path(z).write_bytes(b"not a zip")
        self.assertFails("zip-unreadable", z, a)


class FeedSignatureTests(unittest.TestCase):
    """The appcast's own signature (SURequireSignedFeed in mac/App/Info.plist).
    Every pair here has a valid, unchanged Loupe.zip and enclosure; only the
    feed's footer differs."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.z, self.a = make_pair(self.tmp.name, "0.12.0", older=["0.11.0"])
        self.signed = Path(self.a).read_bytes()
        self.content = feed_body(self.signed)
        self.zip_bytes = Path(self.z).read_bytes()

    def tearDown(self):
        self.assertEqual(Path(self.z).read_bytes(), self.zip_bytes)
        self.tmp.cleanup()

    def assertFeedFails(self, code, data):
        Path(self.a).write_bytes(data)
        with self.assertRaises(rp.Fail) as c:
            rp.check(self.z, self.a, URL, FEED, KEY)
        self.assertEqual(c.exception.code, code)

    def block(self, sig=None, length=None):
        sig = sig if sig is not None else base64.b64encode(fixture_sign(SECRET, self.content)[1]).decode()
        length = length if length is not None else str(len(self.content))
        return f"<!-- sparkle-signatures:\nedSignature: {sig}\nlength: {length}\n-->\n".encode()

    def test_signed_feed_passes(self):
        self.assertEqual(rp.check(self.z, self.a, URL, FEED, KEY), "0.12.0")

    def test_sparkle_sign_update_vector(self):
        data = Path(HERE, "sparkle_signed_feed.xml").read_bytes()
        content = rp.feed_content(data, KEY)
        self.assertEqual(content, feed_body(data))
        self.assertEqual(len(content), 351)
        # The signature Sparkle wrote is the one this file's signer makes.
        self.assertEqual(signed_feed(content), data)
        changed = data.replace(b"<title>T</title>", b"<title>U</title>")
        with self.assertRaises(rp.Fail) as c:
            rp.feed_content(changed, KEY)
        self.assertEqual(c.exception.code, "feed-signature-mismatch")
        with self.assertRaises(rp.Fail) as c:
            rp.feed_content(data, OTHER_KEY)
        self.assertEqual(c.exception.code, "feed-signature-mismatch")

    def test_missing_footer(self):
        self.assertFeedFails("feed-unsigned", self.content)
        # Sparkle looks for exactly this prefix; a CRLF one is no footer.
        self.assertFeedFails("feed-unsigned", self.content + self.block().replace(b":\n", b":\r\n", 1))

    def test_placeholder_footer_from_the_old_fixture(self):
        self.assertFeedFails("feed-footer-malformed",
                             self.content + b"<!-- sparkle-signatures:\nedSignature: test\nlength: 1\n-->\n")

    def test_malformed_footer(self):
        good = self.block()
        cases = {
            "no end": self.content + good[:-4],
            "text after the footer": self.content + good + b"<!-- more -->\n",
            "no length line": self.content + good.replace(f"length: {len(self.content)}\n".encode(), b""),
            "no signature line": self.content + re.sub(rb"edSignature: \S+\n", b"", good),
            "length not a number": self.content + self.block(length="12a"),
            "negative length": self.content + self.block(length="-1"),
            "signature not base64": self.content + self.block(sig="!!!!"),
            "signature 63 bytes": self.content + self.block(sig=base64.b64encode(bytes(63)).decode()),
            "two signature lines": self.content + good.replace(b"length:", b"edSignature: AAAA\nlength:"),
            "extra line": self.content + good.replace(b"\n-->", b"\nnote: x\n-->"),
            "not UTF-8": self.content + good.replace(b"\n-->", b"\n\xff\n-->"),
            "two footers": signed_feed(self.signed),
        }
        for name, data in cases.items():
            with self.subTest(name):
                self.assertFeedFails("feed-footer-malformed", data)

    def test_stale_footer_after_same_length_edit(self):
        changed = self.content.replace(b"<title>Loupe</title>", b"<title>Loupf</title>")
        self.assertEqual(len(changed), len(self.content))
        self.assertFeedFails("feed-signature-mismatch", changed + self.block())

    def test_stale_footer_after_length_changing_edit(self):
        changed = self.content.replace(b"<title>Loupe</title>", b"<title>Loupe.app</title>")
        self.assertFeedFails("feed-length-mismatch", changed + self.block())

    def test_length_line_edited_under_a_valid_signature(self):
        self.assertFeedFails("feed-length-mismatch", self.content + self.block(length=str(len(self.content) + 1)))
        self.assertFeedFails("feed-length-mismatch", self.content + self.block(length="0"))

    def test_footer_signed_by_another_key(self):
        self.assertFeedFails("feed-signature-mismatch", signed_feed(self.content, OTHER_SECRET))

    def test_items_are_read_from_the_signed_bytes(self):
        # An item hidden in the footer is not part of what Sparkle parses.
        extra = item("0.13.0", length=1, signature="AAAA").encode()
        self.assertFeedFails("feed-footer-malformed", self.signed + extra)

    def test_cli_names_the_code(self):
        Path(self.a).write_bytes(self.content)
        r = subprocess.run([sys.executable, os.path.join(SCRIPTS, "release_pair.py"), "check",
                            "--zip", self.z, "--appcast", self.a, "--release-url", URL, "--feed", FEED,
                            "--public-key", KEY], capture_output=True, text=True)
        self.assertEqual((r.returncode, r.stdout), (1, "fail feed-unsigned\n"), r.stderr)


class FakeGitHub:
    def __init__(self, root):
        self.root = root
        os.makedirs(os.path.join(root, "assets"))

    def add(self, tag, pair_from=None, files=(), draft=False, prerelease=False):
        path = os.path.join(self.root, "releases.json")
        rs = json.loads(Path(path).read_text()) if os.path.exists(path) else []
        rs.insert(0, {"tag_name": tag, "draft": draft, "prerelease": prerelease})
        Path(path).write_text(json.dumps(rs))
        d = os.path.join(self.root, "assets", tag)
        os.makedirs(d, exist_ok=True)
        if pair_from:
            for f in ("Loupe.zip", "appcast.xml"):
                Path(os.path.join(d, f)).write_bytes(Path(os.path.join(pair_from, f)).read_bytes())
        for f in files:
            Path(os.path.join(d, f)).write_text(f)

    def set_latest(self, tag):
        Path(os.path.join(self.root, "latest")).write_text(tag + "\n")

    def latest(self):
        p = os.path.join(self.root, "latest")
        return Path(p).read_text().strip() if os.path.exists(p) else ""

    def assets(self, tag):
        d = os.path.join(self.root, "assets", tag)
        return {n: Path(os.path.join(d, n)).read_bytes() for n in sorted(os.listdir(d))}

    def calls(self):
        p = os.path.join(self.root, "calls.log")
        return Path(p).read_text().splitlines() if os.path.exists(p) else []


class GitHubCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.gh = FakeGitHub(os.path.join(self.tmp.name, "gh"))
        self.pair = os.path.join(self.tmp.name, "pair-0.12.0")
        make_pair(self.pair, "0.12.0", older=["0.11.0"])

    def tearDown(self):
        self.tmp.cleanup()

    def env(self, **extra):
        env = dict(os.environ, FAKE_GH=self.gh.root, GH=os.path.join(HERE, "fake_gh.py"),
                   REPO="example/loupe", MAC_RELEASE_URL=URL, MAC_RELEASE_FEED=FEED,
                   MAC_ED_PUBLIC_KEY=KEY, RELEASE_PYTHON=sys.executable)
        env.update(extra)
        return env



class PromoteTests(GitHubCase):
    def promote(self, tag, **extra):
        return subprocess.run(["bash", os.path.join(SCRIPTS, "release-promote.sh")],
                              env=self.env(TAG=tag, **extra), capture_output=True, text=True)

    def test_cli_only_tag_gets_the_previous_pair_and_becomes_latest(self):
        self.gh.add("v0.12.0", pair_from=self.pair, files=["checksums.txt"])
        self.gh.add("v0.13.0", files=["checksums.txt"])
        self.gh.set_latest("v0.12.0")
        before = self.gh.assets("v0.12.0")
        r = self.promote("v0.13.0")
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(self.gh.latest(), "v0.13.0")
        new = self.gh.assets("v0.13.0")
        self.assertEqual(new["Loupe.zip"], before["Loupe.zip"])
        self.assertEqual(new["appcast.xml"], before["appcast.xml"])
        self.assertEqual(self.gh.assets("v0.12.0"), before)
        uploads = [c for c in self.gh.calls() if c.startswith("release upload")]
        self.assertTrue(uploads and all(c.split()[2] == "v0.13.0" for c in uploads))
        self.assertFalse(any("--clobber" in c for c in uploads))
        self.assertNotIn(KEY, r.stdout)

    def test_second_carry_from_a_carried_pair(self):
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.add("v0.13.0", pair_from=self.pair)
        self.gh.add("v0.14.0")
        self.gh.set_latest("v0.13.0")
        r = self.promote("v0.14.0")
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(self.gh.latest(), "v0.14.0")
        self.assertEqual(self.gh.assets("v0.14.0")["appcast.xml"], self.gh.assets("v0.12.0")["appcast.xml"])

    def test_bootstrap_marks_latest_without_a_pair(self):
        self.gh.add("v0.12.0", files=["checksums.txt"])
        self.gh.add("v0.13.0", files=["checksums.txt"])
        self.gh.set_latest("v0.12.0")
        r = self.promote("v0.13.0")
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(self.gh.latest(), "v0.13.0")
        self.assertFalse(any(c.startswith("release upload") for c in self.gh.calls()))

    def test_half_pair_leaves_latest_alone(self):
        self.gh.add("v0.12.0", files=["appcast.xml"])
        self.gh.add("v0.13.0")
        self.gh.set_latest("v0.12.0")
        r = self.promote("v0.13.0")
        self.assertEqual(r.returncode, 1)
        self.assertIn("half-pair-source", r.stdout)
        self.assertEqual(self.gh.latest(), "v0.12.0")
        self.assertEqual(self.gh.assets("v0.13.0"), {})

    def test_bad_source_pair_is_not_copied(self):
        bad = os.path.join(self.tmp.name, "bad")
        make_pair(bad, "0.12.0", key=OTHER_KEY)
        self.gh.add("v0.12.0", pair_from=bad)
        self.gh.add("v0.13.0")
        self.gh.set_latest("v0.12.0")
        r = self.promote("v0.13.0")
        self.assertEqual(r.returncode, 1)
        self.assertIn("zip-key-mismatch", r.stdout)
        self.assertEqual(self.gh.latest(), "v0.12.0")
        self.assertEqual(self.gh.assets("v0.13.0"), {})

    def test_source_pair_with_unsigned_feed_is_not_copied(self):
        Path(self.pair, "appcast.xml").write_bytes(feed_body(Path(self.pair, "appcast.xml").read_bytes()))
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.add("v0.13.0")
        self.gh.set_latest("v0.12.0")
        r = self.promote("v0.13.0")
        self.assertEqual(r.returncode, 1)
        self.assertIn("feed-unsigned", r.stdout)
        self.assertEqual(self.gh.latest(), "v0.12.0")
        self.assertEqual(self.gh.assets("v0.13.0"), {})
        self.assertFalse(any(c.startswith("release upload") for c in self.gh.calls()))

    def test_own_pair_with_stale_feed_is_not_marked(self):
        a = os.path.join(self.pair, "appcast.xml")
        data = Path(a).read_bytes()
        Path(a).write_bytes(data.replace(b"<title>Loupe</title>", b"<title>Loupf</title>", 1))
        self.gh.add("v0.11.0", pair_from=self.pair)
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.set_latest("v0.11.0")
        r = self.promote("v0.12.0")
        self.assertEqual(r.returncode, 1)
        self.assertIn("feed-signature-mismatch", r.stdout)
        self.assertEqual(self.gh.latest(), "v0.11.0")

    def test_copy_that_reads_back_different_is_not_promoted(self):
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.add("v0.13.0")
        self.gh.set_latest("v0.12.0")
        r = self.promote("v0.13.0", FAKE_GH_CORRUPT="1")
        self.assertEqual(r.returncode, 1)
        self.assertEqual(self.gh.latest(), "v0.12.0")

    def test_python_without_the_library_copies_and_marks_nothing(self):
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.add("v0.13.0")
        self.gh.set_latest("v0.12.0")
        bare = os.path.join(self.tmp.name, "bare-python")
        Path(bare).write_text(f'#!/bin/sh\nexec "{sys.executable}" -S "$@"\n')
        os.chmod(bare, 0o755)
        r = self.promote("v0.13.0", RELEASE_PYTHON=bare)
        self.assertEqual(r.returncode, 1)
        self.assertIn("crypto-unavailable", r.stdout)
        self.assertEqual(self.gh.latest(), "v0.12.0")
        self.assertEqual(self.gh.assets("v0.13.0"), {})

    def test_older_tag_and_prerelease_leave_latest_alone(self):
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.add("v0.13.0", pair_from=self.pair)
        self.gh.add("v0.12.1")
        self.gh.add("v0.14.0-rc1", prerelease=True)
        self.gh.set_latest("v0.13.0")
        for tag in ("v0.12.1", "v0.14.0-rc1"):
            r = self.promote(tag)
            self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
            self.assertEqual(self.gh.latest(), "v0.13.0")
        self.assertFalse(any(c.startswith(("release upload", "release edit")) for c in self.gh.calls()))


class PublishTests(GitHubCase):
    """mac-publish through make, against the stub gh."""

    def publish(self, version, staged):
        env = self.env()
        env.pop("MAC_RELEASE_URL")
        return subprocess.run(
            ["make", "-s", "-C", REPO_ROOT, "mac-publish", f"GH={env['GH']}", f"MAC_VERSION={version}",
             f"MAC_RELEASE_DIR={staged}", f"MAC_REPO=example/loupe", f"MAC_RELEASE_URL={URL}",
             f"MAC_ED_PUBLIC_KEY={KEY}", f"RELEASE_PYTHON={sys.executable}"],
            env=env, capture_output=True, text=True)

    def test_replaces_the_carried_pair_and_stays_latest(self):
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.add("v0.13.0", pair_from=self.pair)
        self.gh.set_latest("v0.13.0")
        staged = os.path.join(self.tmp.name, "staged")
        make_pair(staged, "0.13.0", older=["0.12.0"])
        old = self.gh.assets("v0.12.0")
        r = self.publish("0.13.0", staged)
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(self.gh.latest(), "v0.13.0")
        self.assertEqual(self.gh.assets("v0.13.0")["Loupe.zip"], Path(os.path.join(staged, "Loupe.zip")).read_bytes())
        self.assertEqual(self.gh.assets("v0.12.0"), old)
        uploads = [c.split() for c in self.gh.calls() if c.startswith("release upload")]
        self.assertEqual([os.path.basename(u[5]) for u in uploads], ["Loupe.zip", "appcast.xml"])
        self.assertTrue(all(u[2] == "v0.13.0" for u in uploads))

    def test_staged_pair_for_the_wrong_version_uploads_nothing(self):
        self.gh.add("v0.13.0")
        staged = os.path.join(self.tmp.name, "staged")
        make_pair(staged, "0.12.9")
        r = self.publish("0.13.0", staged)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("zip-version-mismatch", r.stdout)
        self.assertFalse(any(c.startswith("release upload") for c in self.gh.calls()))

    def test_staged_feed_with_stale_footer_uploads_nothing(self):
        self.gh.add("v0.12.0", pair_from=self.pair)
        self.gh.add("v0.13.0", pair_from=self.pair)
        self.gh.set_latest("v0.13.0")
        staged = os.path.join(self.tmp.name, "staged")
        make_pair(staged, "0.13.0", older=["0.12.0"])
        a = os.path.join(staged, "appcast.xml")
        Path(a).write_bytes(Path(a).read_bytes().replace(b"<title>Loupe</title>", b"<title>Loupe.app</title>", 1))
        before = self.gh.assets("v0.13.0")
        r = self.publish("0.13.0", staged)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("feed-length-mismatch", r.stdout)
        self.assertFalse(any(c.startswith("release upload") for c in self.gh.calls()))
        self.assertEqual(self.gh.assets("v0.13.0"), before)
        self.assertEqual(self.gh.latest(), "v0.13.0")

    def test_refuses_to_replace_a_published_zip_of_the_same_version(self):
        first = os.path.join(self.tmp.name, "first")
        make_pair(first, "0.13.0")
        self.gh.add("v0.13.0", pair_from=first)
        self.gh.set_latest("v0.13.0")
        staged = os.path.join(self.tmp.name, "staged")
        make_pair(staged, "0.13.0")
        with zipfile.ZipFile(os.path.join(staged, "Loupe.zip"), "a") as f:
            f.writestr("rebuilt", b"")
        make_pair_resign(staged, "0.13.0")
        r = self.publish("0.13.0", staged)
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("already has a different Loupe.zip", r.stdout)
        self.assertEqual(self.gh.assets("v0.13.0")["Loupe.zip"], Path(os.path.join(first, "Loupe.zip")).read_bytes())

    def test_older_tag_uploads_nothing(self):
        self.gh.add("v0.12.1")
        self.gh.add("v0.13.0", files=["checksums.txt"])
        self.gh.set_latest("v0.13.0")
        staged = os.path.join(self.tmp.name, "staged")
        make_pair(staged, "0.12.1")
        r = self.publish("0.12.1", staged)
        self.assertNotEqual(r.returncode, 0)
        self.assertFalse(any(c.startswith("release upload") for c in self.gh.calls()))


def make_pair_resign(d, version):
    """Re-sign d's appcast for its current Loupe.zip."""
    z = os.path.join(d, "Loupe.zip")
    data = Path(z).read_bytes()
    sig = base64.b64encode(fixture_sign(SECRET, data)[1]).decode()
    make_appcast(os.path.join(d, "appcast.xml"), [item(version, length=len(data), signature=sig)])


if __name__ == "__main__":
    unittest.main()
