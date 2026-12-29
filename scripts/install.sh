#!/bin/sh
# Installs axs for the current user. It does not use sudo, edit your shell's
# files or start anything.
#   AXS_BIN       where to put it (default ~/.local/bin)
#   AXS_RELEASES  where to download from
set -eu

main() {
  url=${AXS_RELEASES:-@RELEASES@}
  dir=${AXS_BIN:-$HOME/.local/bin}
  case $(uname -s) in Linux) os=linux ;; Darwin) os=darwin ;; *) fail "there is no build for $(uname -s). On Windows, use install.ps1" ;; esac
  case $(uname -m) in x86_64 | amd64) arch=amd64 ;; aarch64 | arm64) arch=arm64 ;; *) fail "there is no build for $(uname -m)" ;; esac
  # A shell running under Rosetta reports the wrong chip.
  if [ $os = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then arch=arm64; fi
  name=axs-$os-$arch

  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  get "$url/SHA256SUMS" "$tmp/sums"
  get "$url/$name" "$tmp/axs"
  want=$(awk -v n="$name" '$2 == n || $2 == "*" n { print $1 }' "$tmp/sums")
  if command -v sha256sum >/dev/null; then have=$(sha256sum "$tmp/axs"); else have=$(shasum -a 256 "$tmp/axs"); fi
  [ -n "$want" ] && [ "$want" = "${have%% *}" ] || fail "the download does not match its checksum"

  mkdir -p "$dir"
  chmod 755 "$tmp/axs"
  mv -f "$tmp/axs" "$dir/axs"
  echo "Installed $("$dir/axs" version) to $dir/axs"
  case :$PATH: in
    *":$dir:"*) echo "Next: axs up HOST, for a machine you can already reach with ssh. With Tailscale: axs service install --tailnet, on each machine." ;;
    *) echo "$dir is not in your PATH. Add it, or run $dir/axs up HOST." ;;
  esac
}

get() {
  if command -v curl >/dev/null; then curl -fsSL -o "$2" "$1"
  elif command -v wget >/dev/null; then wget -qO "$2" "$1"
  else fail "this needs curl or wget"; fi || fail "could not download $1"
}

fail() {
  echo "axs was not installed: $1" >&2
  exit 1
}

main # last, so that a download cut short runs nothing
