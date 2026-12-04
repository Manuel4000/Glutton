# Changelog

All notable changes to Glutton. Versions follow [semantic versioning](https://semver.org).

## 2.5.0

- A Windows installer: `Glutton-…-Windows-x64-Setup.exe`. It installs for you only, with no
  administrator prompt, adds Glutton to the Start menu (and the desktop if you like), registers
  it in Settings › Apps with its icon and publisher, and uninstalls cleanly, asking whether to keep
  your settings. The zip is still there for portable use, now named `-portable.zip`.
- Release builds are ready for code signing through the SignPath Foundation (see
  `CODE_SIGNING.md`); signing switches on once it's set up.
- Each release also produces manifests for winget, Windows' package manager.

## 2.4.0

- Downloads are now one file per system: a Windows zip, a Mac disk image, Linux `.deb` and
  `.tar.gz` packages, and the browser extension. Each comes with a SHA-256 checksum and a signed
  record of where GitHub built it.
- Glutton keeps its files where each system expects them: settings in the usual settings folder,
  YouTube components and the window's cache in the local cache folder, logs in the logs folder.
  Files from earlier versions are moved there automatically.
- Settings › About Glutton lists every folder Glutton uses, with a button to open each one.
- On Windows, `Glutton.exe` carries its name, version and publisher in Properties › Details.
- The source code follows the usual Go layout: the program is in `cmd/glutton`.

## 2.3.0

- Glutton installs YouTube's components (yt-dlp, Deno, ffmpeg) itself the first time you
  download from YouTube, on Windows, macOS and Linux, each checked against its published checksum.
- Settings › YouTube components: install, update, and a check that runs each one and gives you a
  report to copy.
- A failed YouTube download offers Reinstall yt-dlp, and its error says what yt-dlp actually
  printed.
- Fixed "yt-dlp couldn't read this page (exit status 1)" on Windows, caused by passing Deno's
  location with a drive-letter colon.

## 2.2.0

- Glutton opens in its own window instead of a browser tab, without a console window on Windows.
  Closing the window quits it; unfinished downloads carry on next time.
- A Mac app (`Glutton.app`), a Windows icon, and a Linux app-menu entry.
- Pick several downloads with Shift-click and Ctrl/⌘-click; right-click for pause, resume, copy
  links, remove, or delete from disk.
- Search downloads with Ctrl/⌘+F.

## 2.1.0

- YouTube videos, Shorts and playlists, with a quality picker. Video and sound download side by
  side across many connections and are joined without re-encoding.

## 2.0.0

- First public version: multi-connection HTTP downloads, BitTorrent and magnet links, Metalink,
  automatic checksums, mirror and edge hunting, zip X-ray, the link grabber, streaming while
  downloading, and the browser extension.
