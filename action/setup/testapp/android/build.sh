#!/usr/bin/env bash
# Builds the acceptance app into $1 (default build/loupe-ci.apk) with the
# runner's Android SDK and no Gradle: aapt2, javac, d8, zipalign, apksigner.
# It has no resources, so the manifest is the whole of aapt2's input.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
out=${1:-$here/build/loupe-ci.apk}
sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:?set ANDROID_HOME}}
bt=$(printf '%s\n' "$sdk"/build-tools/*/ | sort -V | tail -n 1)
bt=${bt%/}
platform=$(printf '%s\n' "$sdk"/platforms/android-[0-9]*/ | sort -V | tail -n 1)
jar=${platform%/}/android.jar
[ -f "$jar" ] || { echo "no android.jar under $sdk/platforms" >&2; exit 1; }
echo "build-tools $(basename "$bt"), $(basename "${platform%/}")"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/classes" "$(dirname "$out")"

"$bt/aapt2" link -o "$work/base.apk" -I "$jar" --manifest "$here/AndroidManifest.xml" \
  --min-sdk-version 21 --target-sdk-version 34 --version-code 1 --version-name 1.0
find "$here/src" -name '*.java' >"$work/sources.txt"
javac --release 11 -cp "$jar" -d "$work/classes" @"$work/sources.txt"
find "$work/classes" -name '*.class' >"$work/classes.txt"
"$bt/d8" --release --min-api 21 --lib "$jar" --output "$work" @"$work/classes.txt"
(cd "$work" && zip -q base.apk classes.dex)
"$bt/zipalign" -f -p 4 "$work/base.apk" "$work/aligned.apk"

# A throwaway key: the app only has to install on a test device.
keytool -genkeypair -keystore "$work/ci.keystore" -alias ci -keyalg RSA -keysize 2048 \
  -validity 365 -storepass loupe-ci -keypass loupe-ci -dname CN=loupe-ci >/dev/null 2>&1
"$bt/apksigner" sign --ks "$work/ci.keystore" --ks-pass pass:loupe-ci --out "$out" "$work/aligned.apk"
"$bt/apksigner" verify "$out"
echo "built $out ($(wc -c <"$out" | tr -d ' ') bytes)"
