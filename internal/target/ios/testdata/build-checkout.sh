#!/bin/bash
# Build the separate checkout fixture without replacing a biometric test install.
set -euo pipefail
source_file="$(dirname "$0")/RequestCheck.swift"
out=${1:?Pass an output directory}
sdk=${2:-iphonesimulator}
bundle=dev.bmcreations.loupe.requestcheck.checkout
case "$sdk" in
    iphonesimulator) platform=iPhoneSimulator; suffix=-simulator ;;
    iphoneos) platform=iPhoneOS; suffix=
        : "${PROFILE:?Set PROFILE to a development provisioning profile}"
        : "${IDENTITY:?Set IDENTITY to an Apple Development signing identity}" ;;
    *) echo "Choose iphonesimulator or iphoneos" >&2; exit 2 ;;
esac
mkdir -p "$out"
tmp=$(mktemp -d "$out/checkout.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
app="$tmp/RequestCheck.app"
mkdir "$app"
xcrun --sdk "$sdk" swiftc -sdk "$(xcrun --sdk "$sdk" --show-sdk-path)" \
    -target "arm64-apple-ios17.0$suffix" -D DEBUG -parse-as-library "$source_file" -o "$app/RequestCheck"
python3 - "$app" "$platform" "$bundle" <<'PY'
from pathlib import Path
import os, plistlib, shutil, subprocess, sys
app, platform, bundle = Path(sys.argv[1]), sys.argv[2], sys.argv[3]
(app / 'Info.plist').write_bytes(plistlib.dumps(dict(
    CFBundleDisplayName='Checkout Test', CFBundleExecutable='RequestCheck',
    CFBundleIdentifier=bundle, CFBundleName='RequestCheck', CFBundlePackageType='APPL',
    CFBundleShortVersionString='1.0', CFBundleVersion='3', MinimumOSVersion='17.0',
    CFBundleSupportedPlatforms=[platform], UIDeviceFamily=[1, 2], UILaunchScreen={})))
if platform == 'iPhoneOS':
    profile = os.environ['PROFILE']
    data = plistlib.loads(subprocess.check_output(['security', 'cms', '-D', '-i', profile]))
    ent = data['Entitlements']
    app_id = data['ApplicationIdentifierPrefix'][0] + '.' + bundle
    allowed = ent['application-identifier']
    if not ent.get('get-task-allow') or not (app_id == allowed or
            (allowed.endswith('.*') and app_id.startswith(allowed[:-1]))):
        sys.exit('Use a development profile that covers ' + bundle)
    (app.parent / 'entitlements.plist').write_bytes(plistlib.dumps({
        'application-identifier': app_id, 'get-task-allow': True,
        'com.apple.developer.team-identifier': ent['com.apple.developer.team-identifier']}))
    shutil.copyfile(profile, app / 'embedded.mobileprovision')
PY
if [ "$sdk" = iphoneos ]; then
    codesign --sign "$IDENTITY" --entitlements "$tmp/entitlements.plist" "$app"
else
    codesign --sign - "$app"
fi
codesign --verify --strict "$app"
if [ -e "$out/RequestCheck.app" ]; then
    echo "Use a fresh directory to avoid overwriting $out/RequestCheck.app" >&2
    exit 1
fi
mv "$app" "$out/"
