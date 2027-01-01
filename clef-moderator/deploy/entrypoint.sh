#!/usr/bin/env bash
# clef-moderator supervisor: kei-proxy first, then the bot, in one container.
# Adapted from HaikeiLabs/kei-chat-harness scripts/discord-entrypoint.sh (main,
# 2026-12-14). The bot asks the daemon (Unix socket) before every Discord action.
#
# kei-proxy is never a sidecar (owner rule; ADR-036 §10, HAI-492 test 1). It runs
# in the gateway's own container: `kei-proxy serve` starts first, and the gateway
# starts only once serve answers /readyz on the private Unix socket. serve owns
# the runtime state directory and runs the heartbeat, the policy refresher and
# the audit collector itself (kei-proxy 0.2.x), so nothing else of kei-proxy is
# started. The two processes live and die together: when either exits, the other
# is stopped and the container exits, and Kubernetes restarts it. There is never
# a gateway without its governor.
#
# serve keeps its TCP listener (KEI_PROXY_LISTEN_ADDR, default 127.0.0.1:8085)
# on loopback; a non-loopback value refuses to start. kei-proxy's /mcp route is
# not enabled: the Discord gateway does not use MCP connectors (owner,
# 2026-10-14).
#
# Each process gets only its own environment, as when they were two containers:
# the gateway never inherits the daemon's listener, credential-release and
# service-assertion settings, and serve never inherits the gateway's secrets.
# Both run as the same user in one container, so this keeps each process's
# environment minimal; it is not an isolation boundary.
#
# Without KEI_PROXY_SERVE=true (local runs, legacy non-runtime deployments) the
# gateway runs alone, as before.
set -euo pipefail

if [[ "${KEI_PROXY_SERVE:-}" != "true" ]]; then
  exec "$@"
fi

if [[ $# -eq 0 ]]; then
  echo "clef-entrypoint: no bot command given" >&2
  exit 64
fi

# A fresh data volume has no state folder yet: make it (mode 0700) if we can.
if [[ -n "${KEI_RUNTIME_STATE_DIR:-}" && ! -e "$KEI_RUNTIME_STATE_DIR" ]]; then
  mkdir -p -m 0700 "$KEI_RUNTIME_STATE_DIR" 2>/dev/null || true
fi
if [[ ! -d "${KEI_RUNTIME_STATE_DIR:-}" ]] || [[ ! -w "${KEI_RUNTIME_STATE_DIR:-}" ]]; then
  echo "KEI_RUNTIME_STATE_DIR (${KEI_RUNTIME_STATE_DIR:-unset}) is not a writable directory; refusing to start" >&2
  exit 1
fi

socket="${KEI_RUNTIME_SOCKET_PATH:=/run/kei-proxy/runtime.sock}"
export KEI_RUNTIME_SOCKET_PATH
export KEI_PROXY_LISTEN_ADDR="${KEI_PROXY_LISTEN_ADDR:-127.0.0.1:8085}"
ready_timeout="${KEI_PROXY_READY_TIMEOUT:-60}"
kei_proxy_bin="${KEI_PROXY_PATH:-/usr/local/bin/kei-proxy}"

# require_loopback NAME VALUE: VALUE must be host:port with a loopback host.
require_loopback() {
  local name="$1" value="$2" host
  host="${value%:*}"
  case "$host" in
    127.0.0.1 | localhost | "[::1]") return 0 ;;
  esac
  echo "$name ($value) must be a loopback address (127.0.0.1, localhost or [::1]); refusing to start" >&2
  exit 1
}
require_loopback KEI_PROXY_LISTEN_ADDR "$KEI_PROXY_LISTEN_ADDR"

# Settings only the daemon reads, and secrets only the gateway reads.
proxy_only=(
  KEI_PROXY_LISTEN_ADDR
  KEI_CREDENTIAL_RELEASE
  KEI_CREDENTIAL_RELEASE_URL
)
gateway_only=(
  DISCORD_BOT_TOKEN
)
serve_env=()
for name in "${gateway_only[@]}"; do serve_env+=(-u "$name"); done
gateway_env=()
for name in "${proxy_only[@]}"; do gateway_env+=(-u "$name"); done

# `exec` in a background subshell makes $! the process itself, so signals reach
# it rather than a wrapper.
(exec env "${serve_env[@]}" "$kei_proxy_bin" serve) &
serve_pid=$!

ready=0
for _ in $(seq $((ready_timeout * 5))); do
  if curl -fsS --unix-socket "$socket" http://kei-proxy/readyz >/dev/null 2>&1; then
    ready=1
    break
  fi
  if ! kill -0 "$serve_pid" 2>/dev/null; then
    echo "kei-proxy serve exited before becoming ready" >&2
    exit 1
  fi
  sleep 0.2
done
if [[ "$ready" -ne 1 ]]; then
  echo "kei-proxy serve not ready after ${ready_timeout}s; refusing to start the gateway" >&2
  kill -TERM "$serve_pid" 2>/dev/null || true
  exit 1
fi

(exec env "${gateway_env[@]}" "$@") &
gateway_pid=$!

shutdown() {
  kill -TERM "$gateway_pid" "$serve_pid" 2>/dev/null || true
}
trap shutdown TERM INT

# The first process out takes the container down; serve gets its graceful
# window to flush the audit spool. (A poll, not `wait -n`, so the script runs
# on any bash.)
set +e
while kill -0 "$serve_pid" 2>/dev/null && kill -0 "$gateway_pid" 2>/dev/null; do
  sleep 0.5
done
if kill -0 "$gateway_pid" 2>/dev/null; then
  wait "$serve_pid"
  status=$?
  [[ "$status" -eq 0 ]] && status=1 # serve must not exit on its own
else
  wait "$gateway_pid"
  status=$?
fi
shutdown
wait
exit "$status"
