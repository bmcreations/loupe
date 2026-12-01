#!/usr/bin/env bash
# Builds the acceptance app for the simulator into $1 (default
# build/LoupeCI.zip), a zipped LoupeCI.app as /api/install takes it. One Swift
# file and swiftc, no Xcode project. Ad hoc signed, which a simulator accepts.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
out=${1:-$here/build/LoupeCI.zip}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
app=$work/LoupeCI.app
mkdir -p "$app" "$(dirname "$out")"

plutil -lint "$here/Info.plist" >/dev/null
cp "$here/Info.plist" "$app/Info.plist"
printf 'APPL????' >"$app/PkgInfo"
xcrun --sdk iphonesimulator swiftc -parse-as-library -O \
  -target "$(uname -m)-apple-ios17.0-simulator" \
  "$here/App.swift" -o "$app/LoupeCI"
codesign --force --sign - "$app"
rm -f "$out"
ditto -c -k --norsrc --noextattr --keepParent "$app" "$out"
echo "built $out with $(xcrun --sdk iphonesimulator --show-sdk-version 2>/dev/null | sed 's/^/iOS SDK /')"
