# Contributing

## What would help most

1. **Use it on Windows** and report what breaks. So far only the tests have run there.
2. **Try to break it.** [SECURITY.md](SECURITY.md) lists what it promises.
3. **Write another implementation** from [SPEC.md](SPEC.md), or part of one. The [Rust client](rust) was written from it. Where the text left you guessing, open an issue. That is a bug in the text.
4. **Run `access race` and `bench/run.sh`** on connections and machines unlike ours, and share the results, especially where access loses.

## Changing the code

```sh
go test -race ./...
go vet ./... && GOOS=windows go vet ./... && GOOS=linux go vet ./...
python3 conformance/decode.py
cargo test --manifest-path rust/Cargo.toml     # needs Go too: it tests against the real server
```

- A bug fix comes with a test that fails without it.
- A change to the protocol starts in SPEC.md. Until version 1, it may break older versions, but it must say so.
- A claim about speed comes with a measurement that `bench/run.sh` can repeat.
- `bench/nat.sh` checks which way access takes between two machines behind different kinds of routers.
- New dependencies need a good reason. This program runs commands on other people's machines.

The code is in `internal/`: `link` (QUIC and TCP), `wire` (messages), `screen` (terminal state and its encoding), `server`, `client`, `term` (your terminal), `tailnet` (what Tailscale knows about devices), `relay` (reaching machines that have no open port) and `pipe` (tunnels that survive drops). `internal/quic` is a copy of quic-go with another congestion control. Change nothing there except `bbr.go`, and use `scripts/vendor-quic.sh` to update it. `cmd/access` is the command line.
The Rust client library is in `rust/`.

## Releasing

The first Access release needs publishing identities for `Lab86-io/access`. Check the Homebrew tap, the Pages URL, container permissions and registry ownership before enabling publishing. Keep the old release assets intact. npm and PyPI use `access-shell`, npm also uses one platform package per build, and the Rust crate is `access-client`. The command is `access` on every platform.

1. Change the version in `internal/wire/wire.go`, `rust/Cargo.toml` and `rust/Cargo.lock`, and commit.
2. Push a tag such as `v0.5.0`. The [release workflow](https://github.com/Lab86-io/access/blob/main/.github/workflows/release.yml) builds and signs everything and publishes it.

`packaging/` makes the packages, and the test workflow builds them for every change. After a change to `go.mod`, the Nix build fails and prints the new `vendorHash` for `flake.nix`.

The workflow needs one secret, `PACKAGES_KEY`: the private GPG key that signs the apt and dnf repositories. The [Homebrew tap](https://github.com/Lab86-io/homebrew-tap) fetches the new formula by itself every few hours. `gh workflow run update -R Lab86-io/homebrew-tap` makes it do so now.

npm, PyPI and crates.io trust the workflow itself, without a secret. Set the variables `PUBLISH_NPM`, `PUBLISH_PYPI` and `PUBLISH_CRATE` to `yes` once the package there lists `release.yml` as its trusted publisher.
