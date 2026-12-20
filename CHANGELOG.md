# Changelog

All notable changes to Glutton. Versions follow [semantic versioning](https://semver.org).

## Unreleased

- **File hosts (Katfile, Rapidgator and the like) work through the browser extension.** Their links
  only work for the browser that waited for them, and on a free account allow one connection.
  - A link pasted into Glutton got the host's web page back, which Glutton saved as the file. Now a
    web page where a file was expected stops the download with what happened, what the page
    says ("please wait", "limit reached"), and how to get the file: let the extension take it.
  - Through the extension, Glutton's extra connections got the host's "one download at a time" page
    with status 200, which Glutton read as the file having changed on the server, and gave up.
    Now Glutton sees the host allows one connection, finishes on that one (it carries on through
    the parts the others couldn't fetch), and remembers the host for next time.
  - The extension now cancels the browser's own download before handing it over, after checking
    Glutton is running, so the browser isn't still holding the host's one connection. If Glutton
    turns it down, the browser starts it again.

## 2.10.0

- **Links that expire part way no longer wither.** Signed links (Amazon S3, Cloudflare R2, Google
  Cloud Storage, CloudFront, Azure, and the sites built on them) stop taking new requests at a set
  time, while connections already open keep streaming. Glutton used to carry on replacing "slow"
  connections and splitting work off, and every new request was refused, so each replacement
  threw away a connection it could never get back and the download slowed to a stop. Now, as soon
  as a new connection is refused while others still stream, or the link's own signature says its
  time is up, Glutton keeps every open connection, replaces and splits nothing more, and a
  connection that finishes its piece carries straight on into the next one if nobody else can
  fetch it (its request already covers those bytes). Glutton also says up front when a link is
  signed to stop working. If bytes are left that no open connection can reach, the download stops
  with how much is left, and **Use a new link** takes a fresh link for the same file and carries on,
  keeping everything already downloaded (it checks the size and version, so another file can't be
  stitched in).
- **No more pointless replacements under a total cap.** Once Glutton has worked out that the server
  caps the download's total speed, a slow connection is only replaced if it has all but stopped:
  the connections share one speed, so a replacement can't be faster, and it costs a new request.

- **Hugging Face.** Paste a model, dataset or space, or a folder in one, and **Pick files** lists
  everything in it with sizes, grouped into weights, data, config and the rest. What you tick goes
  into a folder named after the repository, keeping its folders, each file at full speed, and
  every big file is checked against the SHA-256 the Hub publishes. A link to one file works too:
  its page now downloads the file rather than the page, checked the same way. Gated and private
  repositories use your access token, from Settings › Browser & identity, `HF_TOKEN`, or the one
  `huggingface-cli login` saved; it goes only to Hugging Face, never to the servers that serve the
  files or to a mirror. `HF_ENDPOINT` mirrors (hf-mirror.com) work. In a terminal,
  `glutton hf <url>` lists the files and `glutton hf <url> '*.safetensors' config.json` downloads
  the ones that match, skipping any already there.

- **Much faster on Windows.** Glutton sized each new file up front, and NTFS then writes zeros
  over everything before the first byte a connection writes far into the file, while that
  connection waits. The second connection starts half way through, so every download began
  with a stall, and much of the file was written twice: zeros first, then the data. On a GitHub
  Windows machine the first byte written 4 GB into a new file took 25 seconds. Files are now
  sparse on Windows, as torrent clients make theirs: that write takes half a millisecond, and a
  512 MB download from a local server went from 3.5–4.3 seconds to 0.3–0.5 seconds.
  Torrents, which write pieces all over their files, benefit the same way, and files from
  torrents you only partly picked no longer fill with zeros.
- **A power cut can't damage a download any more.** Writes sit in the computer's memory for a
  few seconds before reaching the disk, and a crash or power cut loses them. Glutton saved its
  progress without waiting for them, so after a crash it could resume past a stretch the disk
  never got, and the finished file would quietly hold zeros there. Now progress is only saved
  once the system confirms those bytes are on disk: every couple of seconds while downloading
  (a 1 GB download at gigabit speed on Windows ran no slower), and exactly once you pause, in
  the background so pausing stays instant. The same goes for torrent pieces, and for the pieces
  of a video stream: a resume fetches again any piece that wasn't confirmed.
  - The download list and settings are written whole, flushed, and only then swapped in, with
    the previous copy kept beside them. A damaged one (from a disk fault or a slip while editing
    it by hand) is set aside as `.damaged` and the previous copy is used, instead of Glutton
    starting with an empty list and overwriting it. Damaged settings no longer reset to zeros
    either: you get the defaults.
- **Not enough space? Glutton says so before it starts,** with how much the file needs and how
  much is free, instead of failing part way through. If the disk fills up anyway, the download
  stops with "the disk is full", and Try again picks up where it stopped. On Linux the space is
  now reserved when a download starts.
- **Fixed: big torrents with many files stopped with "file already closed".** With more than 256
  files Glutton closed every open file to make room, including ones other connections were
  writing to at that moment. It now closes only files nobody is using, least recently used first.
- **The window does far less while nothing happens.** With 500 finished downloads in the list
  and nothing running, the app used about 12% of a CPU core redrawing everything twice a second,
  and the download map redrew itself 60 times a second whenever a download's details were open.
  Now Glutton sends only the downloads that changed, only redraws rows whose text changed, stops
  the map when nothing on it moves, and draws nothing while the window is minimized: about 1%.
- **Shortest first no longer jumps at a blip.** Its trial (do the other downloads lend this one
  their bandwidth?) could be won by a single second of catch-up after a brief stall; the gain now
  has to hold for two seconds in a row.
- **Pausing is instant.** It used to wait for the download's background checksum to catch up
  with what was already written, which on Windows took up to 3 seconds on a fast line; now it
  takes a millisecond. Pause all no longer stops downloads one at a time (starting queued ones
  in between): the queue is paused first, and running downloads stop together.
- **The command line resumes after a crash too.** `glutton <url>` saves its progress every couple
  of seconds, so running the same command again resumes after a killed process, a closed
  terminal or an error like a full disk, not just after Ctrl+C.
- **Easier to read and to hear.** Pink and gold labels in the decisions list, small grey text,
  errors and "done" ticks were below the WCAG contrast minimum on the mint background (the pink
  at 1.6:1); they're now at least 4.5:1. A screen reader no longer re-reads the speed panel twice
  a second, and a download that fails is announced, as finished ones already were.
- **Fixed (Windows):** removing a download and deleting its file straight after pausing it could
  fail because Glutton was still reading the file in the background; so could moving or deleting
  a file that had just finished. Background reads no longer get in the way, and a paused
  download stops its background hashing at once (the next run starts it over anyway).
- **Fixed: a crash** if Glutton looked for a video component (ffmpeg, yt-dlp, Deno) at the
  moment another one finished installing: the lookup wrote into a list the install had just
  cleared.
- **Fixed (Windows): torrents could refuse to start** with "cannot open a BitTorrent port … access
  permissions" on PCs with Hyper-V, WSL or Docker. Those reserve blocks of about a hundred ports,
  often different ones after each restart; when Glutton's remembered port fell in one it tried
  the next 20, all in the same block. It now tries a few neighbours, then random ports below
  the range Windows reserves from, then any free port, and remembers the one that works.
- **Fixed (Windows):** finding peers on your own network didn't hear other torrent programs on
  the same PC. Go turns multicast loopback off, and on Windows that setting filters what a socket
  receives rather than what it sends.
- **Fixed:** a server file name like `a:b.txt` lost its `a:` on Windows (read as a drive), but
  not elsewhere; names are now cleaned the same way everywhere. The decisions panel of a
  download with no decisions noted squeezed its message into one word per line, and said "the
  first decision is moments away" even when the download had long finished.

- **Finishes as soon as the last byte lands.** Glutton used to wait for its running checksum to
  catch up before calling a download done, even when there was no published checksum to check
  it against: about half a second per 512 MB on this test machine, and seconds on PCs without
  SHA instructions or on very fast lines. With nothing to verify it now finishes at once and
  completes that hash afterwards, for "you already have this file". Connections that finish also
  wake the controller, instead of it noticing on its next tick. On an unlimited local server:
  565 MB/s before, 930 MB/s after; the wait after the last byte went from 535 ms to 73 ms.
  Downloads with a checksum to verify still verify it before they're done.
- **Hardened against what strangers can send.** Every parser that reads data from a server, a
  peer, a tracker, the DHT or the local network now has a fuzz test (some 10 million mutated
  inputs so far, none of them crashing). Along the way:
  - File names from servers, archives, torrents and magnet links can no longer be Windows device
    names in disguise (`CON.tar.gz`, `COM9.txt`, `LPT¹`) or end in a dot or space (which Windows
    drops, so the name would mean another file); long names are cut between characters.
  - A torrent whose file sizes were chosen to wrap around the 64-bit limit is refused; it used to
    pass the size check while describing files of absurd sizes.
  - A server's `Content-Range` that runs backwards or past the end is refused (it could make a
    connection read nothing and ask again, forever); `Retry-After` is kept between 0 and a day;
    a zero-length HLS byte range is refused; trackers can't make Glutton announce more often than
    every 30 seconds, or overflow the interval.
  - Speed limits like `-5M`, `NaN` or `Inf` are refused instead of becoming a negative limit.
  - `img[001-120].jpg` patterns expand about 70 times faster, and never past 5,000 links.
- **One bug can't take down every download.** A bug hit while handling one peer's message, a DHT
  packet or a local announcement drops just that input, and one hit inside a download's
  connection stops just that download, with an error asking for a report. (If the bug strikes
  while a lock is held, it still crashes, as before: recovering then would leave things locked.)
- **See what Glutton has learned about each site.** Settings › Appetite lists every site it
  remembers, with the connection count it will start from and when it learned it, and a Forget
  button for each one (Forget all is still there).
- **A network stall no longer talks the speed test out of more connections.** If nothing arrives
  on any connection for a while (Wi-Fi dropping out, a hiccup on the route) just after Glutton
  added connections, it used to blame the new connections ("more connections stopped helping,
  -44%") and settle lower for the rest of the download. It now notices the dead time, says it's a
  stall, and measures again before changing anything.
- The sidebar no longer says "nothing eaten yet today" while downloads are flowing; until one
  finishes, it says when the first will be ready. On a narrow window, the download list's filters
  move to their own line instead of running off the edge.
- **Fixed:** a video that streams in pieces (HLS or DASH) showed 0 connections while it was
  fetching several pieces at once, and a peak of 1 when it finished. Pieces in flight now count.
- **Fixed:** installing or updating two video components at the same moment (Install all) could
  leave one of them showing "update" again straight afterwards: the two installs each rewrote
  the file of install notes, and the second could restore the first one's old note. The notes
  are now read and written in one step, and written whole or not at all.

## 2.9.0

- **Settings, one section at a time.** A rail of sections on the left, each with a one-line
  readout of how it's set ("Gorge, capped at 20M/s", "Using 2 together", "1 update ready"),
  and one section beside it instead of one long scroll. On phones the sections become tabs.
  Arrow keys move between sections, and a note says when there are unsaved changes.
- **Components know when they're current.** Settings › Video components shows each one's
  version and whether it's up to date, by comparing the checksum of what was installed with
  the one each project publishes for its newest release. Update buttons appear only when
  there's something newer ("Update to 2026.11.23"); otherwise there's a quiet Reinstall. The
  check runs when you open that section (the answer is kept for six hours) or when you press
  Check for updates.
- **Copy report.** Right-click a download (or use its ⋯ menu) and choose Copy report: everything
  Glutton saw and decided, as text to paste into a bug report: speed second by second, each
  connection, sources, the diagnosed limit, and every event. The link is cut to its host, so no
  path, file name or signed key goes with it.
- **The speed diagnosis works on servers that refuse requests.** It used to be skipped for 30
  seconds after any 429, so on such servers it never ran; it now counts only the connections
  actually streaming, and says when the total is capped (more connections won't help). It
  also compares against its most recent readings first (the oldest can still be ramping up),
  and works while connections dwindle as well as while they grow.
- **Fixed: rate-limited servers.** A server that refuses requests (429) rather than
  connections no longer talks a download down to one connection: a refusal that comes while
  fewer connections are streaming than the server has already allowed can't be about the
  number of connections, so it no longer lowers the cap. What's remembered for the site is
  how many connections the server actually let stream, not how many were asked for, so the
  next download doesn't open with a burst it will refuse. A refusal on the very first request
  is waited out instead of failing the download, refusals no longer count toward "too many
  failures", and the log sums them up every 20 seconds instead of a line per connection.
- **Fixed:** updating Deno on Windows failed with "isn't listed in the release's checksum
  file". Deno publishes Windows checksums in PowerShell's format, which Glutton now reads.
- Bug reports have a template that asks for the copied report.

Upgrading: an ffmpeg that an older Glutton installed shows "can't tell if it's current" until
it's updated once (Settings › Video components › Update); after that it's checked like the rest.

## 2.8.0

- **Streams in pieces, tuned like connections.** HLS playlists and now DASH fragment lists (some
  Facebook and Vimeo videos) are fetched many pieces at a time: 8 at first, doubling while the
  speed climbs, up to 64 in Gorge (Nibble 2–4, Feast 4–16).
- **Polite when told off.** A "too many requests" (429/503) on a piece hands it back, settles on
  what the server is actually serving and waits as long as it asks, instead of failing the video.
- **Resuming never mixes versions.** Kept pieces carry a fingerprint of their playlist; if the
  site sends a different one, Glutton starts that stream over.
- **Proxies.** Settings › Browser & identity › Proxy takes `http://`, `https://` and `socks5://`
  proxies (`socks5h://` lets the proxy look up names too), or `direct` to ignore the system's.
  Downloads, video pages, component installs and torrent trackers use it; torrent peers connect
  directly. `--proxy` does the same in the terminal, for one run.
- **`go install` works:** `go install github.com/Manuel4000/Glutton/cmd/glutton@latest`.
- Glutton has a website, with `llms.txt` and a sitemap, and each release now puts its version
  number on it.
- Fixed: a torrent peer that connected while Glutton was checking existing files only heard
  about the pieces checked so far, and could stall on the rest. Pieces found later are now
  announced to everyone already connected.

## 2.7.0

- **Video from far more sites.** Glutton recognises dozens of video sites from the link (Vimeo,
  Twitch, X, SoundCloud, Reddit, Bandcamp and more), and for any other web page a new
  **Look for a video** button asks yt-dlp, which reads many hundreds of sites. Sound-only sites
  get the best sound, and Settings' "YouTube components" are now "Video components".
- **HLS streams on Glutton's own engine.** Videos that only come as a playlist of segments
  (`.m3u8`) are fetched 16 segments at a time, AES-128 decrypted as they land, with stragglers
  raced on a second connection, then stitched and put into an MP4 without re-encoding. Pausing
  keeps every finished segment. A bare `.m3u8` link works too. Plain files are still preferred
  when they offer the same quality, because they split better.
- Messages from a video's streams stay in the Decisions tab after the streams are joined.
- A head-to-head benchmark against Gopeed runs on GitHub (Actions › Compare with Gopeed).

## 2.6.0

- **Every network at once.** Connected to Wi-Fi and Ethernet, or Wi-Fi and a phone? Tick both in
  Settings › Networks and Glutton pins each connection to one of them, sending new ones to
  whichever is delivering more. Their speeds add up. A Test button shows whether each network
  reaches the internet. Recognised VPNs and tunnels are left out, and Settings warns when your
  internet goes through one, so nothing goes around it by accident.
- **Tail racing.** The last bytes of a download no longer wait for a slow or stalled connection:
  a spare connection fetches the same bytes, and whichever finishes first wins. A connection
  that froze at 99% for 15 seconds now costs about one.
- **Shortest first.** When downloads share one bottleneck, the one closest to finishing gets the
  others' bandwidth, so it lands sooner without the others landing later. Glutton runs a short
  trial first and keeps the arrangement only if it really helps; downloads from different
  servers keep full speed.
- **A wider edge hunt.** Glutton now also asks Google's DNS which servers it would give people
  in nine other regions around the world, includes IPv6 addresses when you have IPv6, times a
  connection to every address it finds, and skips the ones that don't answer.
- **It names the server's speed limit.** From its own measurements Glutton tells a cap on each
  connection ("about 1.0 MB/s per connection — more connections means more speed") from a cap on
  the total ("more connections won't help"), says so in the Decisions tab, and in the second case
  goes back to fewer connections: same speed, less load.
- **Checksums are ready when the download is.** The finished start of the file is hashed while
  the rest arrives, so verifying a large download takes milliseconds instead of reading it all
  back. The SHA-256 for "already ate that" comes for free.
- **One TLS session for all connections.** After the first full handshake to a server, the rest
  resume it and skip the certificate exchange. Under the hood shows how many resumed.
- **The kernel's view of each connection** (Linux): Under the hood shows each connection's round
  trip and out-of-order packets, and a connection that's both slow and taking a long way round
  is replaced before its speed alone would give it away.
- When Glutton lowers the number of connections, the extra ones now close right away instead of
  lingering until their piece is done.
- Fixed: in Gorge mode, connections didn't get their 4 MB receive buffer.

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
