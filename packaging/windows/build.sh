#!/bin/bash
# Builds Glutton's Windows downloads in two stages, so the programs can be signed in between:
#   packaging/windows/build.sh exes    VERSION HOMEPAGE   → build/windows-<arch>/Glutton/*.exe
#   packaging/windows/build.sh package VERSION HOMEPAGE   → dist/…-Setup.exe and …-portable.zip
# The installer needs Inno Setup's ISCC (on Windows); without it only the portable zips are made.
set -euo pipefail
stage="${1:?usage: build.sh exes|package VERSION [HOMEPAGE]}"
V="${2:?version}"
HOME_URL="${3:-https://github.com/}"
cd "$(dirname "$0")/../.."
LD="-s -w -X main.version=$V"
name() { [ "$1" = arm64 ] && echo ARM64 || echo x64; }
# zip, or 7-Zip where there is no zip (Git Bash on Windows)
zipdir() { # zipdir <archive> <folder>, run inside the folder's parent
  if command -v zip >/dev/null; then zip -qr "$1" "$2"; else 7z a -tzip -bso0 -bsp0 "$1" "$2"; fi
}

case "$stage" in
exes)
  go run packaging/windows/winres/main.go -version "$V" >/dev/null # icon, version details, manifest
  for arch in amd64 arm64; do
    d="build/windows-$arch/Glutton"
    mkdir -p "$d"
    CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags="$LD -H windowsgui" -o "$d/Glutton.exe" ./cmd/glutton
    CGO_ENABLED=0 GOOS=windows GOARCH=$arch go build -trimpath -ldflags="$LD" -o "$d/glutton-cli.exe" ./cmd/glutton
    sed -e "s|@VERSION@|$V|" -e "s|@HOMEPAGE@|$HOME_URL|" packaging/README.txt | sed 's/$/\r/' > "$d/README.txt"
    sed 's/$/\r/' LICENSE > "$d/LICENSE.txt"
  done
  ;;
package)
  mkdir -p dist
  iscc="${ISCC:-}"
  if [ -z "$iscc" ]; then
    for p in "/c/Program Files (x86)/Inno Setup 6/ISCC.exe" "/c/Program Files/Inno Setup 6/ISCC.exe"; do
      [ -f "$p" ] && iscc="$p" && break
    done
    command -v iscc >/dev/null && iscc=iscc || true
  fi
  for arch in amd64 arm64; do
    n=$(name $arch)
    (cd "build/windows-$arch" && zipdir "../../dist/Glutton-$V-Windows-$n-portable.zip" Glutton)
    if [ -n "$iscc" ]; then
      src=$(cd "build/windows-$arch/Glutton" && pwd -W 2>/dev/null || pwd)
      out=$(cd dist && pwd -W 2>/dev/null || pwd)
      inno_arch=x64; [ $arch = arm64 ] && inno_arch=arm64
      # Git Bash rewrites arguments that start with / into Windows paths; ISCC's switches must pass untouched.
      MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*' "$iscc" /Q "/DAppVersion=$V" "/DArch=$inno_arch" "/DSourceDir=$src" "/DOutputDir=$out" "/DHomepage=$HOME_URL" packaging/windows/glutton.iss
    fi
  done
  [ -n "$iscc" ] || echo "Inno Setup not found: made the portable zips only (the installer is built on Windows)"
  ;;
*)
  echo "unknown stage $stage" >&2; exit 2;;
esac
