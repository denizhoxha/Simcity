#!/bin/bash
# Builds and packages the Corridor releases into dist/<tag>/.
#
#   ./release.sh engine <tag>    Go engine binaries for macOS (arm64 + amd64)
#   ./release.sh app <tag>       macOS app: build, sign, notarize (optional), package
#   ./release.sh upload <tag>    write SHA256SUMS and create/replace the GitHub release
#
# App bundles are zipped with "zip -X -r -y": -y keeps framework symlinks
# intact, -X drops macOS extra attributes. ditto -c -k would store the
# bundle's extended attributes as AppleDouble (._*) streams — com.apple.
# provenance cannot be removed — and any tool that materializes them as
# real files breaks the code-signature seal; macOS then reports the app as
# "damaged". Every app zip is extracted with unzip and verified before it
# is considered done.
set -euo pipefail
cd "$(dirname "$0")"

usage() { sed -n '2,10p' "$0"; }

cmd="${1:-}"
tag="${2:-}"
if [ -z "$cmd" ] || [ -z "$tag" ]; then
  usage
  exit 2
fi

outdir="dist/$tag"
mkdir -p "$outdir"

sign_identity() {
  if [ -n "${CORRIDOR_SIGN_ID:-}" ]; then
    printf '%s' "$CORRIDOR_SIGN_ID"
    return
  fi
  security find-identity -v -p codesigning \
    | awk -F'"' '/Developer ID Application/ {print $2; exit}'
}

verify_app_zip() {
  local zip="$1" tmp app
  tmp="$(mktemp -d)"
  unzip -q "$zip" -d "$tmp"
  app="$tmp/Corridor.app"
  if [ ! -d "$app" ]; then
    echo "release: $zip does not contain Corridor.app" >&2
    rm -rf "$tmp"
    exit 1
  fi
  if [ -n "$(find "$tmp" -name '._*' -print -quit)" ]; then
    echo "release: $zip carries AppleDouble files; repackage with ditto" >&2
    rm -rf "$tmp"
    exit 1
  fi
  if [ ! -x "$app/Contents/MacOS/CorridorUI" ]; then
    echo "release: $zip lost the executable bit" >&2
    rm -rf "$tmp"
    exit 1
  fi
  codesign --verify --deep --strict "$app"
  spctl -a -vv "$app" \
    || echo "release: warning: spctl does not accept the app (notarize it)"
  rm -rf "$tmp"
  echo "release: $zip verified (signature intact, no AppleDouble files)"
}

case "$cmd" in

engine)
  GOOS=darwin GOARCH=arm64 go build -trimpath -o "$outdir/corridor-darwin-arm64" .
  GOOS=darwin GOARCH=amd64 go build -trimpath -o "$outdir/corridor-darwin-amd64" .
  (cd "$outdir" && zip -q -X "corridor-$tag-macos.zip" corridor-darwin-arm64 corridor-darwin-amd64)
  if unzip -l "$outdir/corridor-$tag-macos.zip" | grep -q '\._'; then
    echo "release: engine zip carries AppleDouble files" >&2
    exit 1
  fi
  echo "release: built $outdir/corridor-$tag-macos.zip"
  ;;

app)
  if [ ! -x mac-ui/make-app.sh ]; then
    echo "release: app mode needs mac-ui/make-app.sh (the macOS front end); not found here" >&2
    exit 1
  fi
  ./mac-ui/make-app.sh
  id="$(sign_identity)"
  if [ -z "$id" ]; then
    echo "release: no Developer ID identity found; set CORRIDOR_SIGN_ID" >&2
    exit 1
  fi
  rm -rf "$outdir/Corridor.app"
  ditto mac-ui/CorridorUI.app "$outdir/Corridor.app"
  ver="${tag#app-}"
  ver="${ver#v}"   # app releases are named Corridor-<version>, without the v
  /usr/libexec/PlistBuddy -c "Set :CFBundleShortVersionString $ver" \
    "$outdir/Corridor.app/Contents/Info.plist" 2>/dev/null \
    || /usr/libexec/PlistBuddy -c "Add :CFBundleShortVersionString string $ver" \
       "$outdir/Corridor.app/Contents/Info.plist"
  # Sign nested code first, then the bundle around it.
  while IFS= read -r -d '' comp; do
    codesign --force --options runtime --timestamp --sign "$id" "$comp"
  done < <(find "$outdir/Corridor.app/Contents" \
             \( -name '*.framework' -o -name '*.bundle' \) -prune -print0)
  codesign --force --options runtime --timestamp --sign "$id" "$outdir/Corridor.app"
  zip="$outdir/Corridor-$ver-macos.zip"
  (cd "$outdir" && zip -q -X -r -y "Corridor-$ver-macos.zip" Corridor.app)
  if [ -n "${CORRIDOR_NOTARY_PROFILE:-}" ]; then
    xcrun notarytool submit "$zip" --keychain-profile "$CORRIDOR_NOTARY_PROFILE" --wait
    xcrun stapler staple "$outdir/Corridor.app"
    # The staple ticket lives inside the bundle, so the zip is redone after it.
    rm -f "$zip"
    (cd "$outdir" && zip -q -X -r -y "Corridor-$ver-macos.zip" Corridor.app)
  else
    echo "release: no CORRIDOR_NOTARY_PROFILE set — packaging without notarization;"
    echo "         on other Macs the app needs right-click -> Open until a"
    echo "         notarized build is cut. Store credentials with:"
    echo "         xcrun notarytool store-credentials corridor-notary"
  fi
  verify_app_zip "$zip"
  echo "release: built $zip"
  ;;

upload)
  if [ ! -d "$outdir" ]; then
    echo "release: dist/$tag does not exist; run engine or app first" >&2
    exit 1
  fi
  # Publish the top-level artifacts only; the app bundle directory stays local.
  files=()
  while IFS= read -r -d '' f; do
    files+=("$f")
  done < <(find "$outdir" -maxdepth 1 -type f ! -name SHA256SUMS.txt -print0)
  if [ "${#files[@]}" -eq 0 ]; then
    echo "release: dist/$tag has no artifacts to publish" >&2
    exit 1
  fi
  (cd "$outdir" && shasum -a 256 "${files[@]##*/}" | sort -k2 > SHA256SUMS.txt)
  if gh release view "$tag" >/dev/null 2>&1; then
    gh release upload "$tag" "${files[@]}" "$outdir/SHA256SUMS.txt" --clobber
  else
    gh release create "$tag" "${files[@]}" "$outdir/SHA256SUMS.txt"
  fi
  echo "release: $tag published on GitHub with $((${#files[@]} + 1)) file(s)"
  ;;

*)
  usage
  exit 2
  ;;
esac