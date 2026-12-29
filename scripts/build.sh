#!/bin/sh
# Builds every release file into dist/.
#   scripts/build.sh VERSION [URL where the files will be served]
# The URL goes into the installers and into axs up, which fetches builds for
# other systems from it.
set -eu
cd "$(dirname "$0")/.."
version=${1:?usage: scripts/build.sh VERSION [URL]}
url=${2:-}
rm -rf dist
mkdir dist
pids=
for t in darwin-arm64 darwin-amd64 linux-arm64 linux-amd64 windows-arm64 windows-amd64; do
  ext=; case $t in windows-*) ext=.exe ;; esac
  CGO_ENABLED=0 GOOS=${t%-*} GOARCH=${t#*-} go build -trimpath -o "dist/axs-$t$ext" \
    -ldflags "-s -w -X github.com/Lab86-io/axs/internal/wire.Software=axs/$version -X main.Releases=$url" ./cmd/axs &
  pids="$pids $!"
done
for p in $pids; do wait "$p"; done
if [ -n "$url" ]; then
  for f in install.sh install.ps1; do sed "s|@RELEASES@|$url|" "scripts/$f" > "dist/$f"; done
  chmod +x dist/install.sh
fi
# The website, ready to be served from any folder.
cp -R site dist/site
rm -r dist/site/pages
mkdir -p dist/site/conformance
cp conformance/screen.json conformance/decode.py dist/site/conformance/
go -C site/pages run . "$PWD/dist/site"
if [ -n "$url" ]; then
  for f in index.html readme.html; do sed "s|https://github.com/Lab86-io/axs/releases/latest/download|$url|g" "dist/site/$f" > dist/tmp && cat dist/tmp > "dist/site/$f"; done
  rm dist/tmp
fi
cd dist
if command -v sha256sum >/dev/null; then sha256sum axs-*; else shasum -a 256 axs-*; fi > SHA256SUMS
cat SHA256SUMS
