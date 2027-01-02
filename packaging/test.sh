#!/bin/sh
# Test the downloads in temporary prefixes, without overwriting a user's installation.
set -eu
cd "$(dirname "$0")/.."
root=$PWD
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
version=$("$root/dist/access-linux-amd64" version)
check() { test "$("$1" version)" = "$version"; }
export ACCESS_BIN="$tmp/path with spaces" ACCESS_RELEASES="file://$root/dist"
sh dist/install.sh
check "$ACCESS_BIN/access"
# A failed update must keep the working executable.
mkdir "$tmp/bad"
ln -s "$root/dist/access-linux-amd64" "$tmp/bad/"
printf '%064d  access-linux-amd64\n' 0 > "$tmp/bad/SHA256SUMS"
if ACCESS_RELEASES="file://$tmp/bad" sh dist/install.sh; then exit 1; fi
check "$ACCESS_BIN/access"
tar -xzf dist/access-linux-amd64.tar.gz -C "$tmp"
check "$tmp/access-linux-amd64/access"
npm install --global --prefix "$tmp/npm" --ignore-scripts --no-audit --no-fund --offline "$root/dist/access-shell.tgz"
check "$tmp/npm/bin/access"
python3 -m venv "$tmp/venv"
"$tmp/venv/bin/pip" install --no-index --find-links dist/wheels access-shell
check "$tmp/venv/bin/access"
# Simulate the flat GitHub release layout used by the Pages workflow.
mkdir "$tmp/files"
cp dist/access-* dist/install.* dist/homebrew/access.rb dist/wheels/*.whl dist/SHA256SUMS "$tmp/files/"
(cd "$tmp/files" && sha256sum --check --quiet SHA256SUMS)
python3 packaging/wheels.py "${version#access/}" "$tmp/files" > "$tmp/wheels.html"
python3 packaging/scoop.py "${version#access/}" "$tmp/files" > "$tmp/scoop.json"
python3 - <<'PY'
from pathlib import Path
import hashlib
import zipfile

root = Path("dist")
with zipfile.ZipFile(root / "access-winget.zip") as winget, zipfile.ZipFile(next(root.glob("*.nupkg"))) as choco:
    manifest = winget.read("Lab86.Access.installer.yaml").decode()
    assert "tools/chocolateyinstall.ps1" in choco.namelist()
    for cpu in ("arm64", "amd64"):
        linux = (root / f"access-linux-{cpu}").read_bytes()
        assert "sha256:" + hashlib.sha256(linux).hexdigest() in (root / "access-container.Dockerfile").read_text()
        name = f"access-windows-{cpu}.exe"
        exe = (root / name).read_bytes()
        assert name in manifest and hashlib.sha256(exe).hexdigest().upper() in manifest
        assert choco.read(f"tools/{cpu}.bin") == exe
        with zipfile.ZipFile(root / name.replace(".exe", ".zip")) as z:
            assert z.read(name[:-4] + "/access.exe") == exe
PY

# Use only the local signed repository, with separate apt state and no system hooks.
mkdir -p "$tmp/apt/lists/partial" "$tmp/apt/archives/partial" "$tmp/apt/empty"
touch "$tmp/apt/status"
cat > "$tmp/apt/isolated.conf" <<EOF
Dir::Etc::parts "$tmp/apt/empty";
Dir::Etc::sourcelist "$root/dist/site/apt/access.sources";
Dir::Etc::sourceparts "$tmp/apt/empty";
Dir::State::lists "$tmp/apt/lists";
Dir::State::status "$tmp/apt/status";
Dir::Cache "$tmp/apt";
Dir::Cache::archives "$tmp/apt/archives";
Acquire::Languages "none";
EOF
(
  cd "$tmp/apt"
  export APT_CONFIG="$tmp/apt/isolated.conf"
  apt-get update -qq
  apt-get -qq download access
  cmp access_*.deb "$root/dist/access-linux-amd64.deb"
)
