#!/usr/bin/env bash
# Builds the native notification helper app and installs it to
# ~/Applications/fbloop.app (override with FBLOOP_NOTIFIER_APP).
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
app="${FBLOOP_NOTIFIER_APP:-$HOME/Applications/fbloop.app}"
build="$(mktemp -d)"
trap 'rm -rf "$build"' EXIT

mkdir -p "$build/fbloop.app/Contents/MacOS"
cp "$here/Info.plist" "$build/fbloop.app/Contents/Info.plist"
swiftc -O -o "$build/fbloop.app/Contents/MacOS/fbloop-notifier" "$here/main.swift"
codesign --force --sign - "$build/fbloop.app"

mkdir -p "$(dirname "$app")"
rm -rf "$app"
mv "$build/fbloop.app" "$app"
/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -f "$app" >/dev/null 2>&1 || true
echo "Installed $app"
