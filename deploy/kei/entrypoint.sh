#!/bin/sh
# Starts kei-proxy, then the Twitch bot, in one container.
#
#   entrypoint.sh [COMMAND] [ARGS...]     COMMAND defaults to /app/twitch
#
# 1. `kei-proxy runtime bootstrap` checks KEI_RUNTIME_TOKEN with Kei.
# 2. `kei-proxy serve` listens on KEI_RUNTIME_SOCKET_PATH.
# 3. The bot starts once kei-proxy reports ready.
#
# The bot never runs without kei-proxy: if a step fails or kei-proxy exits, the
# container exits non-zero and Kubernetes restarts it. This script stays as
# PID 1 to watch both processes, so it does not exec the bot.
#
# kei-proxy gets only the variables named in keep_proxy_env, so the bot's
# secrets (Twitch, Postgres, Discord) are not in its environment. Both run as
# the same user: this limits exposure, it is not an isolation boundary.
set -eu

if [ "$#" -eq 0 ]; then
  set -- /app/twitch
else
  case "$1" in -*) set -- /app/twitch "$@" ;; esac
fi

kei_proxy="${KEI_PROXY_PATH:-/usr/local/bin/kei-proxy}"
ready_timeout="${KEI_PROXY_READY_TIMEOUT:-60}"
export KEI_RUNTIME_SOCKET_PATH="${KEI_RUNTIME_SOCKET_PATH:-/run/kei-proxy/runtime.sock}"
export KEI_RUNTIME_STATE_DIR="${KEI_RUNTIME_STATE_DIR:-/data/kei-proxy}"

log() { echo "entrypoint: $*" >&2; }
fail() { log "$*; not starting the bot"; exit 1; }

case "$ready_timeout" in
  ''|*[!0-9]*) fail "KEI_PROXY_READY_TIMEOUT must be a whole number of seconds" ;;
esac
# kei-proxy sets the mode of its state directory, so this user must own it. A
# volume mounted there belongs to root in Kubernetes (fsGroup gives access, not
# ownership); mounted on the parent, the directory is created here and owned.
mkdir -p "$KEI_RUNTIME_STATE_DIR" 2>/dev/null || true
if [ ! -d "$KEI_RUNTIME_STATE_DIR" ] || [ ! -O "$KEI_RUNTIME_STATE_DIR" ]; then
  fail "$KEI_RUNTIME_STATE_DIR is not a directory owned by UID $(id -u); mount its volume on the parent directory, writable by that UID"
fi
socket_dir="$(dirname "$KEI_RUNTIME_SOCKET_PATH")"
if [ ! -d "$socket_dir" ] || [ ! -w "$socket_dir" ]; then
  fail "$socket_dir is not a directory that UID $(id -u) can write to"
fi

# Unsets every variable kei-proxy does not need. An allowlist, so a secret
# added to the bot later stays out without a change here. Names only: no value
# is printed or put on a command line.
keep_proxy_env() {
  for name in $(awk 'BEGIN { for (name in ENVIRON) print name }'); do
    case "$name" in
      *[!A-Za-z0-9_]*) ;; # not a shell variable name
      KEI_*|PATH|HOME|PWD|TMPDIR|TZ|SSL_CERT_FILE|SSL_CERT_DIR) ;;
      HTTP_PROXY|HTTPS_PROXY|NO_PROXY|http_proxy|https_proxy|no_proxy) ;;
      *) unset "$name" ;;
    esac
  done
}

# Call in a subshell: replaces it with kei-proxy. Its TCP listener stays on
# loopback; the bot uses the socket.
exec_kei_proxy() {
  keep_proxy_env
  export KEI_PROXY_LISTEN_ADDR=127.0.0.1:8085
  exec "$kei_proxy" "$@"
}

proxy_pid=
bot_pid=

alive() { kill -0 "$1" 2>/dev/null; }

stop_process() {
  [ -n "$1" ] || return 0
  kill -TERM "$1" 2>/dev/null || true
  wait "$1" 2>/dev/null || true
}

# The bot stops first, so kei-proxy can send the last audit records.
stop_all() {
  trap '' TERM INT
  stop_process "$bot_pid"
  stop_process "$proxy_pid"
}
trap 'log "stopping"; stop_all; exit 143' TERM INT

# In the background, because a shell handles signals during `wait` but not
# during a foreground command.
(exec_kei_proxy runtime bootstrap) &
proxy_pid=$!
wait "$proxy_pid" || fail "kei-proxy runtime bootstrap failed"

(exec_kei_proxy serve) &
proxy_pid=$!

waited=0
until (exec_kei_proxy status) >/dev/null 2>&1; do
  alive "$proxy_pid" || fail "kei-proxy serve exited before it was ready"
  if [ "$waited" -ge "$ready_timeout" ]; then
    stop_all
    fail "kei-proxy serve was not ready after ${ready_timeout}s"
  fi
  sleep 1
  waited=$((waited + 1))
done
log "kei-proxy is ready; starting the bot"

"$@" &
bot_pid=$!

while alive "$proxy_pid" && alive "$bot_pid"; do
  sleep 1
done

if alive "$bot_pid"; then
  log "kei-proxy exited; stopping the bot"
  stop_all
  exit 1
fi
status=0
wait "$bot_pid" || status=$?
log "the bot exited with status $status"
stop_all
exit "$status"
