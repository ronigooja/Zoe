#!/usr/bin/env bash
set -euo pipefail

expected_fingerprint="1E:50:9A:88:A5:E2:0F:77:BC:A7:4C:9C:E7:0A:65:40:66:69:9A:CC:52:FF:E6:30:28:78:9A:CF:17:74:52:84"
usage() { echo "Usage: $0 {build|install} [--skip-tests] (ZOE_RELEASE_ALLOW_UNPUSHED=1 bypasses origin/main check for testing only)" >&2; exit 2; }
[ "$#" -ge 1 ] && [ "$#" -le 2 ] || usage
mode="$1"
[ "$mode" = build ] || [ "$mode" = install ] || usage
[ "$#" -eq 1 ] || [ "$2" = --skip-tests ] || usage
[ "$mode" != install ] || [ "${ZOE_RELEASE_ALLOW_UNPUSHED:-0}" != 1 ] || { echo 'Unpushed override is for build testing only' >&2; exit 1; }
cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
root="$HOME/Agents/zoe-apple"
derived="$root/release-derived"
app="$derived/Build/Products/Release/Zoe.app"
installed=/Applications/Zoe.app
p12="$root/signing/zoe-signing.p12"
password_file="$root/signing/zoe-signing.password"
[ -z "$(git status --porcelain)" ] || { echo 'Worktree must be clean' >&2; exit 1; }
git fetch origin
if [ "${ZOE_RELEASE_ALLOW_UNPUSHED:-0}" != 1 ]; then
    [ "$(git rev-parse HEAD)" = "$(git rev-parse origin/main)" ] || { echo 'HEAD must equal origin/main' >&2; exit 1; }
fi
[ -f "$p12" ] && [ -r "$p12" ] && [ -f "$password_file" ] && [ -r "$password_file" ] || { echo 'Signing files are missing or unreadable' >&2; exit 1; }
if pgrep -fl xcodebuild; then echo 'Another xcodebuild is running; wait for it to finish' >&2; exit 1; fi
[ "$#" -eq 2 ] || clients/apple/tools/build-local.sh test
revision="$(git rev-parse --short=12 HEAD)"
rm -rf "$derived"
mkdir -p "$derived"
swift clients/apple/tools/render-app-icon.swift clients/apple/Apps/Resources/Icon/zoe-icon.svg clients/apple/Apps/Resources/Assets.xcassets/AppIcon.appiconset
xcodebuild -project clients/apple/Zoe.xcodeproj \
    -scheme ZoeMac -configuration Release -destination 'generic/platform=macOS' \
    -derivedDataPath "$derived" -clonedSourcePackagesDirPath "$root/xcode-packages" \
    -packageCachePath "$root/package-cache" CODE_SIGNING_ALLOWED=NO build \
    SYMROOT="$derived/Build/Products" OBJROOT="$derived/Build/Intermediates.noindex" \
    SHARED_PRECOMPS_DIR="$derived/Build/Intermediates.noindex/PrecompiledHeaders" \
    ZOE_SOURCE_REVISION="$revision"
verify_revision() { [ "$(/usr/libexec/PlistBuddy -c 'Print :ZoeSourceRevision' "$1/Contents/Info.plist")" = "$revision" ] || { echo 'Source revision mismatch' >&2; exit 1; }; }
verify_revision "$app"
keychain="$derived/signing-$(uuidgen).keychain-db"
keychain_password="$(uuidgen)"
keychains=()
while IFS= read -r line; do
    line="${line#*\"}"
    keychains+=("${line%\"*}")
done < <(security list-keychains -d user)
cleanup() {
    security list-keychains -d user -s "${keychains[@]}" || true
    security delete-keychain "$keychain" >/dev/null 2>&1 || true
}
trap cleanup EXIT
security create-keychain -p "$keychain_password" "$keychain"
security set-keychain-settings -lut 3600 "$keychain"
security unlock-keychain -p "$keychain_password" "$keychain"
security import "$p12" -k "$keychain" -P "$(cat "$password_file")" -T /usr/bin/codesign
security list-keychains -d user -s "$keychain" "${keychains[@]}"
security set-key-partition-list -S apple-tool:,apple: -s -k "$keychain_password" "$keychain" >/dev/null
identity="$(security find-certificate -c 'Zoe Local Code Signing' -Z "$keychain" | awk '/SHA-1 hash:/{print $3}')"
[ -n "$identity" ] || { echo 'Signing certificate not found' >&2; exit 1; }
codesign --force --deep --timestamp=none --keychain "$keychain" --sign "$identity" --identifier com.zoe.mac "$app"
cleanup
trap - EXIT
verify_signature() {
    codesign --verify --deep --strict "$1"
    local certdir fingerprint
    certdir="$(mktemp -d "${TMPDIR:-/tmp}/zoe-cert.XXXXXX")"
    (cd "$certdir" && codesign -d --extract-certificates "$1" 2>/dev/null)
    fingerprint="$(openssl x509 -inform DER -in "$certdir/codesign0" -noout -fingerprint -sha256 | cut -d= -f2)"
    rm -rf "$certdir"
    [ "$fingerprint" = "$expected_fingerprint" ] || { echo 'Signing fingerprint mismatch' >&2; exit 1; }
    [ "$(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$1/Contents/Info.plist")" = com.zoe.mac ] || { echo 'Bundle identifier mismatch' >&2; exit 1; }
    verify_revision "$1"
}
requirement() { codesign -d -r- "$1" 2>&1 | grep '^designated =>'; }
verify_signature "$app"
[ "$(requirement "$app")" = "$(requirement "$installed")" ] || { echo 'Installed app designated requirement differs' >&2; exit 1; }
if [ "$mode" = install ]; then
    osascript -e 'tell application id "com.zoe.mac" to quit'
    for ((i=0; i<30; i++)); do
        pgrep -f '^/Applications/Zoe.app/Contents/MacOS/' >/dev/null || break
        sleep 1
    done
    if pgrep -f '^/Applications/Zoe.app/Contents/MacOS/' >/dev/null; then echo 'Zoe did not quit' >&2; exit 1; fi
    new=/Applications/.Zoe.new.app
    [ ! -e "$new" ] || { echo "$new already exists" >&2; exit 1; }
    ditto "$app" "$new"
    swift -e 'import Darwin; if renameatx_np(AT_FDCWD, CommandLine.arguments[1], AT_FDCWD, CommandLine.arguments[2], UInt32(RENAME_SWAP)) != 0 { perror("renameatx_np"); exit(1) }' "$new" "$installed"
    rm -rf "$new"
    open -a "$installed"
    pid="$(pgrep -f '^/Applications/Zoe.app/Contents/MacOS/' | head -n 1)" || { echo 'Installed app did not start' >&2; exit 1; }
    for ((i=0; i<20; i++)); do
        kill -0 "$pid" 2>/dev/null || { echo 'Installed app stopped' >&2; exit 1; }
        sleep 1
    done
    ps -p "$pid" -o command= | grep -q '^/Applications/Zoe.app/Contents/MacOS/' || { echo 'Installed process path mismatch' >&2; exit 1; }
    verify_signature "$installed"
fi
echo "Verified signed app: $app (revision $revision)"
