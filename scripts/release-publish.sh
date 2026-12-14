#!/usr/bin/env bash
# release-publish.sh: adds the Loupe.zip and appcast.xml that `make
# mac-release` staged in DIR to TAG's release, then marks it the latest
# through release-promote.sh. Run by `make mac-publish`.
#
# Before uploading, the staged pair must name VERSION and the release feed
# and key, its appcast item must point at /download/vVERSION/Loupe.zip with
# the zip's length, and its signature must verify. The zip goes up before the
# appcast that points at it. TAG may already hold the previous release's pair
# that release.yml copied over: that is replaced. A Loupe.zip of VERSION
# itself that differs from the staged one is not, since a published feed's
# signature and length cover it.
#
# Environment: as release-promote.sh, RELEASE_PYTHON included, plus DIR and
# VERSION.
set -euo pipefail
: "${TAG:?}" "${REPO:?}" "${DIR:?}" "${VERSION:?}" "${MAC_RELEASE_URL:?}" "${MAC_RELEASE_FEED:?}" "${MAC_ED_PUBLIC_KEY:?}"
GH=${GH:-gh}
PY=${RELEASE_PYTHON:-python3}
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

say() { echo "release-publish: $*"; }
stop() { say "$*; nothing more uploaded, the latest unchanged"; exit 1; }

test "$TAG" = "v$VERSION" || stop "TAG $TAG is not v$VERSION"
out=$("$PY" "$here/release_pair.py" check --zip "$DIR/Loupe.zip" --appcast "$DIR/appcast.xml" \
  --release-url "$MAC_RELEASE_URL" --feed "$MAC_RELEASE_FEED" \
  --public-key "$MAC_ED_PUBLIC_KEY" --version "$VERSION") || stop "staged pair: ${out#fail }"
say "staged pair checked: $out"

"$GH" api "repos/$REPO/releases?per_page=100" > "$work/releases.json" || stop "cannot list releases"
latest=$("$GH" api "repos/$REPO/releases/latest" --jq .tag_name 2>/dev/null) || latest=
out=$("$PY" "$here/release_pair.py" plan --tag "$TAG" --releases "$work/releases.json" --latest "$latest") || true
test "${out%% *}" != skip || stop "$TAG is a prerelease or older than the latest (${latest:-none})"

names=$("$GH" release view "$TAG" -R "$REPO" --json assets --jq '.assets[].name') || stop "cannot read $TAG"
upload=(Loupe.zip appcast.xml)
if printf '%s\n' "$names" | grep -qx Loupe.zip; then
  "$GH" release download "$TAG" -R "$REPO" -p Loupe.zip -D "$work" || stop "cannot read $TAG's Loupe.zip"
  have=$("$PY" "$here/release_pair.py" version --zip "$work/Loupe.zip") || stop "$TAG's Loupe.zip is unreadable"
  if [ "$have" = "$VERSION" ]; then
    cmp -s "$work/Loupe.zip" "$DIR/Loupe.zip" || stop "$TAG already has a different Loupe.zip of $VERSION"
    upload=(appcast.xml)
    say "$TAG already has this Loupe.zip"
  fi
fi
for f in "${upload[@]}"; do
  "$GH" release upload "$TAG" -R "$REPO" "$DIR/$f" --clobber >/dev/null || stop "cannot upload $f"
  say "uploaded $f"
done
EXPECT_DIR=$DIR "$here/release-promote.sh"
