#!/bin/bash
# Releases Corridor: scripts/release.sh 0.5.0 notes.md
#
# Builds the engine (Apple silicon and Intel) and the macOS app from one
# commit of origin/main (or CORRIDOR_REF) in a fresh checkout, after
# running the checks, signs everything with the Developer ID identity and
# the hardened runtime, notarizes the engine archive and the app, staples
# the app and checks it with Gatekeeper, and publishes ONE release: tag
# v<version>, marked latest, carrying the engine archive, both engine
# binaries, the app archive and SHA256SUMS.txt. The engine and the app
# always ship together: one commit, one release, one version. See
# RELEASING.md for the setup and the environment variables.
set -euo pipefail
source "$(dirname "$0")/lib.sh"

[ $# -eq 2 ] || die "usage: scripts/release.sh <version> <notes.md>"
VERSION="$1"
NOTES="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"
TAG="v$VERSION"
need git go swift gh shasum zip ditto codesign xcrun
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
say "Corridor $TAG from $COMMIT"

(cd "$SRC" && test -z "$(gofmt -l .)" && go vet ./... && go test ./... -race -count=1) || die "checks failed"

# Engine, both architectures, signed one by one.
for arch in arm64 amd64; do
	(cd "$SRC" && CGO_ENABLED=0 GOOS=darwin GOARCH="$arch" go build -trimpath -buildvcs=false -ldflags "-s -w" -o "$OUT/corridor-darwin-$arch" .)
done
for bin in corridor-darwin-arm64 corridor-darwin-amd64; do
	if [ -n "$SIGN_ID" ]; then
		codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$OUT/$bin"
		codesign --verify --strict "$OUT/$bin"
	else
		codesign --force --sign - "$OUT/$bin"
	fi
done
# Fixed order and timestamps keep the archive the same for the same binaries.
(cd "$OUT" && touch -t 202001010000 corridor-darwin-arm64 corridor-darwin-amd64 &&
	zip -q -X "corridor-$TAG-macos.zip" corridor-darwin-arm64 corridor-darwin-amd64)

# App, stamped with the same version.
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

if [ "$NOTARIZE" = "1" ]; then
	notarize "$OUT/corridor-$TAG-macos.zip"
	ditto -c -k --keepParent "$APP" "$OUT/notarize-app.zip"
	notarize "$OUT/notarize-app.zip"
	rm -f "$OUT/notarize-app.zip"
	xcrun stapler staple "$APP"
	xcrun stapler validate "$APP"
	spctl --assess --type execute --verbose "$APP" || die "Gatekeeper does not accept the signed app"
fi

APP_ZIP="Corridor-$VERSION-macos.zip"
(cd "$OUT" && ditto -c -k --keepParent Corridor.app "$APP_ZIP")
cd "$OUT"
shasum -a 256 corridor-darwin-arm64 corridor-darwin-amd64 "corridor-$TAG-macos.zip" "$APP_ZIP" >SHA256SUMS.txt
cat SHA256SUMS.txt

publish "$TAG" "Corridor $TAG" "$NOTES" true "$COMMIT" \
	"$OUT/corridor-$TAG-macos.zip" "$OUT/corridor-darwin-arm64" "$OUT/corridor-darwin-amd64" \
	"$OUT/$APP_ZIP" "$OUT/SHA256SUMS.txt"