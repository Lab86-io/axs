#!/bin/sh
# Makes signed apt and dnf repositories out of deb and rpm files.
#   packaging/repos.sh FOLDER_WITH_PACKAGES OUTPUT_FOLDER URL
# The key that signs them comes from $PACKAGES_KEY, or a new one for a test.
# It needs apt-utils, createrepo-c, rpm and gnupg, and touches nothing but the output.
set -eu
from=$(cd "$1" && pwd)
mkdir -p "$2/apt" "$2/rpm"
out=$(cd "$2" && pwd)
url=$3

GNUPGHOME=$(mktemp -d)
export GNUPGHOME
trap 'gpgconf --kill gpg-agent 2>/dev/null || true; rm -rf "$GNUPGHOME"' EXIT
if [ -n "${PACKAGES_KEY:-}" ]; then
  printf '%s\n' "$PACKAGES_KEY" | gpg --batch --quiet --import
else
  echo "repos.sh: signing with a throwaway key" >&2
  gpg --batch --quiet --passphrase '' --quick-gen-key 'access packages (test)' rsa3072 sign never
fi
sign() { gpg --batch --quiet --yes --digest-algo SHA512 "$@"; }
gpg --armor --export > "$out/key.asc"

# apt
cd "$out/apt"
mkdir -p pool
for f in "$from"/*.deb; do # apt-ftparchive reads the architecture from the name
  cp "$f" "pool/access_$(dpkg-deb -f "$f" Version)_$(dpkg-deb -f "$f" Architecture).deb"
done
for arch in amd64 arm64; do
  d=dists/stable/main/binary-$arch
  mkdir -p "$d"
  apt-ftparchive --arch "$arch" packages pool > "$d/Packages"
  grep -q '^Package: access$' "$d/Packages"
  gzip -9nk "$d/Packages"
done
apt-ftparchive -o APT::FTPArchive::Release::Origin=access -o APT::FTPArchive::Release::Label=access \
  -o APT::FTPArchive::Release::Suite=stable -o APT::FTPArchive::Release::Codename=stable \
  -o APT::FTPArchive::Release::Components=main -o "APT::FTPArchive::Release::Architectures=amd64 arm64" \
  -o APT::FTPArchive::Release::Acquire-By-Hash=no release dists/stable > Release
mv Release dists/stable/Release
sign --clearsign -o dists/stable/InRelease dists/stable/Release
sign --armor --detach-sign -o dists/stable/Release.gpg dists/stable/Release
{ # apt trusts the key inside this file for this repository only
  printf 'Types: deb\nURIs: %s/apt\nSuites: stable\nComponents: main\nSigned-By:\n' "$url"
  sed 's/^$/./; s/^/ /' "$out/key.asc"
} > access.sources

# dnf, yum and zypper
cd "$out/rpm"
cp "$from"/*.rpm .
rpmsign --define "__gpg $(command -v gpg)" --define "_gpg_name $(gpg --batch --with-colons --list-secret-keys | awk -F: '$1 == "fpr" { print $10; exit }')" \
  --addsign ./*.rpm > /dev/null
createrepo_c --quiet --general-compress-type=gz . # which every version of dnf reads
sign --armor --detach-sign -o repodata/repomd.xml.asc repodata/repomd.xml
cp "$out/key.asc" repodata/repomd.xml.key
cat > access.repo <<REPO
[access]
name=access
baseurl=$url/rpm
enabled=1
repo_gpgcheck=1
gpgcheck=1
gpgkey=$url/key.asc
REPO
