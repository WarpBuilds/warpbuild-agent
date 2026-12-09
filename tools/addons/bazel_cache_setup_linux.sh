#!/bin/bash
set -uo pipefail

write="${WARPBUILD_BAZEL_CACHE_WRITE:-false}"
root="${WARPBUILD_BAZEL_CACHE_ROOT:-}"
sudo_cmd="${WARPBUILD_BAZEL_CACHE_SUDO-sudo}"
agentd="${WARPBUILD_BAZEL_CACHE_AGENTD:-/usr/local/bin/warpbuild-agentd}"
systemctl_cmd="${WARPBUILD_BAZEL_CACHE_SYSTEMCTL:-systemctl}"
wait_seconds="${WARPBUILD_BAZEL_CACHE_WAIT_SECONDS:-15}"
skip_reason="${WARPBUILD_BAZEL_CACHE_SKIP:-}"

unit=warpbuild-bazel-cache.service
unit_file="$root/run/systemd/system/$unit"
env_file="$root/etc/warpbuild/bazel-cache.env"
port_file="$root/run/warpbuild-bazel-cache/port"
rc="$root/etc/bazel.bazelrc"
begin="# BEGIN warpbuild bazel cache"
end="# END warpbuild bazel cache"
started=""
work=""

log() { echo "[bazel-cache] $*"; }

without_block() {
  if [ -f "$rc" ]; then
    sed "/^$begin\$/,/^$end\$/d" "$rc"
  fi
}

# A block left from before points Bazel at a server that is not running, so a skip takes it out.
skip() {
  log "Bazel remote cache not configured: $*"
  if [ -n "$started" ]; then
    $sudo_cmd "$systemctl_cmd" stop "$unit" >/dev/null 2>&1
  fi
  if [ -n "$work" ] && [ -f "$rc" ] && grep -qxF "$begin" "$rc"; then
    without_block >"$work/bazelrc.kept" && $sudo_cmd cp "$work/bazelrc.kept" "$rc"
  fi
  exit 0
}

work="$(mktemp -d)" || skip "no temporary directory"
trap 'rm -rf "$work"' EXIT
[ -z "$skip_reason" ] || skip "$skip_reason"

case "$write" in
true | false) ;;
*) write=false ;;
esac
command -v curl >/dev/null 2>&1 || skip "curl not found"
curl -V 2>/dev/null | grep -qw HTTP2 || skip "curl has no HTTP/2"
[ -x "$agentd" ] || skip "$agentd not found"
# An agentd without the cache command would run as a second agent for "cache serve", so read its help first.
help="$("$agentd" cache serve --help 2>/dev/null)"
case "$help" in
*"cache serve"*) ;;
*) skip "$agentd has no cache command" ;;
esac

printf 'WRITE=%s\n' "$write" >"$work/env"
cat >"$work/unit" <<EOF
[Unit]
Description=WarpBuild Bazel remote cache
Wants=network-online.target
After=network-online.target mnt-warpbuild\\x2dcache.mount

[Service]
ExecStart=$agentd cache serve
ExecStop=$agentd cache finish
Restart=on-failure
TimeoutStopSec=30
EOF

$sudo_cmd mkdir -p "$(dirname "$env_file")" "$(dirname "$unit_file")" || skip "cannot create the config folders"
$sudo_cmd install -m 0644 "$work/env" "$env_file" || skip "cannot write $env_file"
$sudo_cmd install -m 0644 "$work/unit" "$unit_file" || skip "cannot install $unit"
$sudo_cmd "$systemctl_cmd" daemon-reload || skip "systemctl daemon-reload failed"
# fstrim would be slow on the lazily fetched cache disk, and the save would store every block it trims.
if ! out="$($sudo_cmd "$systemctl_cmd" mask --runtime --now fstrim.timer fstrim.service 2>&1)"; then
  log "WARNING: could not stop fstrim, which would trim the cache disk slowly: $(printf '%s' "$out" | tr '\n' ' ')"
fi
started=1
$sudo_cmd "$systemctl_cmd" start "$unit" || skip "$unit did not start"

printf '\0\0\0\0\0' >"$work/request"
healthy() {
  curl -sS --http2-prior-knowledge --max-time 3 \
    -H 'content-type: application/grpc' \
    -H 'te: trailers' \
    --data-binary @"$work/request" \
    -D "$work/headers" -o /dev/null \
    "http://127.0.0.1:$1/build.bazel.remote.execution.v2.Capabilities/GetCapabilities" 2>"$work/curl.err" || return 1
  tr -d '\r' <"$work/headers" >"$work/headers.txt"
  grep -qE '^HTTP/2 200' "$work/headers.txt" && grep -qiE '^grpc-status: *0$' "$work/headers.txt"
}

port=""
deadline=$((SECONDS + wait_seconds))
while :; do
  candidate="$(cat "$port_file" 2>/dev/null)"
  if [[ "$candidate" =~ ^[0-9]+$ ]] && healthy "$candidate"; then
    port="$candidate"
    break
  fi
  [ "$SECONDS" -lt "$deadline" ] || break
  sleep 0.2
done
if [ -z "$port" ]; then
  if [ -z "$candidate" ]; then
    skip "$unit wrote no port within ${wait_seconds}s"
  fi
  skip "the cache on 127.0.0.1:$candidate did not answer ($(tr -d '\n' <"$work/curl.err" 2>/dev/null; grep -ihE '^(HTTP/|grpc-status|grpc-message)' "$work/headers.txt" 2>/dev/null | tr '\n' ' '))"
fi

without_block >"$work/bazelrc"
if [ -s "$work/bazelrc" ] && [ -n "$(tail -c 1 "$work/bazelrc")" ]; then
  echo >>"$work/bazelrc"
fi
{
  echo "$begin"
  echo "common --remote_cache=grpc://127.0.0.1:$port"
  echo "common --experimental_remote_cache_eviction_retries=5"
  echo "$end"
} >>"$work/bazelrc"
$sudo_cmd install -m 0644 "$work/bazelrc" "$rc" || skip "cannot write $rc"

if [ "$write" = "true" ]; then
  log "Bazel remote cache configured at 127.0.0.1:$port; this job's cache is saved"
else
  log "Bazel remote cache configured at 127.0.0.1:$port; read only: this job's writes are not saved"
fi
exit 0
