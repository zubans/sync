#!/bin/sh
# Сборка build/пИсалка.app: menu-bar приложение «пИсалка» из SyncRecorderCore + SwiftUI-оболочка.
# Подпись ad-hoc: для локального пользования достаточно, TCC-разрешения привяжутся к bundle ID.
set -eu
cd "$(dirname "$0")/.."

swift build -c release
BIN=$(swift build -c release --show-bin-path)
APP=build/пИсалка.app

rm -rf "$APP"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp "$BIN/SyncRecorder" "$APP/Contents/MacOS/SyncRecorder"

# Иконка: Resources/AppIcon-1024.png -> AppIcon.icns (набор размеров macOS).
ICONSET=$(mktemp -d)/AppIcon.iconset
mkdir -p "$ICONSET"
trap 'rm -rf "$(dirname "$ICONSET")"' EXIT
sips -z 16 16 Resources/AppIcon-1024.png --out "$ICONSET/icon_16x16.png" >/dev/null
sips -z 32 32 Resources/AppIcon-1024.png --out "$ICONSET/icon_16x16@2x.png" >/dev/null
sips -z 32 32 Resources/AppIcon-1024.png --out "$ICONSET/icon_32x32.png" >/dev/null
sips -z 64 64 Resources/AppIcon-1024.png --out "$ICONSET/icon_32x32@2x.png" >/dev/null
sips -z 128 128 Resources/AppIcon-1024.png --out "$ICONSET/icon_128x128.png" >/dev/null
sips -z 256 256 Resources/AppIcon-1024.png --out "$ICONSET/icon_128x128@2x.png" >/dev/null
sips -z 256 256 Resources/AppIcon-1024.png --out "$ICONSET/icon_256x256.png" >/dev/null
sips -z 512 512 Resources/AppIcon-1024.png --out "$ICONSET/icon_256x256@2x.png" >/dev/null
sips -z 512 512 Resources/AppIcon-1024.png --out "$ICONSET/icon_512x512.png" >/dev/null
sips -z 1024 1024 Resources/AppIcon-1024.png --out "$ICONSET/icon_512x512@2x.png" >/dev/null
iconutil -c icns "$ICONSET" -o "$APP/Contents/Resources/AppIcon.icns"

cat > "$APP/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleName</key><string>пИсалка</string>
    <key>CFBundleDisplayName</key><string>пИсалка</string>
    <key>CFBundleIdentifier</key><string>com.example.contactsync.macrecorder</string>
    <key>CFBundleExecutable</key><string>SyncRecorder</string>
    <key>CFBundleIconFile</key><string>AppIcon</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>0.1.0</string>
    <key>CFBundleVersion</key><string>1</string>
    <key>LSMinimumSystemVersion</key><string>14.0</string>
    <key>LSUIElement</key><true/>
    <key>NSHighResolutionCapable</key><true/>
    <key>NSMicrophoneUsageDescription</key><string>пИсалка записывает ваш микрофон во время созвона, чтобы вместе с голосами собеседников сохранить разговор в базу знаний или в папку записей.</string>
</dict>
</plist>
PLIST

codesign --force --sign - "$APP"
echo "Готово: $APP"
echo "Установка: cp -R $APP /Applications/  (или make mac-recorder-install из корня репозитория)"
