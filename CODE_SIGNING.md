# Code signing policy

Glutton's Windows programs and installers are built only by GitHub Actions, from this public
repository's source, by the release workflow in `.github/workflows/release.yml`. Nothing is built
or signed on anyone's own computer.

Once the project is accepted into the SignPath Foundation's programme for open-source software,
Windows releases will use: Free code signing provided by [SignPath.io](https://signpath.io),
certificate by [SignPath Foundation](https://signpath.org). Until then, Windows files are not
code-signed, and their authenticity can be checked with the checksums and build attestations
described in [SECURITY.md](SECURITY.md#checking-a-download).

## What is signed

- `Glutton.exe` and `glutton-cli.exe`, for x64 and ARM64
- `Glutton-<version>-Windows-x64-Setup.exe` and `Glutton-<version>-Windows-ARM64-Setup.exe`

Nothing else is signed with this certificate. In particular, the YouTube components Glutton can
install (yt-dlp, Deno, ffmpeg) come from their own projects and are not signed by us.

## Roles

| Role | Who |
|---|---|
| Committers and reviewers | The repository's maintainers |
| Approvers (approve each signing request) | The repository owner |

Every team member uses multi-factor authentication for GitHub and SignPath.

## Privacy

Glutton does not send any information to anyone except the sites and services you ask it to
download from, the BitTorrent network for torrents, and the official release pages of its YouTube
components when it installs them. See [SECURITY.md](SECURITY.md).

## Setting up signing (for maintainers)

1. Apply at [signpath.org](https://signpath.org) once at least one release has been published.
2. In SignPath, create the project `glutton` with a `release-signing` policy, and two artifact
   configurations from `packaging/windows/signpath/`: `programs` and `installers`. Connect it to
   this repository as a trusted build system.
3. In GitHub, Settings › Secrets and variables › Actions: add the secret `SIGNPATH_API_TOKEN` and
   the variable `SIGNPATH_ORGANIZATION_ID` (optionally `SIGNPATH_PROJECT_SLUG` and
   `SIGNPATH_POLICY_SLUG` if you used other names).

The next release is signed automatically; each signing request waits for an approver in SignPath.
