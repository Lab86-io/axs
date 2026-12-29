#!/bin/sh
# Builds the website, ready to be served from any folder.
#   scripts/site.sh FOLDER
set -eu
cd "$(dirname "$0")/.."
out=${1:?usage: scripts/site.sh FOLDER}
mkdir -p "$out/conformance"
out=$(cd "$out" && pwd)
cp -R site/. "$out/"
rm -r "$out/pages"
cp conformance/screen.json conformance/decode.py "$out/conformance/"
go -C site/pages run . "$out"
