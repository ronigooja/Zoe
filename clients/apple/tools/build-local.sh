#!/usr/bin/env bash
set -euo pipefail

cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"
root="$HOME/Agents/zoe-apple"
mkdir -p "$root"

case "${1:-build}" in
    build)
        [ "$#" -le 1 ] || { echo "Usage: $0 [build|test]" >&2; exit 2; }
        xcodebuild -project clients/apple/Zoe.xcodeproj \
            -scheme ZoeMac -configuration Release \
            -destination 'generic/platform=macOS' \
            -derivedDataPath "$root/mac-derived" \
            -clonedSourcePackagesDirPath "$root/xcode-packages" \
            -packageCachePath "$root/package-cache" \
            CODE_SIGNING_ALLOWED=NO build \
            SYMROOT="$root/mac-derived/Build/Products" \
            OBJROOT="$root/mac-derived/Build/Intermediates.noindex" \
            SHARED_PRECOMPS_DIR="$root/mac-derived/Build/Intermediates.noindex/PrecompiledHeaders" \
            ZOE_SOURCE_REVISION="$(git rev-parse --short=12 HEAD)"
        ;;
    test)
        [ "$#" -eq 1 ] || { echo "Usage: $0 [build|test]" >&2; exit 2; }
        swift test --package-path clients/apple/Packages/ZoeKit \
            --scratch-path "$root/swift-build" \
            --cache-path "$root/package-cache" \
            --config-path "$root/swift-config" \
            --security-path "$root/swift-security"
        ;;
    *) echo "Usage: $0 [build|test]" >&2; exit 2 ;;
esac
