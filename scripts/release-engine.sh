#!/bin/bash
# Releases the engine: scripts/release-engine.sh 0.4.1 notes.md
#
# Builds the macOS engine (Apple silicon and Intel) from origin/main (or
# CORRIDOR_REF) in a fresh checkout after running the checks, signs each
# binary with the Developer ID identity and hardened runtime, notarizes
# them, and publishes tag v<version> as the latest release with the zip,
# both binaries and SHA256SUMS.txt. See RELEASING.md for the setup and the
# environment variables.
set -euo pipefail
source "$(dirname "$0")/lib.sh"

[ $# -eq 2 ] || die "usage: scripts/release-engine.sh <version> <notes.md>"
VERSION="$1"
NOTES="$(cd "$(dirname "$2")" && pwd)/$(basename "$2")"
TAG="v$VERSION"
need git go gh shasum zip codesign xcrun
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
say "engine $TAG from $COMMIT"

(cd "$SRC" && test -z "$(gofmt -l .)" && go vet ./... && go test ./... -race -count=1) || die "checks failed"

for arch in arm64 amd64; do
	(cd "$SRC" && CGO_ENABLED=0 GOOS=darwin GOARCH="$arch" go build -trimpath -buildvcs=false -ldflags "-s -w" -o "$OUT/corridor-darwin-$arch" .)
done

cd "$OUT"
for bin in corridor-darwin-arm64 corridor-darwin-amd64; do
	if [ -n "$SIGN_ID" ]; then
		codesign --force --options runtime --timestamp --sign "$SIGN_ID" "$bin"
		codesign --verify --strict "$bin"
	else
		codesign --force --sign - "$bin"
	fi
done
ZIP="corridor-$TAG-macos.zip"
# Fixed order and timestamps keep the archive the same for the same binaries.
touch -t 202001010000 corridor-darwin-arm64 corridor-darwin-amd64
zip -q -X "$ZIP" corridor-darwin-arm64 corridor-darwin-amd64
if [ "$NOTARIZE" = "1" ]; then
	notarize "$ZIP"
fi
shasum -a 256 corridor-darwin-arm64 corridor-darwin-amd64 "$ZIP" >SHA256SUMS.txt
cat SHA256SUMS.txt

publish "$TAG" "Corridor $TAG" "$NOTES" true "$COMMIT" \
	"$OUT/$ZIP" "$OUT/corridor-darwin-arm64" "$OUT/corridor-darwin-amd64" "$OUT/SHA256SUMS.txt"
