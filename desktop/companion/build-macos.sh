#!/bin/sh
set -eu
if [ "$#" -ne 1 ] || [ "$(basename "$1")" != Unimi.app ]; then
    echo "用法: sh $0 /path/to/Unimi.app" >&2
    exit 2
fi
case "$1" in
    /*) app=$1 ;;
    *) app=$PWD/$1 ;;
esac
cd "$(dirname "$0")"
mkdir -p "$(dirname "$app")"
mkdir "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "NOTICES.txt" "$app/Contents/Resources/NOTICES.txt"
GOWORK=off GOTOOLCHAIN=go1.27.3 GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w" -o "$app/Contents/MacOS/Unimi" .
cat > "$app/Contents/Info.plist" <<'PLIST'
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleExecutable</key><string>Unimi</string>
    <key>CFBundleIdentifier</key><string>com.wqfc09.unimi.companion</string>
    <key>CFBundleName</key><string>Unimi</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>0.1.0</string>
    <key>CFBundleVersion</key><string>1</string>
    <key>LSUIElement</key><true/>
</dict>
</plist>
PLIST
if [ "$(uname -s)" = Darwin ]; then
    plutil -lint "$app/Contents/Info.plist"
    codesign --force --sign - "$app"
    codesign --verify --strict "$app"
else
    python3 -c 'import plistlib,sys; plistlib.load(open(sys.argv[1],"rb"))' "$app/Contents/Info.plist"
    file "$app/Contents/MacOS/Unimi" | grep -E 'Mach-O.*arm64'
fi
