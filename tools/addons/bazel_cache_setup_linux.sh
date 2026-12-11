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
port_file="$root/run/warpbuild-bazel-cache/port"
rc="$root/etc/bazel.bazelrc"
begin="# BEGIN warpbuild bazel cache"
end="# END warpbuild bazel cache"
started=""
work=""

log() { echo "[bazel-cache] $*"; }

# A block left from before points Bazel at a server that is not running, so a skip takes it out.
skip() {
  log "Bazel remote cache not configured: $*"
  if [ -n "$started" ]; then
    $sudo_cmd "$systemctl_cmd" stop "$unit" >/dev/null 2>&1
  fi
  if [ -n "$work" ] && [ -f "$rc" ] && grep -qxF "$begin" "$rc"; then
    sed "/^$begin\$/,/^$end\$/d" "$rc" >"$work/bazelrc.kept" && $sudo_cmd cp "$work/bazelrc.kept" "$rc"
  fi
  trap - EXIT
  [ -z "$work" ] || rm -rf "$work"
  exit 0
}

work="$(mktemp -d)" || skip "no temporary directory"
trap 'case $? in 0) rm -rf "$work" ;; *) skip "setup aborted (exit $?)" ;; esac' EXIT
[ -z "$skip_reason" ] || skip "$skip_reason"

mode="read only: this job's writes are not saved"
case "$write" in
true) mode="this job's cache is saved" ;;
*) write=false ;;
esac
[ -x "$agentd" ] || skip "$agentd not found"
# An agentd without the cache command would run as a second agent for "cache serve", so read its help first.
help="$("$agentd" cache serve --help 2>/dev/null)"
case "$help" in
*"cache serve"*) ;;
*) skip "$agentd has no cache command" ;;
esac

# systemctl start returns once cache serve listens and has written the port file and the bazelrc block.
cat >"$work/unit" <<EOF
[Unit]
Description=WarpBuild Bazel remote cache
Wants=network-online.target
After=network-online.target mnt-warpbuild\\x2dcache.mount

[Service]
Type=notify
Environment=WARPBUILD_BAZEL_CACHE_WRITE=$write
ExecStart=$agentd cache serve
ExecStop=$agentd cache finish
Restart=on-failure
TimeoutStartSec=$wait_seconds
TimeoutStopSec=30
EOF

$sudo_cmd mkdir -p "$(dirname "$unit_file")" || skip "cannot create the unit folder"
$sudo_cmd install -m 0644 "$work/unit" "$unit_file" || skip "cannot install $unit"
$sudo_cmd "$systemctl_cmd" daemon-reload || skip "systemctl daemon-reload failed"
# fstrim would trim the whole cache disk, and the save would store every block it trims.
if ! out="$($sudo_cmd "$systemctl_cmd" mask --runtime --now fstrim.timer fstrim.service 2>&1)"; then
  log "WARNING: could not stop fstrim, which would trim the cache disk slowly: $(printf '%s' "$out" | tr '\n' ' ')"
fi
started=1
$sudo_cmd "$systemctl_cmd" start "$unit" || skip "$unit did not become ready"

log "Bazel remote cache configured at 127.0.0.1:$(cat "$port_file") for Bazel 6.3 or later; $mode"
exit 0
