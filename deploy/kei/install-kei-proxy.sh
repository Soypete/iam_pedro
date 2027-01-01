#!/bin/sh
# install-kei-proxy.sh VERSION [DEST_DIR]
#
# Downloads the kei-proxy Linux release for TARGETARCH (default: this machine),
# checks it against the release's SHA-256 list and installs the binary in
# DEST_DIR (default /usr/local/bin). Installs nothing if any step fails.
set -eu

version="${1:-}"
dest_dir="${2:-/usr/local/bin}"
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

base_url="https://kei-cli-releases.s3.us-east-1.amazonaws.com/kei-proxy/$version"
archive="kei-proxy_${version}_Linux_${release_arch}.tar.gz"
checksums="kei-proxy_${version}_checksums.txt"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "$tmp_dir"' EXIT

curl -fsSL --retry 3 "$base_url/$archive" -o "$tmp_dir/$archive"
curl -fsSL --retry 3 "$base_url/$checksums" -o "$tmp_dir/$checksums"

expected="$(awk -v name="$archive" '$2 == name { print $1; exit }' "$tmp_dir/$checksums")"
if [ -z "$expected" ]; then
  echo "checksum entry not found for $archive" >&2
  exit 1
fi
actual="$(sha256sum "$tmp_dir/$archive" | awk '{ print $1 }')"
if [ "$actual" != "$expected" ]; then
  echo "checksum mismatch for $archive: expected $expected, got $actual" >&2
  exit 1
fi

tar -xzf "$tmp_dir/$archive" -C "$tmp_dir" kei-proxy
install -m 0755 "$tmp_dir/kei-proxy" "$dest_dir/kei-proxy"
