#!/bin/sh
# install-kei-proxy.sh VERSION CHECKSUMS_FILE [DEST_DIR]
#
# Downloads the kei-proxy Linux release for TARGETARCH (default: this machine),
# checks it against CHECKSUMS_FILE and installs the binary in DEST_DIR (default
# /usr/local/bin). Installs nothing if any step fails.
#
# From clef-moderator/deploy on feat/clef-moderator. Differences: the SHA-256
# values come from this repository (kei-proxy.sha256), because a list downloaded
# from the same bucket cannot show that the release was replaced; HTTPS only;
# DEST_DIR, for the tests.
set -eu

version="${1:-}"
checksums="${2:?usage: install-kei-proxy.sh VERSION CHECKSUMS_FILE [DEST_DIR]}"
dest_dir="${3:-/usr/local/bin}"
case "$version" in
  *[!A-Za-z0-9.+-]*|'')
    echo "invalid kei-proxy version: '$version'" >&2
    exit 2
    ;;
esac

arch="${TARGETARCH:-$(uname -m)}"
case "$arch" in
  amd64|x86_64) release_arch=x86_64 ;;
  arm64|aarch64) release_arch=arm64 ;;
  *) echo "unsupported architecture: $arch" >&2; exit 2 ;;
esac

archive="kei-proxy_${version}_Linux_${release_arch}.tar.gz"
expected="$(awk -v name="$archive" '$2 == name { print $1; exit }' "$checksums")"
if [ -z "$expected" ]; then
  echo "no checksum for $archive in $checksums; add it when you change kei-proxy.version" >&2
  exit 1
fi

tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT
curl --proto '=https' -fsSL --retry 3 -o "$tmp_dir/$archive" \
  "https://kei-cli-releases.s3.us-east-1.amazonaws.com/kei-proxy/$version/$archive"

actual="$(sha256sum "$tmp_dir/$archive" | awk '{ print $1 }')"
if [ "$actual" != "$expected" ]; then
  echo "checksum mismatch for $archive: expected $expected, got $actual" >&2
  exit 1
fi

tar -xzf "$tmp_dir/$archive" -C "$tmp_dir" kei-proxy
install -m 0755 "$tmp_dir/kei-proxy" "$dest_dir/kei-proxy"
