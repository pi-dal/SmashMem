#!/usr/bin/env bash
set -euo pipefail

VERSION="${1:-0.1.0}"
TEAM_ID="${MACOS_TEAM_ID:-6Y2YB464VU}"
REQUIRE_DEVELOPER_ID="${REQUIRE_DEVELOPER_ID:-0}"
SKIP_NOTARIZE="${SKIP_NOTARIZE:-0}"

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="$ROOT/dist"
rm -rf "$DIST"
mkdir -p "$DIST/stage-cli" "$DIST/icon.iconset"

# Locate full Xcode DEVELOPER_DIR for xcrun notarytool & stapler.
DEV_DIR="${DEVELOPER_DIR:-}"
if [ -z "$DEV_DIR" ]; then
  for candidate in /Applications/Xcode.app/Contents/Developer /Applications/Xcode-*.app/Contents/Developer; do
    if [ -d "$candidate" ] && [ -x "$candidate/usr/bin/stapler" ]; then
      DEV_DIR="$candidate"
      break
    fi
  done
fi

# Locate Developer ID Application signing identity.
if [ -n "${MACOS_SIGN_IDENTITY:-}" ]; then
  DEV_ID="$MACOS_SIGN_IDENTITY"
else
  DEV_ID="$(security find-identity -v -p codesigning 2>/dev/null | awk -F'"' "/Developer ID Application:.*\\(${TEAM_ID}\\)/ { print \$2; exit }" || true)"
fi

if [ -z "$DEV_ID" ] && [ "$REQUIRE_DEVELOPER_ID" = "1" ]; then
  echo "ERROR: REQUIRE_DEVELOPER_ID=1 but no Developer ID Application identity found for team ${TEAM_ID}." >&2
  exit 1
fi

codesign_with_retry() {
  local attempt
  for attempt in 1 2 3; do
    if codesign "$@"; then
      return 0
    fi
    echo "codesign attempt ${attempt} failed; retrying in 2s..." >&2
    sleep 2
  done
  return 1
}

sign_binary() {
  local target="$1"
  if [ -n "$DEV_ID" ]; then
    codesign_with_retry --force --options runtime --timestamp --sign "$DEV_ID" "$target"
    codesign --verify --strict --verbose=2 "$target"
    local info
    info="$(codesign --display --verbose=4 "$target" 2>&1)"
    echo "$info" | grep -q "Authority=Developer ID Application:" || { echo "ERROR: Missing Developer ID authority on $target" >&2; exit 1; }
    echo "$info" | grep -q "TeamIdentifier=${TEAM_ID}" || { echo "ERROR: Missing TeamIdentifier=${TEAM_ID} on $target" >&2; exit 1; }
    echo "$info" | grep -q "Timestamp=" || { echo "ERROR: Missing secure timestamp on $target" >&2; exit 1; }
  else
    codesign --force -s - "$target"
    codesign --verify --strict "$target"
  fi
}

notarize_zip() {
  local zip_path="$1"
  local label="$2"
  echo "==> Submitting ${label} to Apple Notarization..."
  if [ -n "${ASC_PRIVATE_KEY_PATH:-}" ] && [ -n "${ASC_KEY_ID:-}" ] && [ -n "${ASC_ISSUER_ID:-}" ]; then
    local out_json="${zip_path}.notary.json"
    DEVELOPER_DIR="$DEV_DIR" xcrun notarytool submit "$zip_path" \
      --key "$ASC_PRIVATE_KEY_PATH" \
      --key-id "$ASC_KEY_ID" \
      --issuer "$ASC_ISSUER_ID" \
      --wait \
      --timeout 30m \
      --output-format json >"$out_json"
    cat "$out_json"
    python3 - "$out_json" "$DEV_DIR" "$ASC_PRIVATE_KEY_PATH" "$ASC_KEY_ID" "$ASC_ISSUER_ID" <<'PY'
import json, os, subprocess, sys
notary_path, dev_dir, key_path, key_id, issuer_id = sys.argv[1:6]
payload = json.loads(open(notary_path).read())
status = payload.get("status")
sub_id = payload.get("id", "")
if status != "Accepted":
    if sub_id:
        env = dict(os.environ, DEVELOPER_DIR=dev_dir)
        subprocess.run(["xcrun", "notarytool", "log", sub_id, "--key", key_path, "--key-id", key_id, "--issuer", issuer_id], env=env, check=False)
    raise SystemExit(f"Apple notarization did not return Accepted (got {status!r})")
PY
    rm -f "$out_json"
  elif command -v asc >/dev/null 2>&1; then
    local attempt
    for attempt in 1 2 3; do
      if asc notarization submit --file "$zip_path" --wait --output table; then
        return 0
      fi
      echo "asc notarization attempt ${attempt} failed; retrying in 5s..." >&2
      sleep 5
    done
    return 1
  else
    echo "ERROR: Neither ASC_* credentials nor asc CLI found for notarization." >&2
    exit 1
  fi
}

LDFLAGS="-s -w -X main.version=${VERSION}"

echo "==> Building universal smashmem CLI (darwin/arm64 + darwin/amd64)..."
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$LDFLAGS" -o "$DIST/smashmem-arm64" ./cmd/smashmem
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags "$LDFLAGS" -o "$DIST/smashmem-amd64" ./cmd/smashmem
lipo -create "$DIST/smashmem-arm64" "$DIST/smashmem-amd64" -output "$DIST/stage-cli/smashmem"
chmod +x "$DIST/stage-cli/smashmem"
sign_binary "$DIST/stage-cli/smashmem"
"$DIST/stage-cli/smashmem" version

echo "==> Building universal SmashMem Desktop (darwin/arm64 + darwin/amd64)..."
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$LDFLAGS" -o "$DIST/desktop-arm64" ./cmd/smashmem-desktop
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -ldflags "$LDFLAGS" -o "$DIST/desktop-amd64" ./cmd/smashmem-desktop

APP="$DIST/SmashMem.app"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources/Licenses"
lipo -create "$DIST/desktop-arm64" "$DIST/desktop-amd64" -output "$APP/Contents/MacOS/smashmem-desktop"
chmod +x "$APP/Contents/MacOS/smashmem-desktop"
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

echo "==> Signing SmashMem.app..."
if [ -n "$DEV_ID" ]; then
  sign_binary "$APP/Contents/MacOS/smashmem-desktop"
  codesign_with_retry --force --options runtime --timestamp --sign "$DEV_ID" "$APP"
  codesign --verify --deep --strict --verbose=2 "$APP"
else
  codesign --force --deep -s - "$APP"
  codesign --verify --deep --strict "$APP"
fi
"$APP/Contents/MacOS/smashmem-desktop" --version

CLI_TAR="$DIST/smashmem-${VERSION}-darwin-universal.tar.gz"
APP_ZIP="$DIST/smashmem-desktop-${VERSION}-darwin-universal.zip"

if [ -n "$DEV_ID" ] && [ "$SKIP_NOTARIZE" != "1" ]; then
  # Notarize Desktop App and staple ticket.
  ditto -c -k --keepParent "$APP" "$APP_ZIP"
  notarize_zip "$APP_ZIP" "SmashMem.app"
  echo "==> Stapling & assessing SmashMem.app..."
  DEVELOPER_DIR="$DEV_DIR" xcrun stapler staple "$APP"
  DEVELOPER_DIR="$DEV_DIR" xcrun stapler validate "$APP"
  spctl --assess --type execute --verbose=4 "$APP"
  rm -f "$APP_ZIP"
  ditto -c -k --sequesterRsrc --keepParent "$APP" "$APP_ZIP"

  # Notarize CLI binary (ticket lives in Apple's notary cloud for standalone Mach-O).
  CLI_ZIP="$DIST/smashmem-cli-notarize.zip"
  ditto -c -k "$DIST/stage-cli/smashmem" "$CLI_ZIP"
  notarize_zip "$CLI_ZIP" "smashmem CLI"
  rm -f "$CLI_ZIP"
else
  echo "==> Archiving without notarization (DEV_ID=${DEV_ID:-none}, SKIP_NOTARIZE=${SKIP_NOTARIZE})..."
  ditto -c -k --sequesterRsrc --keepParent "$APP" "$APP_ZIP"
fi

echo "==> Archiving release tar.gz..."
tar -czf "$CLI_TAR" -C "$DIST/stage-cli" smashmem

echo "==> Release artifacts ready:"
shasum -a 256 "$CLI_TAR" "$APP_ZIP"
lipo -info "$DIST/stage-cli/smashmem" "$APP/Contents/MacOS/smashmem-desktop"
