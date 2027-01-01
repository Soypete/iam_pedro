#!/bin/sh
# Starts kei-proxy, then the Twitch bot, in one container.
#
#   entrypoint.sh [COMMAND] [ARGS...]     COMMAND defaults to default_cmd
#
# 1. `kei-proxy runtime bootstrap` checks KEI_RUNTIME_TOKEN with Kei.
# 2. `kei-proxy serve` listens on KEI_RUNTIME_SOCKET_PATH.
# 3. The bot starts once kei-proxy is ready.
#
# KEI_PROXY_READY_TIMEOUT is the limit for steps 1 and 2 together, in whole
# seconds (default 60). KEI_PROXY_BIN is the kei-proxy binary.
#
# The bot never runs without kei-proxy: if a step fails or kei-proxy exits, the
# container exits non-zero and Kubernetes restarts it. This script stays as
# PID 1 to watch both processes, so it does not exec the bot.
#
# Exit codes: 1 startup failed; 143 stopped by SIGTERM; 130 by SIGINT; otherwise
# the code of whichever process exited first (1 if kei-proxy exited with 0).
#
# kei-proxy gets only the variables named in exec_kei_proxy, so the bot's
# secrets (Twitch, Postgres, Discord) are not in its environment. Both run as
# the same user: this limits exposure, it is not an isolation boundary.
#
# Based on clef-moderator/deploy/entrypoint.sh on feat/clef-moderator.
# Differences: POSIX sh, because the image has no bash; bootstrap before serve;
# an allowlist for kei-proxy's environment; `kei-proxy status` instead of curl;
# bounded stops; kei-proxy is always on.
set -eu

default_cmd=/app/twitch
if [ "$#" -eq 0 ]; then
  set -- "$default_cmd"
else
  case "$1" in -*) set -- "$default_cmd" "$@" ;; esac
fi

kei_proxy="${KEI_PROXY_BIN:-/usr/local/bin/kei-proxy}"
ready_timeout="${KEI_PROXY_READY_TIMEOUT:-60}"
probe_timeout=5
# Seconds from SIGTERM to SIGKILL. Together they must stay below the pod's
# terminationGracePeriodSeconds (default 30). kei-proxy uses up to 5s to send its
# last audit records (KEI_AUDIT_FINAL_FLUSH_TIMEOUT).
bot_stop_timeout=10
proxy_stop_timeout=10
export KEI_RUNTIME_SOCKET_PATH="${KEI_RUNTIME_SOCKET_PATH:-/run/kei-proxy/runtime.sock}"
export KEI_RUNTIME_STATE_DIR="${KEI_RUNTIME_STATE_DIR:-/data/kei-proxy}"
export KEI_PROXY_LISTEN_ADDR="${KEI_PROXY_LISTEN_ADDR:-127.0.0.1:8085}"

log() { echo "entrypoint: $*" >&2; }
fail() { log "$*; not starting the bot"; exit 1; }

# For a token delivered as a file, such as by the OpenBao agent injector.
if [ -n "${KEI_RUNTIME_TOKEN_FILE:-}" ]; then
  KEI_RUNTIME_TOKEN="$(cat "$KEI_RUNTIME_TOKEN_FILE" 2>/dev/null)" || fail "cannot read KEI_RUNTIME_TOKEN_FILE ($KEI_RUNTIME_TOKEN_FILE)"
  export KEI_RUNTIME_TOKEN
  unset KEI_RUNTIME_TOKEN_FILE
fi
[ -n "${KEI_RUNTIME_TOKEN:+set}" ] || fail "KEI_RUNTIME_TOKEN is not set"
[ -n "${KEI_RUNTIME_CONTROL_PLANE_URL:-}" ] || fail "KEI_RUNTIME_CONTROL_PLANE_URL is not set"
case "$ready_timeout" in
  ''|*[!0-9]*) fail "KEI_PROXY_READY_TIMEOUT must be a whole number of seconds" ;;
esac
case "${KEI_PROXY_LISTEN_ADDR%:*}" in
  127.0.0.1|localhost|'[::1]') ;;
  *) fail "KEI_PROXY_LISTEN_ADDR ($KEI_PROXY_LISTEN_ADDR) must be a loopback address and port" ;;
esac
case "${KEI_PROXY_LISTEN_ADDR##*:}" in
  ''|*[!0-9]*) fail "KEI_PROXY_LISTEN_ADDR ($KEI_PROXY_LISTEN_ADDR) must end in a port number" ;;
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

# Call in a subshell: replaces it with kei-proxy, without any variable that is
# not listed here. An allowlist, so a secret added to the bot later stays out
# without a change here. `env -u NAME`, not `env -i NAME=VALUE`, which would put
# the token on a command line.
exec_kei_proxy() {
  set -- "$kei_proxy" "$@"
  while IFS= read -r name; do
    case "$name" in
      '') ;;
      *[!A-Za-z0-9_]*) set -- -u "$name" "$@" ;;
      KEI_*|PATH|HOME|PWD|TMPDIR|TZ|SSL_CERT_FILE|SSL_CERT_DIR) ;;
      HTTP_PROXY|HTTPS_PROXY|NO_PROXY|http_proxy|https_proxy|no_proxy) ;;
      *) set -- -u "$name" "$@" ;;
    esac
  done <<EOF
$(awk 'BEGIN { for (name in ENVIRON) print name }')
EOF
  exec env "$@"
}

# Empty unless the process is running or not yet waited for: after `wait` the
# system can give the number to another process.
proxy_pid=
bot_pid=

alive() { kill -0 "$1" 2>/dev/null; }

# `kill -0` also succeeds for a child that has exited but not been reaped.
# `wait` reaps every exited child, so the sleep is a child to wait for; it also
# lets a signal interrupt the pause.
pause() {
  sleep "$1" &
  wait "$!" || true
}

# exits_within PID SECONDS
exits_within() {
  deadline=$(($(date +%s) + $2))
  while alive "$1"; do
    [ "$(date +%s)" -lt "$deadline" ] || return 1
    pause 0.1
  done
}

# stop_process PID SECONDS: SIGTERM, then SIGKILL if it is still running.
stop_process() {
  [ -n "$1" ] || return 0
  kill -TERM "$1" 2>/dev/null || true
  if ! exits_within "$1" "$2"; then
    log "process $1 did not stop in ${2}s; killing it"
    kill -KILL "$1" 2>/dev/null || true
  fi
  wait "$1" 2>/dev/null || true
}

# The bot stops first, so kei-proxy can send the last audit records.
stop_all() {
  trap '' TERM INT
  stop_process "$bot_pid" "$bot_stop_timeout"
  bot_pid=
  stop_process "$proxy_pid" "$proxy_stop_timeout"
  proxy_pid=
}
trap 'log "stopping"; stop_all; exit 143' TERM
trap 'log "stopping"; stop_all; exit 130' INT

# True when serve answers on the socket. In 0.24.0 `status` agrees with GET
# /readyz: neither means that serve has reached Kei or loaded a policy.
# Bootstrap has checked the token by then, and serve denies every call until it
# has a policy.
proxy_ready() {
  (exec_kei_proxy status) >/dev/null 2>&1 &
  probe_pid=$!
  if ! exits_within "$probe_pid" "$probe_timeout"; then
    kill -KILL "$probe_pid" 2>/dev/null || true
  fi
  wait "$probe_pid" 2>/dev/null
}

# In the background, because a shell handles signals during `wait` but not
# during a foreground command.
ready_deadline=$(($(date +%s) + ready_timeout))
(exec_kei_proxy runtime bootstrap) &
proxy_pid=$!
if ! exits_within "$proxy_pid" "$ready_timeout"; then
  stop_all
  fail "kei-proxy runtime bootstrap did not finish in ${ready_timeout}s"
fi
wait "$proxy_pid" || fail "kei-proxy runtime bootstrap failed"
proxy_pid=

(exec_kei_proxy serve) &
proxy_pid=$!

until proxy_ready; do
  alive "$proxy_pid" || fail "kei-proxy serve exited before it was ready"
  if [ "$(date +%s)" -ge "$ready_deadline" ]; then
    stop_all
    fail "kei-proxy serve was not ready ${ready_timeout}s after startup began"
  fi
  pause 0.5
done
log "kei-proxy is ready; starting the bot"

"$@" &
bot_pid=$!

while alive "$proxy_pid" && alive "$bot_pid"; do
  pause 1
done

status=0
if alive "$bot_pid"; then
  wait "$proxy_pid" || status=$?
  proxy_pid=
  log "kei-proxy exited with status $status; stopping the bot"
  [ "$status" -ne 0 ] || status=1
else
  wait "$bot_pid" || status=$?
  bot_pid=
  log "the bot exited with status $status"
fi
stop_all
exit "$status"
