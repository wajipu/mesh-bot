#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")/.." && pwd)"
APP_NAME="MeshBot.app"
OUT_DIR="${ROOT_DIR}/dist/${APP_NAME}"

COMMIT_SHA="$(git -C "${ROOT_DIR}" rev-parse --short HEAD 2>/dev/null || echo "dev")"
RAW_TAG="$(git -C "${ROOT_DIR}" describe --tags --abbrev=0 2>/dev/null || echo "0.1.0")"
APP_VERSION="${RAW_TAG#v}"
LDFLAGS="-X mesh-bot/internal/updater.Version=${APP_VERSION} -X mesh-bot/internal/updater.CommitSHA=${COMMIT_SHA} -X mesh-bot/internal/updater.DefaultRepoDir=${ROOT_DIR}"

echo "Building MeshBot v${APP_VERSION} (${COMMIT_SHA}, pure Go + MyGo)..."
cd "${ROOT_DIR}"
mkdir -p "${OUT_DIR}/Contents/MacOS" "${OUT_DIR}/Contents/Resources"
go build -ldflags "${LDFLAGS}" -o "${OUT_DIR}/Contents/MacOS/mesh-bot" ./cmd/mesh-bot
go build -ldflags "${LDFLAGS}" -o "${ROOT_DIR}/bin/mesh-bot" ./cmd/mesh-bot

if [ -f "${ROOT_DIR}/assets/AppIcon.icns" ]; then
  cp "${ROOT_DIR}/assets/AppIcon.icns" "${OUT_DIR}/Contents/Resources/AppIcon.icns"
fi

cat > "${OUT_DIR}/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleDevelopmentRegion</key>
    <string>zh_CN</string>
    <key>CFBundleExecutable</key>
    <string>mesh-bot</string>
    <key>CFBundleIconFile</key>
    <string>AppIcon</string>
    <key>CFBundleIdentifier</key>
    <string>com.meshbot.desktop</string>
    <key>CFBundleInfoDictionaryVersion</key>
    <string>6.0</string>
    <key>CFBundleName</key>
    <string>MeshBot</string>
    <key>CFBundleDisplayName</key>
    <string>MeshBot</string>
    <key>CFBundlePackageType</key>
    <string>APPL</string>
    <key>CFBundleShortVersionString</key>
    <string>${APP_VERSION}</string>
    <key>CFBundleVersion</key>
    <string>${COMMIT_SHA}</string>
    <key>LSMinimumSystemVersion</key>
    <string>13.0</string>
    <key>LSUIElement</key>
    <true/>
    <key>NSHighResolutionCapable</key>
    <true/>
</dict>
</plist>
EOF

if command -v codesign >/dev/null 2>&1; then
  codesign --force --deep --sign - "${OUT_DIR}" >/dev/null 2>&1 || true
fi

LSREG="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"
if [ -x "${LSREG}" ]; then
  "${LSREG}" -f "${OUT_DIR}" >/dev/null 2>&1 || true
fi

echo "Built: ${OUT_DIR}"
echo "Run with: open \"${OUT_DIR}\""
