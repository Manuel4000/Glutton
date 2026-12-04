#!/bin/sh
# Wraps a Glutton binary into Glutton.app.
# usage: packaging/macos/make-app.sh <glutton-binary> <output-folder> <version>
set -e
here=$(cd "$(dirname "$0")" && pwd)
app="$2/Glutton.app"
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "$1" "$app/Contents/MacOS/glutton"
chmod 755 "$app/Contents/MacOS/glutton"
cp "$here/Glutton.icns" "$app/Contents/Resources/Glutton.icns"
sed "s/@VERSION@/$3/g" "$here/Info.plist" > "$app/Contents/Info.plist"
printf 'APPL????' > "$app/Contents/PkgInfo"
echo "made $app"
