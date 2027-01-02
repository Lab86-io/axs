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
python3 -B packaging/packages.py "$VERSION"
# Package the native programs as data so Chocolatey only creates one shim.
mkdir -p dist/chocolatey
for cpu in amd64 arm64; do cp "dist/access-windows-$cpu.exe" "dist/chocolatey/$cpu.bin"; done
cp LICENSE dist/chocolatey/LICENSE.txt
dotnet pack packaging/chocolatey/access.nuspec --version "$VERSION" -o "$PWD/dist"
cd dist
# Release downloads are flat. Include installers, manifests and Python wheels.
(
  if command -v sha256sum >/dev/null; then hash() { sha256sum "$@"; }
  else hash() { shasum -a 256 "$@"; }; fi
  hash access-*
  if [ -f install.sh ]; then hash install.sh install.ps1; fi
  (cd wheels && hash *.whl)
  (cd homebrew && hash access.rb)
) > SHA256SUMS
