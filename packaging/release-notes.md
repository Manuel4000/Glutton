### Which file do I need?

| Your computer | Download |
|---|---|
| Windows (most PCs) | `Glutton-@VERSION@-Windows-x64-Setup.exe` |
| Windows on ARM (Surface Pro X, Copilot+ PCs with Snapdragon) | `Glutton-@VERSION@-Windows-ARM64-Setup.exe` |
| Windows, without installing | `Glutton-@VERSION@-Windows-x64-portable.zip` (`ARM64` for ARM) |
| Mac (Apple Silicon or Intel) | `Glutton-@VERSION@-macOS.dmg` |
| Ubuntu, Debian, Mint, Pop!_OS | `glutton_@VERSION@_amd64.deb` (`arm64` for ARM) |
| Other Linux | `glutton-@VERSION@-Linux-x64.tar.gz` (`ARM64` for ARM) |
| Chrome, Edge, Brave or Firefox extension | `Glutton-@VERSION@-browser-extension.zip` |

**Checking a download:** `SHA256SUMS` lists each file's SHA-256 checksum. Every file also has a
signed record of the GitHub workflow that built it from this repository's source. To check one,
run `gh attestation verify <file> --repo @REPO@`.

### What's new

