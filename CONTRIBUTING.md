# Contributing

Thanks for helping. Bug reports, ideas and pull requests are all welcome.

## Building

You need Go 1.24 or newer. There are no third-party packages.

```
go build -o glutton ./cmd/glutton      # the program
go test -race ./...                    # every test
go test -run '^$' -fuzz FuzzPeerMessages -fuzztime 60s ./internal/torrent   # one fuzz test, for a minute
go test -run '^$' -bench Loopback ./internal/engine                         # the speed ceiling, no network in the way
go test -run '^$' -bench 'Pause|Gigabit' ./internal/engine                  # how fast pausing is; a long download at line speed
packaging/package.sh 2.5.0             # every download, into dist/ (the Windows installer needs Inno Setup)
```

## Where things are

| Folder | What's in it |
|---|---|
| `cmd/glutton` | The program: starting up, the app window, the terminal commands |
| `internal/engine` | Downloads: the HTTP engine, YouTube, zips, checksums, components |
| `internal/torrent` | The BitTorrent client |
| `internal/server` | The local web API and the interface (`ui/index.html`) |
| `extension` | The browser extension |
| `packaging` | Icons and scripts that make the Windows, Mac and Linux downloads |
| `test/bench` | A throttled test server, a local torrent lab, and the speed benchmark |
| `docs` | Screenshots for the README, and the website (GitHub Pages serves this folder) |

## Benchmarks and the torrent lab

- `test/bench/testserver` serves a file with per-connection speed caps, slow routes, latency and
  dropped connections; `test/bench/bench.py ./glutton <url> <sha256>` compares Glutton with curl,
  wget and fixed splits against it.
- `test/bench/compare.py` races Glutton against Gopeed and curl on four simulated servers, checking
  every file's SHA-256. **Actions › Compare with Gopeed › Run workflow** builds a Gopeed release
  from source and runs it on GitHub; the table appears on the run's summary page.
- `test/bench/btlab tracker` runs a local tracker, and `btlab make -o x.torrent -tracker URL
  -webseed URL FILE` makes torrents for it.
- Windows behaves differently with files (it writes zeros ahead of a far write unless a file is
  sparse, and a flush locks the file while it runs), so check changes to how files are written
  there. **Actions › Windows speed › Run workflow** runs the engine's benchmarks on a Windows
  machine against an earlier commit, taking turns, then the tests; **Windows file behaviour**
  (`test/bench/wincheck`) measures NTFS itself. Pushes to `main` run the tests on Windows too.

## Releasing

1. Add the version's changes to the top of `CHANGELOG.md`.
2. On GitHub, open **Actions › Release › Run workflow** and type the version (like `2.6.0`), or
   push a tag such as `v2.6.0`.

The workflow builds one download per system (the Mac one on a Mac, so it can be signed for local
use and put in a disk image), signs the Windows files when code signing is set up
(`CODE_SIGNING.md`), records where each file was built, and publishes the release with a "which
file do I need?" table and the changelog.

## Pull requests

- Run `gofmt` and `go test -race ./...` before sending.
- Keep the interface's wording plain: say what happened and what to do next.
- Add your change to the top of `CHANGELOG.md`.
