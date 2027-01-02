# Install Access

The [release](https://github.com/Lab86-io/access/releases/latest) includes Linux, macOS and Windows builds for x86-64 and ARM64. The client, worker and MCP server are one program. Installing it leaves the server stopped until you choose how to connect.

[Quick install](README.md#install) · [Linux](#linux) · [Windows](#windows) · [Developer tools](#developer-tools) · [Upgrading](#upgrading)

## First connection

Run `access version` in a new terminal. Run `access pair` on the worker. On the other computer, run `access pair CODE` using the one-time code it prints. Use the saved name in `access info NAME` to check the connection and `access NAME` to open a terminal. If you already have SSH access, `access up USER@HOST` can install and configure the worker for you.

## Linux

- **Debian and Ubuntu** can use the [signed APT repository](README.md#install). The source file includes its own signing key. On older APT versions download the matching Debian package and run `sudo apt install ./access-linux-amd64.deb`.
- **Fedora and RHEL** can use the [signed RPM repository](README.md#install). On **openSUSE** use `sudo zypper addrepo https://lab86-io.github.io/access/rpm/access.repo`, then `sudo zypper install access`.
- **Arch** users can verify the downloaded package and run `sudo pacman -U ./access-linux-amd64.pkg.tar.zst`.
- **Alpine** users can use the static Linux binary. An APK is also available for local packaging. The release APK does not carry a distribution signature.
- **Nix** users can run `nix run github:Lab86-io/access -- version` or install with `nix profile install github:Lab86-io/access`.

Replace `amd64` with `arm64` on ARM machines. The Linux and macOS shell installer defaults to `~/.local/bin`. Add it to your PATH or choose another directory with `ACCESS_BIN`. The installer checks the download against the release checksum before replacing the program. It leaves symbolic links alone.

## Windows

PowerShell and Scoop have [one-line installers](README.md#install). PowerShell installs in the current user's Programs folder. Set `$env:ACCESS_BIN` to choose a directory or `$env:ACCESS_NO_PATH = '1'` to leave PATH alone.

**WinGet** can install from the local manifest if your machine allows local manifests. Download [access-winget.zip](https://github.com/Lab86-io/access/releases/latest/download/access-winget.zip) to a clean folder, verify it, and run the following in that folder.

```powershell
Expand-Archive .\access-winget.zip -DestinationPath .\access-winget
winget validate --manifest .\access-winget
winget install --manifest .\access-winget
```

**Chocolatey** can install the self-contained package. Download the `access-shell.VERSION.nupkg` asset to an empty folder, verify it, and run `choco install access-shell --source .` there. The package picks the native Windows executable at install time. These instructions use local packages. No community registry entry is required.

## Developer tools

**Node.js** users can install globally or start MCP on demand. The release tarball bundles all six builds so installation needs no postinstall script or platform packages from npm.

```sh
npm install -g https://github.com/Lab86-io/access/releases/latest/download/access-shell.tgz
npx --yes --package=https://github.com/Lab86-io/access/releases/latest/download/access-shell.tgz access mcp
```

**Python** users can use the [wheel list](https://lab86-io.github.io/access/wheels/) directly. For pipx, copy the full link for your platform and run `pipx install WHEEL_URL`. To have uv select the platform, run the following.

```sh
uv tool install --no-index --find-links https://lab86-io.github.io/access/wheels/ access-shell
```

**Go** users can run `go install github.com/Lab86-io/access/cmd/access@latest`. To embed the [Rust client](rust/README.md) in a Tokio application, run `cargo add access-client --git https://github.com/Lab86-io/access --tag v0.7.0`.

**Docker** users can build a local image without a GitHub registry login or a source checkout. The release Dockerfile uses Alpine and checks the digest of the native Linux program for x86-64 or ARM64. Use a recent Docker installation with BuildKit.

```sh
curl -fsSLO https://github.com/Lab86-io/access/releases/latest/download/access-container.Dockerfile
docker build -t access:local - < access-container.Dockerfile
docker run --rm access:local version
```

Use a dedicated volume at `/root/.access` for a persistent container identity. With registry access, the prebuilt image is `ghcr.io/lab86-io/access:0.7.0`.

For coding agents, run `access skill --install` and start a new agent session. For MCP, configure the command `access` and argument `mcp`. The `access_guide` tool explains the commands and their uses without connecting to a worker.

## Portable and offline installs

Download the matching archive and [checksums](https://github.com/Lab86-io/access/releases/latest/download/SHA256SUMS) on a connected computer. Use a ZIP on Windows or a tar.gz on macOS and Linux. Each archive contains the native executable, license and guides. Check the archive before extracting it. Replace FILE with its name.

```sh
gh attestation verify FILE --repo Lab86-io/access
```

On Linux, `sha256sum FILE` prints its digest. On macOS use `shasum -a 256 FILE`. On Windows use `Get-FileHash FILE -Algorithm SHA256`. Compare with the matching line in SHA256SUMS. Put the executable on PATH, then run `access version`.

## Upgrading

**0.7.0 changes the network protocol.** A mixed 0.6 and 0.7 installation cannot connect. Keep an independent login available and upgrade the clients, workers and any relay in the same maintenance window.

1. Check `access jobs HOST` for work and open terminals. Let them finish. Save important output before stopping a worker.
2. Record startup flags and back up the service definition and private state. The default is `~/.access`. Set `ACCESS_HOME` to use a different private directory. If your state is elsewhere, move it while the service is stopped or point the service and CLI at the same directory. Keep identity files on their original machine.
3. Install the same release on each machine. Update startup commands to run `access`. Use only `access://` addresses, preserving the public key and endpoint. Run one worker per listening address. Keep the original listen, authorization and logging settings.
4. Verify `access version` locally and `access info HOST` from a peer. Recreate temporary grants and refresh agent guides. A request ID from an earlier release cannot identify an old job in the new namespace.

For later updates, use the same package manager or rerun the installer. Removing the executable alone leaves the service definition and private state in place. To retire a worker, first let jobs finish, run `access service uninstall` for a service installed by Access, then remove the package. Keep your keys and saved hosts unless you intend to retire that identity.
