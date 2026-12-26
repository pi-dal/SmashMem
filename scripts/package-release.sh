#!/usr/bin/env bash
set -euo pipefail

VERSION="${1:-0.1.0}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="$ROOT/dist"
rm -rf "$DIST"
mkdir -p "$DIST/stage-cli" "$DIST/icon.iconset"

LDFLAGS="-s -w -X main.version=${VERSION}"

echo "==> Building universal smashmem CLI (darwin/arm64 + darwin/amd64)..."
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$LDFLAGS" -o "$DIST/smashmem-arm64" ./cmd/smashmem
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags "$LDFLAGS" -o "$DIST/smashmem-amd64" ./cmd/smashmem
lipo -create "$DIST/smashmem-arm64" "$DIST/smashmem-amd64" -output "$DIST/stage-cli/smashmem"
chmod +x "$DIST/stage-cli/smashmem"
codesign --force -s - "$DIST/stage-cli/smashmem"
codesign --verify --strict "$DIST/stage-cli/smashmem"
"$DIST/stage-cli/smashmem" version

echo "==> Building universal SmashMem Desktop (darwin/arm64 + darwin/amd64)..."
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$LDFLAGS" -o "$DIST/desktop-arm64" ./cmd/smashmem-desktop
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags "$LDFLAGS" -o "$DIST/desktop-amd64" ./cmd/smashmem-desktop

APP="$DIST/SmashMem.app"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
lipo -create "$DIST/desktop-arm64" "$DIST/desktop-amd64" -output "$APP/Contents/MacOS/smashmem-desktop"
chmod +x "$APP/Contents/MacOS/smashmem-desktop"
mkdir -p "$APP/Contents/Resources/Licenses"
cp "$ROOT"/cmd/smashmem-desktop/assets/sunbeam/*-LICENSE.txt "$APP/Contents/Resources/Licenses/"

echo "==> Generating SmashMem.icns from 512x512 dock_icon.png..."
SRC_PNG="$ROOT/cmd/smashmem-desktop/assets/dock_icon.png"
for sz in 16 32 64 128 256 512; do
  sips -z "$sz" "$sz" "$SRC_PNG" --out "$DIST/icon.iconset/icon_${sz}x${sz}.png" >/dev/null
done
cp "$DIST/icon.iconset/icon_32x32.png" "$DIST/icon.iconset/icon_16x16@2x.png"
cp "$DIST/icon.iconset/icon_64x64.png" "$DIST/icon.iconset/icon_32x32@2x.png"
cp "$DIST/icon.iconset/icon_256x256.png" "$DIST/icon.iconset/icon_128x128@2x.png"
cp "$DIST/icon.iconset/icon_512x512.png" "$DIST/icon.iconset/icon_256x256@2x.png"
cp "$SRC_PNG" "$DIST/icon.iconset/icon_512x512.png"
iconutil -c icns "$DIST/icon.iconset" -o "$APP/Contents/Resources/SmashMem.icns"

cat <<EOF > "$APP/Contents/Info.plist"
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key>
  <string>en</string>
  <key>CFBundleDisplayName</key>
  <string>SmashMem</string>
  <key>CFBundleExecutable</key>
  <string>smashmem-desktop</string>
  <key>CFBundleIconFile</key>
  <string>SmashMem</string>
  <key>CFBundleIdentifier</key>
  <string>com.pidal.smashmem</string>
  <key>CFBundleInfoDictionaryVersion</key>
  <string>6.0</string>
  <key>CFBundleName</key>
  <string>SmashMem</string>
  <key>CFBundlePackageType</key>
  <string>APPL</string>
  <key>CFBundleShortVersionString</key>
  <string>${VERSION}</string>
  <key>CFBundleVersion</key>
  <string>${VERSION}</string>
  <key>LSMinimumSystemVersion</key>
  <string>13.0</string>
  <key>NSHighResolutionCapable</key>
  <true/>
</dict>
</plist>
EOF

codesign --force --deep -s - "$APP"
codesign --verify --deep --strict "$APP"
"$APP/Contents/MacOS/smashmem-desktop" --version

echo "==> Archiving release tar.gz and zip..."
CLI_TAR="$DIST/smashmem-${VERSION}-darwin-universal.tar.gz"
APP_ZIP="$DIST/smashmem-desktop-${VERSION}-darwin-universal.zip"
tar -czf "$CLI_TAR" -C "$DIST/stage-cli" smashmem
ditto -c -k --sequesterRsrc --keepParent "$APP" "$APP_ZIP"

echo "==> Release artifacts ready:"
shasum -a 256 "$CLI_TAR" "$APP_ZIP"
lipo -info "$DIST/stage-cli/smashmem" "$APP/Contents/MacOS/smashmem-desktop"
