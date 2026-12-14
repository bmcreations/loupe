#!/usr/bin/env bash
# release-promote.sh: marks TAG's release the latest, from release.yml after
# goreleaser and from `make mac-publish` after it uploads Loupe.app.
#
# Loupe.app reads releases/latest/download/appcast.xml, so a release becomes
# the latest only with a checked Loupe.zip and appcast.xml on it. A tag that
# ships no Loupe.app gets the previous pair copied over byte for byte, and
# the copy is read back and checked before the release is marked. The
# appcast's enclosure names /download/v<version>/Loupe.zip on the release
# that built it, which nothing here uploads to. No release with either file
# yet: TAG becomes the latest without them. A half pair, a pair that fails
# the check, or a copy that reads back different stops it, and the latest
# stays where it was. A prerelease, or a tag older than the latest, is left
# alone.
#
# Environment: TAG, REPO, MAC_RELEASE_URL, MAC_RELEASE_FEED and
# MAC_ED_PUBLIC_KEY (`make -s release-facts` prints the last three, and
# RELEASE_PYTHON). RELEASE_PYTHON names a python3 with the cryptography
# package (`make release-venv`); without it the check fails and nothing is
# marked. GH names the gh to run (tests pass a stub). EXPECT_DIR, from
# mac-publish, holds the pair TAG must already carry.
set -euo pipefail
: "${TAG:?}" "${REPO:?}" "${MAC_RELEASE_URL:?}" "${MAC_RELEASE_FEED:?}" "${MAC_ED_PUBLIC_KEY:?}"
GH=${GH:-gh}
PY=${RELEASE_PYTHON:-python3}
PAIR_PY=$(cd "$(dirname "$0")" && pwd)/release_pair.py
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

say() { echo "release-promote: $*"; }
stop() { say "$*; the latest stays where it was"; exit 1; }

read_releases() {
  "$GH" api "repos/$REPO/releases?per_page=100" > "$work/releases.json" || stop "cannot list releases"
  latest=$("$GH" api "repos/$REPO/releases/latest" --jq .tag_name 2>/dev/null) || latest=
}

plan() {
  local out
  out=$("$PY" "$PAIR_PY" plan --tag "$TAG" --releases "$work/releases.json" --latest "$latest") ||
    stop "plan: ${out#fail }"
  action=${out%% *}
  source=${out#* }
}

fetch() { # tag dir
  mkdir -p "$2"
  "$GH" release download "$1" -R "$REPO" -p Loupe.zip -p appcast.xml -D "$2" ||
    stop "cannot download $1's Loupe.zip and appcast.xml"
}

check() { # dir
  local out
  out=$("$PY" "$PAIR_PY" check --zip "$1/Loupe.zip" --appcast "$1/appcast.xml" \
    --release-url "$MAC_RELEASE_URL" --feed "$MAC_RELEASE_FEED" \
    --public-key "$MAC_ED_PUBLIC_KEY" --releases "$work/releases.json") ||
    stop "check: ${out#fail }"
  say "pair checked: $out"
}

same() { # dir dir
  local f
  for f in Loupe.zip appcast.xml; do
    cmp -s "$1/$f" "$2/$f" || stop "$TAG's $f reads back different"
  done
}

mark() {
  "$GH" release edit "$TAG" -R "$REPO" --latest >/dev/null || stop "cannot mark $TAG the latest"
  say "$TAG is the latest"
}

read_releases
plan
case $action in
  skip)
    say "leaving the latest at ${latest:-none}"
    exit 0 ;;
  bootstrap)
    test -z "${EXPECT_DIR:-}" || stop "expected $TAG to carry a pair, and no release has one"
    say "no release has Loupe.zip or appcast.xml yet"
    mark ;;
  own)
    fetch "$TAG" "$work/own"
    test -z "${EXPECT_DIR:-}" || same "$EXPECT_DIR" "$work/own"
    check "$work/own"
    mark ;;
  carry)
    test -z "${EXPECT_DIR:-}" || stop "expected $TAG to carry its own pair"
    fetch "$source" "$work/source"
    check "$work/source"
    # No --clobber: TAG has neither file (plan said so), and an upload that
    # finds one there fails rather than replaces it.
    "$GH" release upload "$TAG" -R "$REPO" "$work/source/Loupe.zip" >/dev/null || stop "cannot upload Loupe.zip to $TAG"
    "$GH" release upload "$TAG" -R "$REPO" "$work/source/appcast.xml" >/dev/null || stop "cannot upload appcast.xml to $TAG"
    say "copied $source's pair to $TAG"
    read_releases
    plan
    test "$action" = own || stop "after the copy, plan says $action, not own"
    fetch "$TAG" "$work/staged"
    same "$work/source" "$work/staged"
    check "$work/staged"
    mark ;;
  *)
    stop "unknown plan $action" ;;
esac
