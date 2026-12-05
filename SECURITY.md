# Security

## Reporting a problem

Please report security problems privately through GitHub: on this repository's **Security** tab,
choose **Report a vulnerability**. Please don't open a public issue for them.

## What Glutton does, and doesn't do

- **Listens only on your own computer** (`127.0.0.1:7171`) unless you run `glutton serve --listen`
  with another address. Every request needs a random key that only your user account can read;
  requests from other websites are refused, including DNS-rebinding attempts.
- **Collects nothing.** There is no telemetry, no account and no check for updates to Glutton
  itself. Glutton contacts the sites you download from, the BitTorrent network for torrents, and
  the sources below when it installs components, or when you open Settings › Video components,
  to read each one's newest version and published checksum (nothing about you is sent).
- **Installs YouTube components only from their official releases:** yt-dlp and Deno from their
  GitHub releases, ffmpeg from yt-dlp's FFmpeg builds (Windows) or Martin Riedl's build server
  (macOS, Linux). Each file is checked against the SHA-256 checksum its project publishes before it
  is used, and installed only into Glutton's own folder.
- **Writes only to** the download folder you choose and the folders listed in Settings ›
  About Glutton, plus, on Linux, its app-menu entry (`~/.local/share/applications/glutton.desktop`
  and its icon) when it isn't installed from the `.deb`.
- **Runs without administrator rights**, and its window uses a separate browser profile, so it
  never sees your normal browsing, cookies or passwords. The browser extension reads cookies only
  for a download you send to Glutton, so that sites which need you to be signed in still work.

## Checking a download

Each release lists every file's SHA-256 checksum in `SHA256SUMS`:

```
sha256sum -c SHA256SUMS --ignore-missing          # Linux
shasum -a 256 -c SHA256SUMS --ignore-missing      # macOS
Get-FileHash .\Glutton-2.5.0-Windows-x64-Setup.exe  # Windows PowerShell; compare by eye
```

Every file also has a signed attestation recording the GitHub workflow and commit that built it:

```
gh attestation verify Glutton-2.5.0-Windows-x64-Setup.exe --repo Manuel4000/Glutton
```

Until code signing is set up ([CODE_SIGNING.md](CODE_SIGNING.md)), Windows SmartScreen and macOS
Gatekeeper warn the first time you open Glutton, because they haven't seen the file before. The
checksum and attestation above are how you can confirm the file is the one built from this
source.
