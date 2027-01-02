#!/bin/sh
# Turns the programs in dist/ into packages. Run scripts/build.sh first.
#   packaging/build.sh VERSION
set -eu
cd "$(dirname "$0")/.."
VERSION=${1:?usage: packaging/build.sh VERSION}
export VERSION ARCH
export GOTOOLCHAIN=auto # nfpm may ask for a newer Go than access does
nfpm=github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2

here=$(go env GOOS)-$(go env GOARCH)
mkdir -p dist/completions
"dist/access-$here" completion bash > dist/completions/access.bash
"dist/access-$here" completion zsh > dist/completions/_access
"dist/access-$here" completion fish > dist/completions/access.fish

for ARCH in amd64 arm64; do
  for p in deb rpm apk archlinux; do
    ext=$p; [ $p != archlinux ] || ext=pkg.tar.zst
    go run "$nfpm" package -f packaging/nfpm.yaml -p $p -t "dist/access-linux-$ARCH.$ext"
  done
done
python3 packaging/packages.py "$VERSION"
cd dist
if command -v sha256sum >/dev/null; then sha256sum access-*; else shasum -a 256 access-*; fi > SHA256SUMS
