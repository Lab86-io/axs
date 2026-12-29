#!/bin/sh
# Copies quic-go into internal/quic and applies our only change: a different
# congestion control. quic-go offers no way to plug one in from outside. Our two
# files, bbr.go and bbr_test.go, live in internal/quic/internal/congestion.
#   scripts/vendor-quic.sh          rewrite internal/quic
#   scripts/vendor-quic.sh --check  fail if internal/quic is anything else
set -eu
cd "$(dirname "$0")/.."
version=v0.67.0
sum=h1:Hkbp3hI0oyGE3yAo/+HlqLNnxhoxwdW397waplyrXCQ=
out=internal/quic
[ "${1:-}" = --check ] && out=$(mktemp -d)/quic
ours=$(mktemp -d)
cp internal/quic/internal/congestion/bbr.go internal/quic/internal/congestion/bbr_test.go "$ours"
info=$(cd "$(mktemp -d)" && go mod init x >/dev/null 2>&1 && go mod download -json "github.com/quic-go/quic-go@$version")
field() { printf '%s\n' "$info" | sed -n "s/^.*\"$1\": \"\(.*\)\".*$/\1/p"; }
[ "$(field Sum)" = "$sum" ] || { echo "quic-go $version is not the copy we reviewed: $(field Sum)" >&2; exit 1; }
src=$(field Dir)
module=$(sed -n 's/^module //p' go.mod)
rm -rf "$out"
mkdir -p "$out"
(cd "$src" && find . -name '*.go' ! -name '*_test.go' ! -name 'mockgen.go' ! -name 'tools.go' \
  ! -path './example/*' ! -path './http3/*' ! -path './interop/*' ! -path './integrationtests/*' \
  ! -path './testutils/*' ! -path './metrics/*' ! -path './internal/mocks/*' ! -path './internal/testdata/*' ! -path './fuzzing/*') |
while read -r f; do
  mkdir -p "$out/$(dirname "$f")"
  sed "s|\"github.com/quic-go/quic-go|\"$module/internal/quic|" "$src/$f" > "$out/$f"
done
cp "$src/LICENSE" "$out/LICENSE"
h=$out/internal/ackhandler/sent_packet_handler.go
[ "$(grep -c 'congestion\.NewRenoSender(' "$h")" = 2 ] || { echo "quic-go changed; look at $h" >&2; exit 1; }
sed 's/congestion\.NewRenoSender(/congestion.NewBBRSender(/' "$h" > "$h.tmp" && cat "$h.tmp" > "$h" && rm "$h.tmp"
cp "$ours"/* "$out/internal/congestion/"
gofmt -w "$out"
[ "${1:-}" = --check ] && { diff -r "$out" internal/quic && echo "internal/quic is quic-go $version plus bbr.go"; }
exit 0
