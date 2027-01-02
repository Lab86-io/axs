#!/bin/sh
# Compares ssh, mosh and access over the same emulated network. Needs Docker and Go.
# Every test runs in its own container, where Linux's netem adds delay and loss
# to all three alike. Results go to bench/results.json. Name scenarios to rerun
# only those, for example: bench/run.sh start type:5
#
# bench/run.sh record makes the recording on the website instead.
set -e
cd "$(dirname "$0")/.."
# Local agent operations, with no Docker or external host.
if [ "$1" = capacity ]; then
  exec python3 bench/capacity.py
fi
if [ "$1" = pages ]; then
  exec python3 bench/pages.py "${2:?give the absolute path to the baseline access executable}"
fi
if [ "$1" = agent ]; then
  shift
  exec go test ./internal/server -run '^$' -bench '^Benchmark(ReadPage|JobList|Launch|Admission)$' -benchmem "$@"
fi
if [ $# = 0 ]; then
  bench/run.sh start type:0 type:5 redraw outage:5 $(for i in 1 2 3 4 5 6 7 8 9; do echo outage:20:$i; done) stop bulk:0 bulk:1 files >/dev/null
  exec bench/run.sh lan # by itself, because it needs all the processors
fi
arch=$(docker version -f '{{.Server.Arch}}')
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"; docker rm -f $(docker ps -aq --filter label=access-bench) >/dev/null 2>&1 || true' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags='-s -w' -o "$tmp/access" ./cmd/access
printf 'FROM alpine:3\nRUN apk add -q openssh mosh rsync iproute2 python3\nCOPY access /usr/local/bin/access\nCOPY bench.py /bench.py\n' > "$tmp/Dockerfile"
cp bench/bench.py "$tmp/"
docker build -q -t access-bench "$tmp" >/dev/null
if [ "$1" = record ]; then # nine recordings, of which the one with ssh's median recovery is kept
  for i in 1 2 3 4 5 6 7 8 9; do
    docker run --rm --init --label access-bench --cap-add NET_ADMIN access-bench python3 /bench.py record > "$tmp/$i.json" &
    pids="$pids $!"
  done
  for p in $pids; do wait $p; done
  exec go run ./bench/replay "$tmp"/?.json > site/replay.json
fi
pids=
for t in "$@"; do
  docker run --rm --init --label access-bench --cap-add NET_ADMIN access-bench python3 /bench.py $(echo $t | tr : ' ') > "$tmp/$t.json" 2> "$tmp/$t.err" &
  pids="$pids $!"
done
for p in $pids; do wait $p || { cat "$tmp"/*.err; exit 1; }; done
cat "$tmp"/*.json | python3 -c '
import json, os, statistics, sys
r = {}
for l in sys.stdin:
    for k, v in json.loads(l).items():
        if type(next(iter(v.values()))) is list:
            for t, x in v.items(): r.setdefault(k, {}).setdefault(t, []).extend(x)
        else: r[k] = v
for v in r.values():
    for t, x in v.items():
        if type(x) is list: v[t] = {"median": round(statistics.median(x) * 1000), "min": round(min(x) * 1000), "max": round(max(x) * 1000)}
if os.path.exists("bench/results.json"): r = json.load(open("bench/results.json")) | r
text = "{\n" + ",\n".join(f" {json.dumps(k)}: {json.dumps(r[k])}" for k in sorted(r)) + "\n}\n"
open("bench/results.json", "w").write(text)
print(text)'
