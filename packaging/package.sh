#!/bin/sh
# Builds every download for one version into dist/, one file per system.
#   packaging/package.sh 2.4.0 [homepage-url]
# On a Mac it also makes the disk image (.dmg) and a universal app; elsewhere it makes
# one Mac zip per processor.
set -eu
V="${1:?usage: packaging/package.sh VERSION [HOMEPAGE]}"
HOME_URL="${2:-https://github.com/}"
cd "$(dirname "$0")/.."
OUT=dist
rm -rf "$OUT" build
mkdir -p "$OUT" build
LD="-s -w -X main.version=$V"
build() { CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath -ldflags="$LD $3" -o "$4" ./cmd/glutton; }
readme() { sed -e "s|@VERSION@|$V|" -e "s|@HOMEPAGE@|$HOME_URL|" packaging/README.txt > "$1"; }

# Windows: version details and icon go into the .exe
go run packaging/windows/winres/main.go -version "$V" >/dev/null
for arch in amd64 arm64; do
  name=x64; [ $arch = arm64 ] && name=ARM64
  dir="build/windows-$arch/Glutton"
  mkdir -p "$dir"
  build windows $arch "-H windowsgui" "$dir/Glutton.exe"
  build windows $arch "" "$dir/glutton-cli.exe"
  readme "$dir/README.txt"
  cp LICENSE "$dir/LICENSE.txt"
  (cd "build/windows-$arch" && zip -qr "../../$OUT/Glutton-$V-Windows-$name.zip" Glutton)
done

# Linux: a .deb for Debian, Ubuntu and friends, and a .tar.gz for everything else
for arch in amd64 arm64; do
  name=x64; [ $arch = arm64 ] && name=ARM64
  bin="build/linux-$arch/glutton"
  mkdir -p "build/linux-$arch"
  build linux $arch "" "$bin"
  t="build/linux-$arch/glutton-$V"
  mkdir -p "$t"
  cp "$bin" packaging/linux/glutton.desktop packaging/linux/glutton.png "$t/"
  readme "$t/README.txt"
  cp LICENSE "$t/LICENSE.txt"
  tar -C "build/linux-$arch" -czf "$OUT/glutton-$V-Linux-$name.tar.gz" "glutton-$V"
  if command -v dpkg-deb >/dev/null; then
    r="build/deb-$arch"
    mkdir -p "$r/DEBIAN" "$r/usr/bin" "$r/usr/share/applications" "$r/usr/share/icons/hicolor/512x512/apps" "$r/usr/share/doc/glutton"
    install -m 755 "$bin" "$r/usr/bin/glutton"
    install -m 644 packaging/linux/glutton.desktop "$r/usr/share/applications/glutton.desktop"
    install -m 644 packaging/linux/glutton.png "$r/usr/share/icons/hicolor/512x512/apps/glutton.png"
    { echo "Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/"; echo "Upstream-Name: glutton"; echo "Source: $HOME_URL"; echo; echo "Files: *"; echo "License: MIT"; echo; sed 's/^/ /; s/^ $/ ./' LICENSE; } > "$r/usr/share/doc/glutton/copyright"
    size=$(du -sk "$r/usr" | cut -f1)
    cat > "$r/DEBIAN/control" <<CONTROL
Package: glutton
Version: $V
Section: net
Priority: optional
Architecture: $arch
Installed-Size: $size
Maintainer: Glutton <glutton@users.noreply.github.com>
Homepage: $HOME_URL
Suggests: chromium | google-chrome-stable | microsoft-edge-stable | brave-browser
Description: download manager that takes everything on offer
 Glutton downloads web links, YouTube videos, magnet links and torrents
 across many connections at once, and shows every decision it makes.
 It opens in its own window and installs the YouTube components it needs
 (yt-dlp, Deno, ffmpeg) into your home folder the first time they're used.
CONTROL
    dpkg-deb --root-owner-group --build "$r" "$OUT/glutton_${V}_$arch.deb" >/dev/null
  fi
done

# macOS: Glutton.app (universal when lipo is available, which it is on a Mac)
for arch in arm64 amd64; do build darwin $arch "" "build/glutton-darwin-$arch"; done
mac() { # mac <binary> <label>
  d="build/mac-$2"; mkdir -p "$d"
  packaging/macos/make-app.sh "$1" "$d" "$V" >/dev/null
  readme "$d/README.txt"; cp LICENSE "$d/LICENSE.txt"
}
if command -v lipo >/dev/null; then
  lipo -create -output build/glutton-darwin build/glutton-darwin-arm64 build/glutton-darwin-amd64
  mac build/glutton-darwin universal
  command -v codesign >/dev/null && codesign --force --deep --sign - build/mac-universal/Glutton.app
  if command -v hdiutil >/dev/null; then
    ln -s /Applications build/mac-universal/Applications
    hdiutil create -volname "Glutton $V" -srcfolder build/mac-universal -ov -format UDZO "$OUT/Glutton-$V-macOS.dmg" >/dev/null
    rm build/mac-universal/Applications
  fi
  (cd build/mac-universal && zip -qry "../../$OUT/Glutton-$V-macOS.zip" Glutton.app README.txt LICENSE.txt)
else
  mac build/glutton-darwin-arm64 arm64
  mac build/glutton-darwin-amd64 amd64
  (cd build/mac-arm64 && zip -qry "../../$OUT/Glutton-$V-macOS-AppleSilicon.zip" Glutton.app README.txt LICENSE.txt)
  (cd build/mac-amd64 && zip -qry "../../$OUT/Glutton-$V-macOS-Intel.zip" Glutton.app README.txt LICENSE.txt)
fi

# The browser extension
(cd extension && zip -qr "../$OUT/Glutton-$V-browser-extension.zip" .)

(cd "$OUT" && sha256sum * > SHA256SUMS 2>/dev/null || shasum -a 256 * > SHA256SUMS)
rm -rf build
ls -l "$OUT"
