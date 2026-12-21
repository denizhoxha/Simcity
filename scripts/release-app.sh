#!/bin/bash
# Releases the macOS app: scripts/release-app.sh 0.2.1 notes.md
#
# Builds Corridor.app from origin/main (or CORRIDOR_REF) in a fresh
# checkout, stamps the version, signs the embedded framework and the app
# with the Developer ID identity and hardened runtime, notarizes it and
# staples the ticket, then publishes tag app-v<version> (not marked latest:
# the latest release is the engine's, which the app downloads) with the
# zip and SHA256SUMS.txt. See RELEASING.md.
set -euo pipefail
source "$(dirname "$0")/lib.sh"

[ $# -eq 2 ] || die "usage: scripts/release-app.sh <version> <notes.md>"
VERSION="$1"
NOTES="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"
TAG="app-v$VERSION"
need git swift gh shasum ditto codesign xcrun
check_version "$VERSION"
[ -s "$NOTES" ] || die "release notes $2 are missing or empty"
cd "$(git rev-parse --show-toplevel)"
[ "${CORRIDOR_DRY_RUN:-0}" = "1" ] || check_tag_free "$TAG"
require_signing

COMMIT="$(resolve_commit)"
WORK="$(mktemp -d)"
SRC="$WORK/src"
OUT="$WORK/out"
trap 'cleanup_checkout "$SRC"' EXIT
checkout "$COMMIT" "$SRC"
mkdir -p "$OUT"
say "app $TAG from $COMMIT"

(cd "$SRC/mac-ui" && ./make-app.sh)
APP="$OUT/Corridor.app"
cp -R "$SRC/mac-ui/CorridorUI.app" "$APP"
/usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $VERSION" "$APP/Contents/Info.plist"
/usr/libexec/PlistBuddy -c "Add :CFBundleVersion string $VERSION" "$APP/Contents/Info.plist" 2>/dev/null ||
	/usr/libexec/PlistBuddy -c "Set :CFBundleVersion $VERSION" "$APP/Contents/Info.plist"

# Sign inside out: the framework first, then the app.
if [ -n "$SIGN_ID" ]; then
	for fw in "$APP"/Contents/Frameworks/*.framework; do
		[ -e "$fw" ] && codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$fw"
	done
	codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$APP"
	codesign --verify --deep --strict "$APP"
else
	codesign --force --deep --sign - "$APP"
fi

ZIP="Corridor-$VERSION-macos.zip"
cd "$OUT"
if [ "$NOTARIZE" = "1" ]; then
	ditto -c -k --keepParent Corridor.app "notarize-$ZIP"
	notarize "notarize-$ZIP"
	xcrun stapler staple Corridor.app
	xcrun stapler validate Corridor.app
	rm -f "notarize-$ZIP"
	spctl --assess --type execute --verbose Corridor.app || die "Gatekeeper does not accept the signed app"
fi
ditto -c -k --keepParent Corridor.app "$ZIP"
shasum -a 256 "$ZIP" >SHA256SUMS.txt
cat SHA256SUMS.txt

publish "$TAG" "Corridor for macOS $VERSION" "$NOTES" false "$COMMIT" "$OUT/$ZIP" "$OUT/SHA256SUMS.txt"
