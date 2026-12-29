#!/bin/sh
# Run this once, before the first public commit:
#   scripts/set-repo.sh OWNER/REPO
# It puts the repository's address into the Go module path and the documents.
set -eu
cd "$(dirname "$0")/.."
repo=${1:?usage: scripts/set-repo.sh OWNER/REPO}
case $repo in */*/* | *[!A-Za-z0-9._/-]*) echo "expected OWNER/REPO" >&2; exit 1 ;; */*) ;; *) echo "expected OWNER/REPO" >&2; exit 1 ;; esac
edit() { sed "$1" "$2" > "$2.tmp" && cat "$2.tmp" > "$2" && rm "$2.tmp"; }
find . -name '*.go' -o -name go.mod -o -name build.sh -o -name README.md | grep -v '^./dist/' | while read -r f; do
  edit "s|axs\.dev/axs|github.com/$repo|g" "$f"
done
edit "s|^Then point it at a machine|With Go: \`go install github.com/$repo/cmd/axs@latest\`.\\
\\
Then point it at a machine|" README.md
for f in README.md site/index.html; do edit "s|@RELEASES@|https://github.com/$repo/releases/latest/download|g" $f; done
edit "s|href=\"axs-src.tar.gz\"|href=\"https://github.com/$repo\"|" site/index.html
gofmt -w cmd internal bench
echo "Done. Check with: go build ./... && scripts/build.sh 0.2.0 https://github.com/$repo/releases/download/v0.2.0"
