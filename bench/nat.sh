#!/bin/sh
# Checks which way access takes between two machines behind different routers.
# Needs Docker and Go. Every pair of routers gets a container with networks of
# its own.
set -eu
cd "$(dirname "$0")/.."
tmp=$(mktemp -d)
trap 'rm -rf "${tmp:?}"' EXIT
arch=$(docker version -f '{{.Server.Arch}}')
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$tmp/access" ./cmd/access
cp bench/nat.py "$tmp/"
printf 'FROM alpine:3\nRUN apk add -q iproute2 iproute2-tc iptables python3\nCOPY access /usr/local/bin/access\nCOPY nat.py /nat.py\n' > "$tmp/Dockerfile"
docker build -q -t access-nat "$tmp" > /dev/null
pids=
for pair in home:home home:none none:home home:strict strict:home strict:strict none:strict home:noudp noudp:home; do
  docker run --rm --init --privileged access-nat python3 /nat.py "${pair%:*}" "${pair#*:}" > "$tmp/$pair.out" 2>&1 &
  pids="$pids $!"
done
failed=0
for p in $pids; do wait "$p" || failed=1; done
cat "$tmp"/*.out
exit $failed
