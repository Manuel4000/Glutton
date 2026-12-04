# Contributing

Thanks for helping. Bug reports, ideas and pull requests are all welcome.

## Building

You need Go 1.24 or newer. There are no third-party packages.

```
go build -o glutton ./cmd/glutton      # the program
go test -race ./...                    # every test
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
| `docs` | Screenshots for the README |

## Pull requests

- Run `gofmt` and `go test -race ./...` before sending.
- Keep the interface's wording plain: say what happened and what to do next.
- Add your change to the top of `CHANGELOG.md`.
