#!/bin/bash
# Builds CorridorUI.app next to this script.
set -euo pipefail
cd "$(dirname "$0")"
swift build -c release
APP="CorridorUI.app"
rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS"
cp .build/release/CorridorUI "$APP/Contents/MacOS/CorridorUI"
# Resource bundles of the libraries (particle images and the like).
mkdir -p "$APP/Contents/Resources"
for b in .build/release/*.bundle; do [ -e "$b" ] && cp -R "$b" "$APP/Contents/Resources/"; done
cat > "$APP/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>CFBundleName</key><string>Corridor</string>
  <key>CFBundleDisplayName</key><string>Corridor</string>
  <key>CFBundleIdentifier</key><string>local.corridor.ui</string>
  <key>CFBundleExecutable</key><string>CorridorUI</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>0.1</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict></plist>
PLIST
# The animation library ships as a framework; embed it and tell the binary
# where to find it.
if [ -d .build/release/Lottie.framework ]; then
  mkdir -p "$APP/Contents/Frameworks"
  cp -R .build/release/Lottie.framework "$APP/Contents/Frameworks/"
  install_name_tool -add_rpath "@executable_path/../Frameworks" "$APP/Contents/MacOS/CorridorUI" 2>/dev/null || true
  codesign --force --sign - "$APP/Contents/Frameworks/Lottie.framework" >/dev/null 2>&1 || true
  codesign --force --sign - "$APP/Contents/MacOS/CorridorUI" >/dev/null 2>&1 || true
fi
# Optional: sign with a stable identity so macOS remembers folder permissions
# across rebuilds. Example: CORRIDOR_SIGN_ID="Apple Development: ..." ./make-app.sh
if [ -n "${CORRIDOR_SIGN_ID:-}" ]; then
  codesign --force --deep --sign "$CORRIDOR_SIGN_ID" "$APP"
fi
echo "Built $(pwd)/$APP"
