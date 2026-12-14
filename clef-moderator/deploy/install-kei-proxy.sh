#!/bin/sh
set -eu

version="${1:-}"
case "$version" in
  *[!A-Za-z0-9.+-]*|'')
    echo "invalid kei-proxy version: $version" >&2
    exit 2
    ;;
esac

base_url="https://kei-cli-releases.s3.us-east-1.amazonaws.com/kei-proxy/$version"
case "${TARGETARCH:-$(uname -m)}" in
  amd64|x86_64) release_arch=x86_64 ;;
  arm64|aarch64) release_arch=arm64 ;;
  *) echo "unsupported architecture: ${TARGETARCH:-$(uname -m)}" >&2; exit 2 ;;
esac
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
printf '%s  %s\n' "$expected" "$tmp_dir/$archive" | sha256sum --check --status

tar -xzf "$tmp_dir/$archive" -C "$tmp_dir"
install -m 0755 "$tmp_dir/kei-proxy" /usr/local/bin/kei-proxy
