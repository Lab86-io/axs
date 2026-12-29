#!/bin/sh
# Turns the programs in dist/ into packages. Run scripts/build.sh first.
#   packaging/build.sh VERSION
set -eu
cd "$(dirname "$0")/.."
VERSION=${1:?usage: packaging/build.sh VERSION}
export VERSION ARCH
export GOTOOLCHAIN=auto # nfpm may ask for a newer Go than axs does
nfpm=github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2

here=$(go env GOOS)-$(go env GOARCH)
mkdir -p dist/completions
"dist/axs-$here" completion bash > dist/completions/axs.bash
"dist/axs-$here" completion zsh > dist/completions/_axs
"dist/axs-$here" completion fish > dist/completions/axs.fish

for ARCH in amd64 arm64; do
  for p in deb rpm apk archlinux; do
    ext=$p; [ $p != archlinux ] || ext=pkg.tar.zst
    go run "$nfpm" package -f packaging/nfpm.yaml -p $p -t "dist/axs-linux-$ARCH.$ext"
  done
done
python3 packaging/packages.py "$VERSION"
cd dist
if command -v sha256sum >/dev/null; then sha256sum axs-*; else shasum -a 256 axs-*; fi > SHA256SUMS
