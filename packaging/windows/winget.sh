#!/bin/bash
# Writes winget manifests for a published release, ready to submit to microsoft/winget-pkgs:
#   packaging/windows/winget.sh VERSION OWNER/REPO PACKAGE.ID DIST_DIR OUT_DIR
set -euo pipefail
V="$1"; REPO="$2"; ID="$3"; DIST="$4"; OUT="$5/$V"
mkdir -p "$OUT"
url() { echo "https://github.com/$REPO/releases/download/v$V/$1"; }
sha() { sha256sum "$DIST/$1" | cut -d' ' -f1 | tr a-f A-F; }
x64="Glutton-$V-Windows-x64-Setup.exe"; arm="Glutton-$V-Windows-ARM64-Setup.exe"
[ -f "$DIST/$x64" ] || { echo "no installer in $DIST, skipping winget manifests"; exit 0; }
cat > "$OUT/$ID.yaml" <<YAML
PackageIdentifier: $ID
PackageVersion: $V
DefaultLocale: en-US
ManifestType: version
ManifestVersion: 1.6.0
YAML
cat > "$OUT/$ID.installer.yaml" <<YAML
PackageIdentifier: $ID
PackageVersion: $V
InstallerType: inno
Scope: user
UpgradeBehavior: install
Installers:
  - Architecture: x64
    InstallerUrl: $(url "$x64")
    InstallerSha256: $(sha "$x64")
  - Architecture: arm64
    InstallerUrl: $(url "$arm")
    InstallerSha256: $(sha "$arm")
ManifestType: installer
ManifestVersion: 1.6.0
YAML
cat > "$OUT/$ID.locale.en-US.yaml" <<YAML
PackageIdentifier: $ID
PackageVersion: $V
PackageLocale: en-US
Publisher: Glutton
PublisherUrl: https://github.com/$REPO
PublisherSupportUrl: https://github.com/$REPO/issues
PackageName: Glutton
PackageUrl: https://github.com/$REPO
License: MIT
LicenseUrl: https://github.com/$REPO/blob/main/LICENSE
ShortDescription: A download manager for web links, YouTube videos and torrents.
Description: Glutton downloads across many connections at once, reads YouTube with yt-dlp, runs a full BitTorrent client, and shows every decision it makes.
Tags: [download-manager, downloader, torrent, youtube, bittorrent]
ReleaseNotesUrl: https://github.com/$REPO/releases/tag/v$V
ManifestType: defaultLocale
ManifestVersion: 1.6.0
YAML
echo "winget manifests in $OUT"
