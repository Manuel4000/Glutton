# Glutton

A download manager that takes everything on offer. It handles web links, YouTube links, magnet
links, .torrent and Metalink files, all in one small program with no dependencies, plus a set of
tools that make downloading smarter rather than just harder.

- **The engine:** opens connections until your line is full and re-splits work so no slow
  connection holds up the finish. Slow connections get swapped out, and the best setup for each site
  is remembered. Torrents pull from trackers, the DHT, peer exchange, your local network and web
  seeds all at once.
- **The interface:** the mascot's open mouth shows what's being eaten and the time left. The
  download list puts every time left in large type on the right, and clicking a download opens it:
  a large countdown first, then the chunk map, the latest decisions and speed. The detail sits a
  tab away in **Under the hood** (connections, swarm, trackers, server addresses) and **Decisions**
  (the full log). It follows your system's light or dark mode and folds to a single column on a
  phone.
- **Appetite:** **Nibble**, **Feast** or **Gorge** (the default; the same as polite / fast /
  greedy). Switched under the mascot.
- **Keys:** `/` to paste, `j`/`k` to move through downloads, `space` to pause or resume, `p` to
  play, `1`–`4` for the tabs.

![Glutton downloading three files: the mascot's mouth shows the time left, the list shows each download's time left, and the open download shows its chunk map](docs/glutton.png)

<p>
  <img src="docs/glutton-dark.png" width="49%" alt="Glutton in dark mode">
  <img src="docs/zip-xray.png" width="49%" alt="Looking inside a zip and picking files">
</p>

## The toolkit

| Tool | What it does | Based on |
|---|---|---|
| **Mirror hunter** | Servers that know other copies of the file advertise them in headers. Glutton reads them and downloads from all at once. | Metalink/HTTP, RFC 6249 (`Link: rel=duplicate`) |
| **Automatic checksums** | Verifies the finished file without being asked, using whatever the server published: a `Repr-Digest` or `Digest` header, Google Cloud's hash header, or a `SHA256SUMS` / `file.sha256` file next to the download. The download’s **Under the hood** tab says which source was used. | RFC 9530, RFC 3230 |
| **Metalink** | Open a `.meta4`/`.metalink` file or link: every mirror, the checksum and per-piece hashes come in at once. | RFC 5854 |
| **Self-repair** | With per-piece hashes, a corrupted chunk (say, from a bad mirror) is found and re-downloaded on its own, not the whole file. | Metalink piece hashes |
| **Edge hunt** | Asks your system DNS plus Cloudflare's and Google's DNS-over-HTTPS for a server's addresses (different resolvers often return different CDN edges). It measures each address and steers new connections to the fastest. | DoH JSON APIs |
| **Instant start** | The first request already downloads data instead of only asking for the size, saving a round trip. | HTTP open-ended ranges |
| **Stream while downloading** | **Play** opens the file in a browser tab while it downloads. Seek anywhere and Glutton opens a connection at exactly that point (HTTP) or fetches those pieces first (torrents). The stream address also works in VLC. | Range-serving player plus engine priority |
| **Zip X-ray** | Paste a `.zip` link and choose **Look inside this zip**: Glutton reads the archive's table of contents with a couple of tiny requests. Pick files, and only those bytes are downloaded, using parallel connections for big ones. | A ZIP's central directory sits at its end |
| **Link grabber** | Paste a web page or directory listing and choose **Find files on this page**: every downloadable file, grouped by type with sizes. Tick some, or a whole category, and download. | Page parsing plus parallel HEAD requests |
| **Link patterns** | `photo[001-250].jpg`, `disk-[a-f].img`, `{amd64,arm64}/setup.exe` expand into every link. | curl-style globbing |
| **Already have it** | If a file's checksum matches one you downloaded before, it's reused instantly (hard-linked when possible) instead of downloaded again. | SHA-256 index |
| **Unpack** | **Extract** on finished .zip / .tar / .tar.gz / .tgz / .tar.bz2 / .gz files, or turn on automatic unpacking. Paths that try to escape the folder are blocked. | Go standard library |
| **Torrent file picker** | Tick only the files you want from a multi-file torrent. Pieces shared with unticked files are handled correctly. | Piece-to-file mapping |
| **YouTube** | Paste a video, short or playlist link. Glutton gets the video and sound streams with its many-connection engine, then joins them into one file without re-encoding. **Choose quality** lists every resolution with its size. | yt-dlp, ffmpeg |
| **LAN discovery** | Finds peers on your own network in the same swarm, for LAN-speed transfers. | BEP 14 |

The tools that make extra requests (mirror hunt, checksum hunt, edge hunt) can be turned off in
Settings → Smarts.

![The link grabber listing every file on a page, grouped by type](docs/link-grabber.png)

## Quick start

Download Glutton for your computer from the [latest release](../../releases/latest) and open it
like any other app. It opens in its own window, and closing the window quits it. Anything
unfinished carries on the next time you open it.

| Your computer | Download | Then |
|---|---|---|
| Windows | `Glutton-…-Windows-x64-Setup.exe` (`ARM64` for ARM PCs) | Run it. It installs for you only, with no administrator prompt, adds Glutton to the Start menu, and can be removed from Settings › Apps. Prefer not to install? Use the `-portable.zip`. |
| Mac | `Glutton-…-macOS.dmg` | Drag **Glutton** into Applications. The first time, right-click it and choose **Open**, because it isn't notarised by Apple. |
| Ubuntu, Debian, Mint | `glutton_…_amd64.deb` | Open it to install, then find Glutton in your apps. |
| Other Linux | `glutton-…-Linux-x64.tar.gz` | Unpack it and run `./glutton`; it adds itself to your app menu. |

To make sure a download is the genuine one, see [Checking a download](SECURITY.md#checking-a-download).

**About the Windows SmartScreen warning:** until Glutton's releases are code-signed (see
[CODE_SIGNING.md](CODE_SIGNING.md)), Windows may say it "protected your PC" the first time,
because it hasn't seen this file before. Choose **More info**, check that the app is Glutton, and
choose **Run anyway**.

The window is drawn by Chrome, Edge, Brave or Chromium in app mode, with a private profile of its
own: no tabs, no address bar, nothing shared with your everyday browsing. Every Windows 10 and 11
PC has Edge. Without any of these, Glutton opens in your default browser instead.

Paste a link and press Enter.

**Getting around the list:** Shift-click picks a range of downloads, Ctrl-click (⌘-click on a Mac)
adds or drops one, and right-click opens a menu for whatever is picked: pause, resume, copy links,
remove from the list, or delete from disk. `Delete` removes, `Shift+Delete` deletes from disk,
`Ctrl+A` picks everything shown, and `Ctrl+F` (⌘F) searches by name, link or channel.

### Downloads that need your login

In your browser's DevTools, open Network, right-click the request and choose **Copy as cURL**,
then paste that into Glutton. It keeps the cookies, referer and user agent, and drops the headers
that would break split downloads. Both bash and Windows cmd formats are understood.

### Browser extension (Chrome, Edge, Brave, Firefox)

1. Chrome: go to `chrome://extensions`, turn on Developer mode, click **Load unpacked**, and choose the
   `extension` folder. Firefox: go to `about:debugging` and choose **Load Temporary Add-on**.
2. In Glutton, open **Settings** and copy the **Browser extension key**.
3. Click the Glutton toolbar icon, paste the key, and click **Save and test**.

The extension is in the `extension` folder of this repository, and each release also has it as
`glutton-extension.zip` (unzip it, then load the folder).

Downloads now go to Glutton. If Glutton isn't running, the browser simply downloads the file itself.
You can also right-click any link and choose **Download with Glutton**.

## YouTube

Paste a YouTube link and press **Download**. By default you get the best quality that plays
everywhere: H.264 video with AAC sound in an MP4, up to 1080p. **Choose quality** offers every
resolution YouTube has (4K and up come as WebM), sound only as M4A, or MP3. Paste a playlist and
**Pick videos** lets you tick the ones you want. The default is in Settings › YouTube.

YouTube sends HD video and its sound as two separate streams. Glutton downloads both at once,
each across many connections in 10 MB requests (YouTube slows down bigger ones), then joins
them. The chunk map shows the video stream first, then the sound. Pausing keeps your progress, and
resuming asks YouTube for fresh stream addresses, because the old ones expire after a few hours.

YouTube needs three free components. **Glutton installs them itself** the first time you download
from YouTube (you'll see "Installing" with progress), or whenever you choose **Install all** in
Settings › YouTube components:

| Component | What for | Where Glutton gets it |
|---|---|---|
| [yt-dlp](https://github.com/yt-dlp/yt-dlp) | Reads the YouTube page and finds the streams | Its official GitHub release, checked against `SHA2-256SUMS` |
| [Deno](https://deno.com) | The JavaScript runtime yt-dlp needs for YouTube | Its official GitHub release, checked against its `.sha256sum` |
| [ffmpeg](https://ffmpeg.org) | Joins video and sound, or converts to MP3 | Windows: yt-dlp's FFmpeg builds. Mac and Linux: the newest release from [Martin Riedl's build server](https://ffmpeg.martin-riedl.de). Both checked against published SHA-256 sums |

They go in the `tools` folder inside Glutton's data folder, and Glutton's own copies are used before
any installed on your system, so an old system yt-dlp can't get in the way. **Update** fetches the
newest release; **Check components** runs each one and gives you a report to copy. If YouTube
changes something and reading a page fails, Glutton updates its copy of yt-dlp and tries again, and
a failed download offers **Reinstall yt-dlp**. For networks without internet access, set
`GLUTTON_COMPONENTS_MIRROR` to a mirror with the same layout.

Age-restricted, private and members-only videos need a signed-in account and won't download.
Only download videos you have the right to keep.

In a terminal: `glutton https://youtu.be/… --quality 720` (`auto`, `best`, `2160` … `360`,
`audio`, `mp3`).

![A YouTube download: video and sound streams downloading side by side](docs/youtube.png)

## Greedy mode

| | Polite | Fast | Greedy (default) |
|---|---|---|---|
| Max connections per file | 8 | 32 | 128, spread across every IP address the server has |
| Starting connections | 4 | 8 | 16, then doubles while speed rises more than 6% |
| Replace a connection slower than | 15% of median | 25% | 40% |
| Smallest piece it will split | 512 KB | 128 KB | 64 KB |
| Torrent peers | 80 | 200 | 500, with 100 connection attempts at once |
| Requests in flight per peer | 8+ | 16+ | 48+ (about 2 s of data) |
| Endgame: peers racing each block | 2 | 2 | 4 |
| Web-seed connections | 2 | 4 | 8 |

Measured with each connection capped at 1 MB/s on a 64 MB/s line (400 MB file):
Polite 51.1 s, Fast 18.6 s, **Greedy 10.6 s**.

Greedy still stops when a server says no. A 429 or 503 reply caps the connection count at what the
server accepted, because ignoring it gets your IP blocked, which is slower.

## Torrents

Paste a magnet link, click **Open .torrent**, drop a .torrent file on the page, or paste a link to
one. In **Settings**, **Open magnet links with Glutton** makes your browser send magnet links to the
app. They wait for you to press Download and never start on their own.

What the BitTorrent engine does, all written from scratch:

- **Finding peers from every source at once:**
  - the torrent's own trackers (HTTP and UDP) plus a refreshed list of public trackers
  - the Mainline DHT, searched with 8 parallel queries and re-searched every 90 s while short of peers
  - peer exchange, peers' DHT ports, and incoming connections
  - a port forwarded on your router through UPnP

  Private torrents automatically get trackers only, as their rules require.
- **Magnet links:** the metadata comes from several peers in parallel and is checked against the
  info hash. It's saved, so a restart never fetches it again.
- **Encryption:** encrypted connections are tried first, with automatic fallback to plain. This
  reaches peers that only accept encryption and makes the traffic harder for ISPs to detect and slow
  down. You can also set it to Require or Off.
- **Piece picking:**
  - rarest pieces first, finishing pieces already in progress before starting new ones
  - in order instead, when you choose "play while downloading"
  - request queues sized to each peer's measured speed
  - peers that stop sending are snubbed and their requests reassigned
  - in the endgame, the last blocks are raced on up to 4 peers, and the losers are cancelled
- **Web seeds:** HTTP sources listed in the torrent, fetched in parallel runs of pieces. They fill the
  pieces the swarm lacks, working from the end of the file.
- **Tit-for-tat:** while downloading, Glutton uploads only to the peers that send it the most, plus
  one rotating slot to find better partners. That's what gets you unchoked fastest.
- **Integrity:** every piece is SHA-1 checked. A peer that sends bad data gets banned. Files already
  on disk are recognised and reused.
- **After downloading:** by default Glutton stops when done. To keep sharing, set "Keep sharing
  until ratio" in Settings. Private trackers expect you to share back and may ban accounts that
  don't.

Not supported yet: uTP (peers are reached over TCP only) and BitTorrent v2-only torrents.

## Running it differently

- `glutton serve` runs Glutton in the background without a window, for a home server or NAS.
  Add `--listen 0.0.0.0:7171` to use it from other devices (the page asks for the key from
  `glutton token`), or `--open` to also open a window.
- On Windows, `glutton-cli-windows-amd64.exe` is the same program built for terminals and scripts.
- Messages are logged to `glutton.log` in the data folder.

## Terminal

```
glutton https://example.com/big.iso                    # download here, with a progress bar
glutton "magnet:?xt=urn:btih:…"                         # torrents too
glutton ubuntu.iso.torrent                             # or a .torrent / .meta4 file
glutton <url> -c 16 -o name.iso -d ~/Desktop           # 16 connections max, name, folder
glutton <url> -m https://mirror2/big.iso -m https://mirror3/big.iso   # spread over mirrors
glutton <url> --checksum sha256:9f86d08…               # verify when finished
glutton <url> --seq                                    # in order, so you can play it while it downloads
glutton <url> --limit 5M                               # cap the speed
glutton --curl "curl 'https://…' -H 'cookie: …'"       # use a copied browser request
glutton add <url>                                      # send to the running app
glutton peek https://example.com/big.zip               # list what's inside a remote zip
glutton peek https://example.com/big.zip docs/a.pdf    # pull just that file out of it
glutton grab https://example.com/downloads/            # list every file linked from a page
glutton serve --listen 0.0.0.0:7171                    # no window, e.g. on a home server
glutton token                                          # print the API key
```

Press Ctrl+C to pause. Run the same command again to resume.

## How it gets its speed

These are the best ideas from Surge, IDM, aria2 and TCP congestion control, combined and improved:

| Technique | Where it comes from | What Glutton does differently |
|---|---|---|
| Dynamic segmentation | IDM splits the largest remaining piece in half when a connection frees up | Glutton splits the piece with the **longest time left** (size ÷ that connection's speed), not the largest one. It also picks the split point so both connections should **finish at the same moment**, accounting for the new connection's setup time. A slow connection gives up most of its piece, a fast one very little. |
| Work stealing, slow-worker handling | Surge | A connection running below 25% of the median speed with more than 4 s left is closed and reopened. A new connection often takes a better route or CDN node. Connections that go silent for 20 s are replaced. |
| Adaptive connection count | Surge's adaptive concurrency | It ramps up like TCP slow start, doubling while throughput grows by more than 15%. Then it adds 2 at a time while gains stay above 5%, rolls back additions that hurt, and re-checks every 20 s. The evaluation window scales with measured latency. |
| Per-server memory | aria2's server statistics | The best connection count for each host is saved. The next download from that host starts there instead of ramping up again. |
| Respecting limits | aria2's `max-connection-per-server` | On a 429 or 503 reply, Glutton settles just below the number of connections the server accepted and honors `Retry-After`. You never have to configure this. |
| Mirrors | Surge, aria2 metalink | Each new connection goes to the mirror with the best speed per connection. Failing mirrors cool down with exponential backoff. A mirror serving a different file (size mismatch) is dropped. |
| Real parallel TCP | — | HTTP/2 is deliberately **off**. Go and browsers otherwise run every request over **one** TCP connection, which silently defeats multi-connection downloading. Sockets get 4 MB receive buffers for fast, long-distance links. |
| No merge step | IDM merges parts at the end | Space is reserved up front and each connection writes directly to its place in the file, so finishing is a rename. |
| Safe resume | — | `If-Range` with the ETag or Last-Modified date detects a file that changed on the server, instead of quietly producing a corrupt file. |

## Measured

The test server simulated a 64 MB/s line where each connection is capped at 4 MB/s (typical of real
servers). 15% of connections landed on a 300 KB/s route and there was 40 ms of latency. The file
was 400 MB, and every result was checked with SHA-256. You can run this yourself with `test/bench/`.

| Method | Time | Speed | vs curl |
|---|---:|---:|---:|
| curl (1 connection) | 100.1 s | 4.0 MB/s | 1.0× |
| wget (1 connection) | 100.1 s | 4.0 MB/s | 1.0× |
| Classic 8-way fixed split | 13.1 s to 170.9 s | 2.3 to 30.5 MB/s | 0.6× to 7.6× |
| Classic 16-way fixed split | 85.6 s | 4.7 MB/s | 1.2× |
| **Glutton, first visit to the host** | **7.6 s** | **52.7 MB/s** | **13.2×** |
| **Glutton, host learned** | **7.2 s** | **55.7 MB/s** | **13.9×** |

The fixed-split rows show why fixed splitting fails. Its speed is a lottery: when one fixed piece
lands on a slow route, the whole download waits for it (171 s in one run, 13 s in another). Glutton
re-splits that piece within seconds, so its time stays steady. The theoretical best on this line
is 6.3 s.

Glutton also passed these failure scenarios with verified checksums: a server with no range support,
an unknown file size, a server allowing only 5 connections (Glutton settled at exactly 5),
connections cut at random, a dead mirror, a mirror serving a different file, Ctrl+C and resume,
an app restart mid-download, and a speed limit.

## How it compares

| | Glutton | Surge | IDM | aria2 |
|---|---|---|---|---|
| Platforms | Win / Mac / Linux | Win / Mac / Linux | Windows only | All (command line) |
| Interface | Web app + terminal | Terminal (TUI) | Desktop | Command line (+ third-party UIs) |
| Splitting | By time left, uneven split | Work stealing | Halves the largest piece | Pieces with a minimum split size (20 MB default) |
| Connection count | Found automatically, learned per host | Adaptive | You set it | You set it (`-x`, `-s`) |
| Mirrors | Yes, with automatic failover | Yes | No | Yes (metalink) |
| Paste a browser cURL command | Yes | Yes | No | No |
| Listens on | 127.0.0.1 + key + rebinding guard | 0.0.0.0 + token by default | — | RPC only if enabled |
| BitTorrent | Yes: magnet, DHT, PEX, web seeds, encryption | No | No | Yes |
| Video sites | No | No | Yes | No |
| Price | Free, source included | Free (MIT) | Paid | Free (GPL) |

Gopeed (Go + Flutter) is the other notable open-source option. Its strengths are BitTorrent and
JavaScript extensions, not raw HTTP speed.

Not included yet: FTP, scheduling and extracting videos from sites. For video sites,
`yt-dlp --downloader aria2c` is the usual route.

## Where Glutton keeps its files

Glutton follows each system's conventions, and **Settings › About Glutton** lists these folders
with a button to open each one.

| | Windows | macOS | Linux |
|---|---|---|---|
| Settings, download list | `%AppData%\Glutton` | `~/Library/Application Support/Glutton` | `~/.config/glutton` |
| YouTube components | `%LocalAppData%\Glutton\Components` | `~/Library/Application Support/Glutton/Components` | `~/.local/share/glutton/components` |
| Window cache | `%LocalAppData%\Glutton\Window` | `~/Library/Caches/Glutton/Window` | `~/.cache/glutton/window` |
| Logs | `%LocalAppData%\Glutton\Logs` | `~/Library/Logs/Glutton` | `~/.local/state/glutton` |

Set `GLUTTON_HOME` to keep everything in one folder instead, for example on a USB stick.

**Removing Glutton:** delete the program (or `sudo apt remove glutton`), then the folders above.

## Security

Glutton listens only on your own computer, needs a random key for every request, collects
nothing, and installs components only from their official releases after checking their
checksums. [SECURITY.md](SECURITY.md) has the details, how to check a download, and how to report
a problem.

## Build from source

You need Go 1.24 or newer. There are no third-party packages.

```
go build -o glutton ./cmd/glutton
go test -race ./...
packaging/package.sh 2.5.0      # every download, into dist/
```

[CONTRIBUTING.md](CONTRIBUTING.md) explains where everything is. To test torrents locally,
`test/bench/btlab` runs a tracker and makes .torrent files; `test/bench/bench.py` is the speed
benchmark against `test/bench/testserver`.

## Releasing

Add the version's changes to the top of [CHANGELOG.md](CHANGELOG.md), then either open
**Actions › Release › Run workflow** on GitHub and type the version, or push a version tag:

```
git tag v2.5.0
git push origin v2.5.0
```

GitHub Actions runs the tests, builds one download per system (the Mac one on a Mac, so it can be
signed for local use and put in a disk image), records where each file was built, and publishes
the release with a "which file do I need?" table and the changelog.

Every push and pull request runs the tests on Linux, macOS and Windows.

## License

The code is under the [MIT License](LICENSE).
