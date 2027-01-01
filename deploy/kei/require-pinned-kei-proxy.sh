#!/bin/sh
# require-pinned-kei-proxy.sh REQUESTED PIN_FILE
#
# Prints the kei-proxy version the image must install: the reviewed pin in
# PIN_FILE (kei-proxy.version). REQUESTED is the KEI_PROXY_VERSION build-arg;
# it may be empty, or must equal the pin. Any other value is refused, so a new
# kei-proxy release (or an unpinned latest.txt lookup) cannot reach an image
# until a reviewed PR bumps kei-proxy.version.
set -eu

requested="${1:-}"
pin_file="${2:?usage: require-pinned-kei-proxy.sh REQUESTED PIN_FILE}"

if [ ! -r "$pin_file" ]; then
  echo "kei-proxy.version pin file not found: $pin_file" >&2
  exit 1
fi
pinned="$(cat "$pin_file")"
if ! printf '%s\n' "$pinned" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+'; then
  echo "kei-proxy.version must hold one exact x.y.z version" >&2
  exit 1
fi

if [ -n "$requested" ] && [ "$requested" != "$pinned" ]; then
  echo "requested kei-proxy $requested but kei-proxy.version pins $pinned; bump kei-proxy.version in a reviewed PR to ship a new kei-proxy" >&2
  exit 1
fi
printf '%s\n' "$pinned"
