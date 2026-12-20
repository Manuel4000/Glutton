<p align="center">
  <img src="docs/banner.png" alt="Glutton: an engraving of a man with an impossibly wide mouth, about to eat a pink rat off a gold fork" width="100%">
</p>

<p align="center">
  <a href="../../releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/Manuel4000/Glutton?style=flat-square&label=release&color=d6a632"></a>
  <a href="../../actions/workflows/test.yml"><img alt="Tests" src="https://img.shields.io/github/actions/workflow/status/Manuel4000/Glutton/test.yml?branch=main&style=flat-square&label=tests"></a>
  <img alt="Written in Go with no dependencies" src="https://img.shields.io/badge/Go-zero%20dependencies-93c4a9?style=flat-square">
  <img alt="Windows, macOS and Linux" src="https://img.shields.io/badge/runs%20on-Windows%20·%20macOS%20·%20Linux-111311?style=flat-square">
  <a href="LICENSE"><img alt="MIT License" src="https://img.shields.io/badge/license-MIT-111311?style=flat-square"></a>
</p>

# Glutton

**A download manager with no table manners.**

Most download managers ask a server for a file. Glutton asks for it up to 128 times at once,
from every address the server answers to, keeps the fastest connections, shoots the slow ones,
and hands their leftovers to whoever is eating fastest. It asks three different DNS services
where the server *really* is, then asks again pretending to live on the other side of the world.
It races the last bytes of every download on two connections and cuts the loser. Got Wi-Fi and
a phone? It eats through both. It reads a zip file's table of contents from across the internet
so it only has to swallow the parts you want.

It's the reason servers have rate limits. It respects them anyway: getting banned is slower.

Links, magnets, torrents, Metalinks, the insides of zip files, and video from YouTube and the many other sites yt-dlp reads. One small program,
zero dependencies, and it shows you every bite.

**[Download it for Windows, Mac or Linux](../../releases/latest)** &nbsp;·&nbsp;
[How the greed works](#how-the-greed-works) &nbsp;·&nbsp; [Benchmarks](#benchmarks) &nbsp;·&nbsp;
[Is this allowed?](#is-this-allowed)

![Glutton eating four Linux ISOs at once. The open one has 128 connections, its chunk map is full of pink squares being written at the same time, and the latest moves read: a finished connection took 2.5 MB of a slow one's piece, and a slow connection was replaced](docs/glutton.png)

## The first ten seconds of a download

| When | What Glutton is doing |
|---|---|
| 0 ms | Asks for the whole file and **starts writing the bytes that come back**. Other tools spend this round trip just asking how big the file is. |
| 0 ms | Asks your DNS, Cloudflare's and Google's where the server lives, then asks Google again **as if it lived in nine other places around the world**. CDNs give each a different answer. Glutton times a handshake to every address, drops the dead ones, and every live one becomes a target. |
| 0 ms | Reads the reply's headers for mirrors (RFC 6249) and a checksum (RFC 9530), and looks for a `SHA256SUMS` file sitting next to the download. |
| ~0.3 s | 16 connections, each taking a slice of whatever has the longest time left. |
| 1–6 s | Every few round trips it measures. While speed keeps climbing more than 6%, it **doubles**: 16, 32, 64, 128. When doubling stops paying, it adds an eighth at a time, and backs off if speed drops. |
| any time | A connection doing less than 40% of the median, with more than 4 seconds of work left, is **closed and replaced**. Fresh connections often land on a better route. |
| any time | A connection that finishes early **steals** half-eaten work from the slowest one, split so both finish at the same instant. |
| any time | With two networks ticked (Wi-Fi and Ethernet, or a phone), each new connection goes over **whichever network is delivering more**. |
| the last seconds | Nothing left worth splitting, and one connection is crawling? A spare connection **races it for the same bytes**. Whichever gets there first wins; the other is cut. |
| the end | No merge step: every connection wrote straight into its place in a file sized up front. The checksum was **computed while the bytes came in**, so checking it takes milliseconds. Then Glutton **remembers how many connections this server liked**, so the next download starts there. |

You can watch all of it happen: the chunk map shows every byte being eaten, and the
**Decisions** tab logs every choice in plain words ("Replaced slow connection #18 (7.8 KB/s vs
29.3 KB/s median) — a fresh one may get a better route").

<p>
  <img src="docs/glutton-dark.png" width="49%" alt="Glutton in dark mode">
  <img src="docs/link-grabber.png" width="49%" alt="The link grabber listing every file on a page, grouped by type">
</p>

## Benchmarks

![A bar chart: curl and wget take 100.1 seconds, a 16-way fixed split 85.6 seconds, an 8-way fixed split between 13.1 and 170.9 seconds, and Glutton 7.6 seconds, or 7.2 once it remembers the host](docs/benchmark.png)

| Method | Time | Speed | vs curl |
|---|---:|---:|---:|
| curl (1 connection) | 100.1 s | 4.0 MB/s | 1.0× |
| wget (1 connection) | 100.1 s | 4.0 MB/s | 1.0× |
| Classic 8-way fixed split | 13.1 s to 170.9 s | 2.3 to 30.5 MB/s | 0.6× to 7.6× |
| Classic 16-way fixed split | 85.6 s | 4.7 MB/s | 1.2× |
| **Glutton, first visit to the server** | **7.6 s** | **52.7 MB/s** | **13.2×** |
| **Glutton, server remembered** | **7.2 s** | **55.7 MB/s** | **13.9×** |

A 400 MB file over a simulated 64 MB/s line where each connection is capped at 4 MB/s (typical of
real servers), 15% of connections land on a 300 KB/s route, and every request has 40 ms of
latency. The theoretical best is 6.3 s. Every result was checked with SHA-256, and you can rerun
it all with `test/bench/`.

Fixed splitting is a lottery: one piece lands on a slow route and the whole file waits for it
(171 s in one run, 13 s in the next). Glutton re-splits that piece within seconds, so it doesn't
care which route it gets.

### Against Gopeed

Same 400 MB file, same simulated servers, on GitHub's machines, with
[Gopeed](https://github.com/GopeedLab/gopeed) v2.0.0 built from its source. Median of 3 runs,
taking turns to go first, every file checked against its SHA-256. Glutton started fresh each
time, with nothing remembered about the server.
([The run](https://github.com/Manuel4000/Glutton/actions/runs/47375032603), and
[the script](test/bench/compare.py): rerun it from Actions › Compare with Gopeed.)

| Situation | Glutton | Gopeed (its default, 16 connections) | Gopeed, 128 connections | curl |
|---|---:|---:|---:|---:|
| 15% of connections on a slow route | **7.5 s** | 12.3 s | 8.4 s | 100.1 s, or over 10 minutes when it landed on the slow route |
| Clean server, nothing to outsmart | 6.7 s | 6.7 s | **6.4 s** | 100.1 s |
| Connections cut at random | **6.7 s** | 9.8 s | 7.3 s | failed every time |
| Server allows 8 connections, says 429 above that | **14.4 s** | 16.9 s | 71.7 s | 100.1 s |

On a clean server, Gopeed at 128 connections wins by 0.3 s: it starts at 128, while Glutton
spends a few round trips finding out how many the server wants. The same caution is why
Glutton keeps to the strict server's 8, where 128 connections from the start take five times
longer. The theoretical best is 6.3 s for the first three and 12.5 s for the strict server.

Newer tricks, measured against the test servers in `internal/engine`:

| Situation | Result |
|---|---|
| A connection freezes for 15 s at 99% of a 16 MB file | 2.1 s with tail racing, 10–11 s without |
| 15 MB over two networks, one at 3 MB/s and one at 2 MB/s | 3.5 s; the faster network alone needs at least 5 s |
| A 48 MB download with a known SHA-256 | Verified 21 ms after the last byte, instead of reading 48 MB back |
| 16 connections to one HTTPS server | 1 full TLS handshake, 15 resumed |
| Two downloads on one 8 MB/s line, 20 MB and 40 MB | The 20 MB one lands at 4.5 s instead of 5.5 s, the 40 MB one at the same time as before (with the trial shortened to suit a short test) |

It also passed, with verified checksums: a server without range support, an unknown file size, a
server that allows only 5 connections (Glutton settled at exactly 5), connections cut at random,
a dead mirror, a mirror serving a *different* file, Ctrl+C and resume, a restart mid-download,
and a speed limit.

## Appetite

There are three settings, under the mascot. The default is the one you'd expect.

| | Nibble | Feast | **Gorge** (default) |
|---|---|---|---|
| Connections per file | up to 8 | up to 32 | **up to 128**, spread over every address the server has |
| Starts with | 4 | 8 | 16 |
| Keeps doubling while speed rises more than | 25% | 15% | 6% |
| Replaces connections slower than | 15% of the median | 25% | 40% |
| Gives up on a silent connection after | 30 s | 20 s | 10 s |
| Smallest piece it bothers to split | 512 KB | 128 KB | 64 KB |
| Torrent peers | 80 | 200 | 500, dialling 100 at once |
| Requests in flight per peer | 8+ | 16+ | 48+ (about 2 s of data) |
| Peers racing each final torrent block | 2 | 2 | 4 |
| Web-seed connections per torrent | 2 | 4 | 8 |
| Races a straggling last piece on a spare connection | never | up to 4 MB | up to 16 MB |
| Measured: 400 MB, 1 MB/s per connection | 51.1 s | 18.6 s | **10.6 s** |

## Everything it eats

| | What it does | Built on |
|---|---|---|
| **Links** | Splits across adaptive connections, steals work, replaces slow routes, learns each server. | HTTP ranges, `If-Range` |
| **Torrents & magnets** | A complete BitTorrent client, written from scratch: trackers, DHT, peer exchange, your local network and web seeds, all at once. | BEP 3, 5, 6, 9, 10, 11, 14, 15, 19, 47 |
| **Zip X-ray** | Reads a remote zip's table of contents in two tiny requests. Pick files; only their bytes are downloaded. | The ZIP central directory |
| **Hugging Face** | Paste a model, dataset or space (or one of its folders): pick its files, which keep the repository's folders, each eaten at full speed and checked against the Hub's SHA-256. Gated and private repositories use your token. | The Hub's API, `HF_ENDPOINT` mirrors |
| **Link grabber** | Paste a web page: every downloadable file on it, grouped by type, with sizes. | Page parsing, parallel HEAD |
| **Patterns** | `photo[001-250].jpg`, `disk-[a-f].img`, `{amd64,arm64}/setup.exe` | curl-style globs |
| **Mirror hunter** | Servers that know other copies say so in their headers. Glutton listens, and eats from all of them. | RFC 6249, Metalink (RFC 5854) |
| **Edge hunter** | Three DNS resolvers, plus Google's answers for nine other regions, IPv6 too. Every edge is timed, and new connections go to the fastest. | DNS-over-HTTPS, EDNS Client Subnet |
| **Every network at once** | Wi-Fi plus Ethernet, or plus a phone: tick them in Settings and their speeds add up. | Per-socket interface binding |
| **Tail racing** | The last piece never waits on a stalled connection: a second one fetches the same bytes, first one wins. | Frontier-based writes |
| **Shortest first** | Downloads sharing your line take turns at the front, nearest-to-done first, so each lands sooner. Only if a trial shows it helps. | SRPT scheduling |
| **Automatic checksums** | Verifies the file against whatever the server published, without being asked, and hashes it while it downloads, so there's no wait at the end. | RFC 9530, RFC 3230, `x-goog-hash`, `SHA256SUMS` |
| **Self-repair** | With per-piece hashes, a corrupted chunk (say, from a bad mirror) is re-fetched alone. | Metalink piece hashes |
| **Play while eating** | Play a video while it downloads. Seek anywhere, and a connection opens exactly there. | Range-serving player + engine priority |
| **Already ate that** | A file whose checksum matches one you already have is reused instantly. | SHA-256 index, hard links |
| **Copy as cURL** | Paste a request copied from your browser's DevTools, and downloads that need your login just work. | bash and cmd formats |
| **Video sites** | YouTube, Vimeo, Twitch, SoundCloud, X and the many other sites yt-dlp reads, playlists too, up to 8K. Separate video and sound are eaten at once and joined without re-encoding. Streams that come in pieces (HLS `.m3u8`, or DASH) are fetched many pieces at a time, tuned like connections (8 at first, up to 64), AES-128 decrypted as they land, with stragglers raced. | yt-dlp, Deno, ffmpeg (installed for you) |

## How the greed works

For the people who scrolled straight here.

### Splitting by time left, not by size

When a connection frees up, IDM halves the *largest* remaining piece. Glutton splits the piece
with the **longest time left** (bytes remaining ÷ that connection's measured speed), and it picks
the split point so the old and new connection **finish at the same moment**, including the time
the new one spends connecting:

```
victim speed v, newcomer speed n (the median), bytes left R, connection setup time t

the victim keeps x bytes, where   x / v  =  (R − x) / n  +  t
                                  x      =  v · (R/n + t) / (1 + v/n)
```

`x` is clamped to 10–90% of the piece and aligned to 64 KB, and the split is skipped when the
victim will finish within two setups anyway. A slow connection gives up most of its piece; a fast
one barely notices.

### Finding the right number of connections

There's no "connections" setting to guess. Glutton runs something like TCP slow start on
throughput: every measurement window (10 × the round-trip time, between 1.2 and 6 s) it compares
speed with the last window. It doubles while the gain beats the appetite's threshold, then probes
upward by an eighth at a time, rolls back any addition that made things worse, holds for 20 s and
tries again. If nothing arrives on any connection for a while (Wi-Fi dropping out), it doesn't
blame whatever it changed last: it calls it a stall and measures again.

On a `429` or `503` it settles at the number of connections the server accepted and honours
`Retry-After`. But a refusal while fewer connections are streaming than the server has already
let in at once can't be about connections: that's a limit on requests (how fast, or how many in a
while), so it keeps its connections and lets the refused one ask again later.

The best count for each server is saved, so the second download from a site starts where the
first one ended up: the number that actually streamed, not the number it asked for. Settings ›
Appetite lists what it remembers, with a Forget button for each site.

### Naming the speed limit

Each measurement window records how many connections were open, the total speed, and the speed
of a typical connection. Two windows at different connection counts are enough to say what kind
of limit the server has, and the Decisions tab says it:

- **A cap per connection** (a token bucket, or a TCP window to a far-away server): the total
  grows in step with the connections while each one keeps its speed. *"Each connection tops out at
  about 1.0 MB/s (16 connections got 7.6 MB/s, 32 got 15.6 MB/s)."* More connections, more speed.
- **A cap on the total** (the server's per-download limit, or your line): the total stays put
  while each connection's share shrinks. *"The total is capped at about 6.0 MB/s — 16 connections
  and 64 both get it."* Glutton goes back to the smaller count: same speed, less load.

### Racing the tail

Splitting stops being worth it near the end: a piece of 100 KB isn't worth a new connection's
setup. So the classic failure is a download stuck at 99% behind one connection on a bad route.
When nothing is left to split and a connection is clearly slower than a fresh one would be (or
has gone silent), Glutton opens a spare connection for **the same bytes**.

Two connections writing one piece would normally corrupt it. Here each piece has a *frontier*,
the offset before which everything is on disk, and every connection tracks its own stream
position. A write keeps only the bytes past the frontier, so whichever connection is ahead does
the writing, the one behind discards what it receives, and the loser is cut the moment the piece
is complete. The cost is the loser's bytes: at most 16 MB in Gorge, 4 MB in Feast, never in Nibble.

### Every network at once

With two or more networks ticked in Settings, every new connection is pinned to one of them:
`IP_BOUND_IF` on macOS, `IP_UNICAST_IF` on Windows, `SO_BINDTODEVICE` on Linux. Each network
keeps its own speed per connection, and new connections go where the expected speed is best. The
splitting logic already copes with connections of very different speeds, so a slow phone link
simply ends up with smaller pieces. Glutton leaves out the VPNs and tunnels it recognises, and
Settings warns when your internet goes through one, because pinning connections to a physical
network would route them around the VPN.

### Shortest first, but only if it helps

When several downloads squeeze through one bottleneck, finishing the nearest one first lowers
the average wait without making the last one any later. That's shortest-remaining-processing-time
scheduling, which is provably optimal for mean completion time. Over TCP, bandwidth follows
connection counts, so the download closest to done keeps its connections and the rest drop to
two.

But downloads from different servers usually *don't* share a bottleneck, and starving them would
help nobody. So Glutton runs a trial: it lends the leader everyone's bandwidth, and keeps that
arrangement only if the leader gets at least 20% faster while the total holds up. Otherwise
everything goes back to full speed and it leaves the idea alone for two minutes. When the leader
finishes, the next one takes its place straight away.

### Every edge of the CDN

In Gorge, new connections rotate across every IP address the server's hostname resolves to, from
your DNS plus Cloudflare's and Google's DNS-over-HTTPS. Then Glutton asks Google again with an
[EDNS Client Subnet](https://datatracker.ietf.org/doc/html/rfc7871) from cloud regions on five
continents. Geo-DNS CDNs answer with the edges they'd hand people there, edges your own DNS would
never mention. IPv6 addresses join in when your computer has IPv6. Every address gets a timed TCP
handshake. Silent ones are dropped, untried ones are favoured in proportion to how quickly they
answered, and after that each address keeps its own measured speed. Per-IP limits stop mattering,
and so does one overloaded front end.

### Small things that add up

- **HTTP/2 is off on purpose.** Over HTTP/2, Go and browsers multiplex every request onto *one*
  TCP connection, which quietly turns 128 connections back into one.
- **4 MB socket receive buffers**, for fast links to far-away servers.
- **The probe is the first connection.** The opening request asks for `bytes=0-` and keeps
  reading, instead of being thrown away after the headers.
- **No merge step.** Every connection writes at its own offset in a file sized up front: sparse
  on Windows, so NTFS doesn't write zeros ahead of each connection first (that once cost a
  multi-second stall at the start of every download), and reserved on Linux. Free space is
  checked before the first byte.
- **Safe resume.** `If-Range` with the ETag or Last-Modified catches a file that changed on the
  server, instead of stitching two versions together.
- **Survives a power cut.** Progress is saved only once the system confirms those bytes are on
  disk, so a crash can cost a few seconds of re-downloading but never leaves zeros in a file.
  The download list is written whole and flushed before it replaces the old one, which is kept.
- **Stalled connections** (no bytes for 10 s in Gorge) are cut and redialled.
- **One TLS session for 128 connections.** The first connection does a full handshake; the rest
  resume its session from a shared cache and skip the certificate exchange and its verification.
- **Checksums while eating.** A background reader hashes the finished start of the file as it
  grows, usually straight from the OS's cache of what was just written. When the last byte lands,
  the hash is all but done. If self-repair rewrites a piece, it starts over.
- **The kernel's opinion** (Linux). Once a second Glutton reads each socket's `tcp_info`: the
  receiver's round-trip estimate and the packets that arrived out of order, shown per connection
  under the hood. A connection that's slow *and* whose packets take three times as long as
  everyone else's is replaced before its speed alone would give it away.
- **Fewer connections means fewer, now.** When the target drops (a rollback, or lending bandwidth
  to another download), the surplus connections close straight away, slowest first, and their
  pieces go back in the pool.

### The BitTorrent engine

Written from scratch on Go's standard library, with no libtorrent:

- **Peers from everywhere at once:** HTTP and UDP trackers (BEP 15) plus a refreshed list of
  public ones, the Mainline DHT (BEP 5, 8 parallel lookups, re-searched every 90 s while short of
  peers), peer exchange (BEP 11), local-network discovery (BEP 14), incoming connections, and a
  router port opened over UPnP. Private torrents get trackers only, as their rules require.
- **Magnets:** metadata fetched from several peers in parallel (BEP 9, 10) and checked against the
  info hash.
- **Encryption first:** MSE/PE (Diffie-Hellman key exchange, RC4) with fallback to plain, which
  reaches peers that only accept encryption.
- **Piece picking:** rarest first, finishing started pieces before new ones, request queues sized
  to each peer's speed, snubbed peers' requests reassigned, the Fast extension (BEP 6), and an
  endgame that races the last blocks on up to four peers and cancels the losers.
- **Web seeds** (BEP 19) fill the pieces the swarm lacks, from the end of the file inwards.
- **Tit-for-tat:** while downloading, it uploads to the peers that give it the most, plus one
  rotating slot to find better partners. Generosity, strictly as a means to an end.
- **Integrity:** every piece is SHA-1 checked; a peer that sends bad data is banned. Padding files
  (BEP 47) and picking individual files from a torrent are handled properly.

Not yet: uTP, and BitTorrent v2-only torrents.

### By the numbers

About 15,500 lines of Go plus 2,000 lines of tests, and zero third-party packages. The interface is one HTML
file compiled into the program, and the whole thing is a single executable of about 9 MB.

## Is this allowed?

**Is it rude?** A little. But everything Glutton does is plain HTTP that servers already offer:
byte ranges they advertise, addresses their own DNS hands out, mirrors they list in their own
headers. When a server says *stop* (`429` or `503`), Glutton stops at exactly the number it was
allowed and waits as long as it's told. If you'd rather be a guest than a glutton, choose
**Nibble**.

**Pretending to live somewhere else?** It's a question, not a disguise. EDNS Client Subnet is a
documented DNS feature: Glutton asks "which servers would you give someone over there?", and the
answers are the CDN's own servers, serving the same file to anyone. Your requests still come
from your own address.

**Isn't racing the tail wasteful?** A little, on purpose: at most 16 MB of a download is fetched
twice, and only when one connection is clearly stuck. Nibble never does it.

**Is it legal?** Downloading is as legal as the thing you download. Glutton doesn't break DRM,
get around paywalls, or sign in as anyone. YouTube videos that need an account, like age-restricted,
private and members-only ones, won't download. Only take what you have the right to.

**Does it give back on torrents?** While it downloads, yes: tit-for-tat is how it gets fed faster.
When it's done, it stops by default. To keep sharing, set a ratio in Settings; private trackers
expect it and ban accounts that don't.

**Does it phone home?** No. No account, no telemetry, and it never checks for updates to itself.
It only contacts what you ask it to download, and the official release pages of its video
components: once to install them, and when you open Settings › Video components to see whether
they're current. See
[SECURITY.md](SECURITY.md).

## How it compares

| | Glutton | Gopeed | Surge | IDM | aria2 |
|---|---|---|---|---|---|
| Runs on | Windows, Mac, Linux | Windows, Mac, Linux, Android, iOS, web | Windows, Mac, Linux | Windows | Everywhere (command line) |
| Interface | Its own window, plus a terminal mode | App (Flutter), web UI | Terminal (TUI) | Desktop | Command line |
| Splitting | By time left, uneven split | Takes half of a slow connection's work | Work stealing | Halves the largest piece | Fixed minimum split size |
| Connection count | Found automatically, remembered per server | You set it (16 by default) | Adaptive | You set it | You set it |
| Mirrors | Yes, with failover | No | Yes | No | Yes (Metalink) |
| BitTorrent | Yes: magnets, DHT, PEX, LSD, web seeds, encryption | Yes, including uTP | No | No | Yes |
| Peek inside remote zips | Yes | No | No | No | No |
| Video sites | Yes, via yt-dlp, any quality, playlists, HLS and DASH | Through extensions | No | Yes | No |
| Price | Free, MIT | Free, GPLv3 | Free, MIT | Paid | Free, GPL |

Gopeed's column comes from its README and source code (v2.0.0). Head to head on the same test
servers: see [Against Gopeed](#against-gopeed).

## Get it

| Your computer | Download | Then |
|---|---|---|
| Windows | `Glutton-…-Windows-x64-Setup.exe` (`ARM64` for ARM PCs) | Run it. It installs for you only, with no administrator prompt, adds Glutton to the Start menu, and can be removed from Settings › Apps. Prefer not to install? Use the `-portable.zip`. |
| Mac | `Glutton-…-macOS.dmg` | Drag **Glutton** into Applications. The first time, right-click it and choose **Open**, because it isn't notarised by Apple. |
| Ubuntu, Debian, Mint | `glutton_…_amd64.deb` | Open it to install, then find Glutton in your apps. |
| Other Linux | `glutton-…-Linux-x64.tar.gz` | Unpack it and run `./glutton`; it adds itself to your app menu. |

With Go 1.24 or newer you can also build it yourself:
`go install github.com/Manuel4000/Glutton/cmd/glutton@latest` (2.8.0 and later).

Every file in a release has a SHA-256 checksum and a signed record of the GitHub build that made
it, so you can [check that a download is genuine](SECURITY.md#checking-a-download).

**About the Windows SmartScreen warning:** until Glutton's releases are code-signed (see
[CODE_SIGNING.md](CODE_SIGNING.md)), Windows may say it "protected your PC" the first time,
because it hasn't seen this file before. Choose **More info**, check that the app is Glutton, and
choose **Run anyway**.

Glutton opens in its own window (drawn by Chrome, Edge, Brave or Chromium in app mode, with a
private profile, so it never sees your normal browsing). Every Windows 10 and 11 PC has Edge;
without any of them, Glutton opens in your default browser instead. Closing the window quits it,
and anything unfinished carries on next time.

## Using it

Paste a link and press Enter. That's it. The rest is for when you want more.

- **Keys:** `/` to paste, `j`/`k` to move, `space` to pause or resume, `p` to play, `1`–`4` for the
  tabs, `Ctrl+F` (`⌘F`) to search.
- **Several at once:** Shift-click picks a range, Ctrl-click (⌘-click) adds one, right-click for
  pause, resume, copy links, remove, or delete from disk. `Delete` removes, `Shift+Delete` deletes
  the files too.
- **Proxy:** Settings › Browser & identity › Proxy takes `http://`, `https://` or `socks5://host:port`
  (or `direct` to ignore the system's). Downloads, video pages and torrent trackers use it;
  torrent peers connect directly. In the terminal, `--proxy` does the same for one run.
- **Downloads that need your login:** in your browser's DevTools, open Network, right-click the
  request, choose **Copy as cURL**, and paste it into Glutton. It keeps the cookies, referer and
  user agent, and drops the headers that would break split downloads.
- **Browser extension** (Chrome, Edge, Brave, Firefox): unzip `Glutton-…-browser-extension.zip`
  from a release and load it (Chrome: `chrome://extensions`, Developer mode, **Load unpacked**;
  Firefox: `about:debugging`, **Load Temporary Add-on**). Paste the key from Glutton's Settings into
  the extension's popup. Downloads then go to Glutton, and right-clicking any link offers
  **Download with Glutton**. If Glutton isn't running, your browser downloads normally.
- **File hosts** (Katfile, Rapidgator and the like): their download link only works for the browser
  that waited for it, so copying it into Glutton gets their web page, not the file. Let the
  extension take the download: when the wait is over, click the host's download button and the
  extension hands it over with your browser's cookies, letting go of the link first. On a free
  account these hosts allow one connection at a time; Glutton notices, carries on with one, and
  remembers it for that host.
- **Something went wrong?** Right-click the download and choose **Copy report**: its speed second
  by second, each connection, the diagnosed limit and every decision Glutton made, as text to
  paste into an issue. Links in it are cut to their host, so no file name or signed key goes with it.

### Torrents

Paste a magnet link, drop a `.torrent` on the window, or paste a link to one. Multi-file torrents
let you tick only the files you want. In Settings, **Open magnet links with Glutton** sends your
browser's magnet links here; they wait for you to press Download.

### Hugging Face

Paste a model, dataset or space from huggingface.co, or a folder in one, and press **Pick files**:
every file is listed with its size, grouped into weights, data, config and the rest. What you
tick goes into a folder named after the repository, in its own folders, and every big file is
checked against the SHA-256 the Hub publishes for it. A link to one file (its page or its
download) works too, and is checked the same way.

For gated or private repositories, accept the terms on huggingface.co, then put an access token
in **Settings › Browser & identity**. If you've logged in with `huggingface-cli`, or set
`HF_TOKEN`, Glutton uses that token without being told. It goes only to Hugging Face, never to
the storage servers downloads are handed to. `HF_ENDPOINT` points Glutton at a mirror.

### Video sites

![A YouTube download, with video and sound streams eaten side by side](docs/youtube.png)

Paste a video page from YouTube, Vimeo, Twitch, SoundCloud, X, Reddit, Bandcamp and dozens more
that Glutton recognises from the link. For any other page, **Look for a video** asks yt-dlp, which
reads many hundreds of sites and finds videos embedded in ordinary pages. A bare `.m3u8` link
works too.

Press **Download** for the best quality that plays everywhere: H.264 with AAC sound in an MP4, up
to 1080p. **Choose quality** lists every resolution the site has, with sizes (on YouTube, 4K and up
come as WebM), plus sound only as M4A or MP3. For a playlist, **Pick videos** lets you tick the ones you
want. Pausing keeps your progress; resuming asks the site for fresh stream addresses, since they
expire after a few hours.

Video pages need three free components, and **Glutton installs them itself** the first time:
[yt-dlp](https://github.com/yt-dlp/yt-dlp) reads the page, [Deno](https://deno.com) runs the
JavaScript yt-dlp needs for YouTube, and [ffmpeg](https://ffmpeg.org) joins video and sound. Each
comes from its project's official releases (ffmpeg from yt-dlp's builds on Windows and
[Martin Riedl's build server](https://ffmpeg.martin-riedl.de) on Mac and Linux) and is checked
against its published SHA-256 before use. Settings › Video components shows each one's version
and whether a newer release is out (it compares the checksum of what it installed with the one the
project publishes for its newest release), updates them, or checks that each one runs and gives you
a report. If a site changes something, Glutton updates its
copy of yt-dlp and tries again. Offline network? Set `GLUTTON_COMPONENTS_MIRROR`.

### Terminal

```
glutton https://example.com/big.iso                    # download here, with a progress bar
glutton "magnet:?xt=urn:btih:…"                         # torrents too
glutton <url> -c 16 -o name.iso -d ~/Desktop           # at most 16 connections, a name, a folder
glutton <url> -m https://mirror2/big.iso               # add mirrors
glutton <url> --checksum sha256:9f86d08…               # verify when finished
glutton <url> --seq                                    # in order, to play while it downloads
glutton <url> --limit 5M                               # cap the speed, if you must
glutton https://vimeo.com/… --quality 720             # video pages: auto, best, 2160…360, audio, mp3
glutton peek https://example.com/big.zip docs/a.pdf    # pull one file out of a remote zip
glutton hf https://huggingface.co/Qwen/Qwen3-8B        # list a model's files
glutton hf https://huggingface.co/Qwen/Qwen3-8B '*.safetensors' '*.json'   # and download some
glutton grab https://example.com/downloads/            # list every file linked from a page
glutton add <url>                                      # hand a link to the running app
glutton serve --listen 0.0.0.0:7171                    # no window, e.g. on a home server
```

Ctrl+C pauses. Run the same command again to resume; that works after a crash, a closed terminal
or a full disk too. On Windows, use `glutton-cli.exe`.

## Where Glutton keeps its files

Wherever your system expects them, and **Settings › About Glutton** lists each folder with a
button to open it.

| | Windows | macOS | Linux |
|---|---|---|---|
| Settings, download list | `%AppData%\Glutton` | `~/Library/Application Support/Glutton` | `~/.config/glutton` |
| Video components | `%LocalAppData%\Glutton\Components` | `~/Library/Application Support/Glutton/Components` | `~/.local/share/glutton/components` |
| Window cache | `%LocalAppData%\Glutton\Window` | `~/Library/Caches/Glutton/Window` | `~/.cache/glutton/window` |
| Logs | `%LocalAppData%\Glutton\Logs` | `~/Library/Logs/Glutton` | `~/.local/state/glutton` |

`GLUTTON_HOME` puts everything in one folder instead, for example on a USB stick. To remove
Glutton, uninstall it (or delete it), then these folders; the Windows uninstaller offers to do
that part for you.

## Security

Glutton listens only on your own computer, needs a random key for every request, refuses other
websites (including DNS-rebinding tricks), collects nothing, and runs without administrator
rights. [SECURITY.md](SECURITY.md) has the details, how to check a download, and how to report a
problem privately.

## Building, contributing

```
go build -o glutton ./cmd/glutton
go test -race ./...
```

Go 1.24 or newer, nothing else. [CONTRIBUTING.md](CONTRIBUTING.md) explains where everything is,
how to run the benchmark and the local torrent lab, and how releases are made.

## License

[MIT](LICENSE). Eat responsibly.
