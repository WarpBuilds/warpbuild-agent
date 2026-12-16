#!/bin/bash
set -uo pipefail

write="${WARPBUILD_BAZEL_CACHE_WRITE:-false}"
# The tools whose caches the job's labels asked for. A backend from before there was a second one names none.
tools="${WARPBUILD_BUILD_CACHE_TOOLS:-bazel}"
root="${WARPBUILD_BAZEL_CACHE_ROOT:-}"
sudo_cmd="${WARPBUILD_BAZEL_CACHE_SUDO-sudo}"
agentd="${WARPBUILD_BAZEL_CACHE_AGENTD:-/usr/local/bin/warpbuild-agentd}"
systemctl_cmd="${WARPBUILD_BAZEL_CACHE_SYSTEMCTL:-systemctl}"
wait_seconds="${WARPBUILD_BAZEL_CACHE_WAIT_SECONDS:-15}"
skip_reason="${WARPBUILD_BAZEL_CACHE_SKIP:-}"

unit=warpbuild-bazel-cache.service
unit_file="$root/run/systemd/system/$unit"
run_dir="$root/run/warpbuild-bazel-cache"
port_file="$run_dir/port"
rc="$root/etc/bazel.bazelrc"
begin="# BEGIN warpbuild bazel cache"
end="# END warpbuild bazel cache"
started=""
work=""

wants() {
  case ",$tools," in *",$1,"*) return 0 ;; esac
  return 1
}

# say <tool> <text> is a line of the job's log about one tool's cache.
say() {
  case "$1" in
  turbo) echo "[turbo-cache] Turborepo remote cache $2" ;;
  nx) echo "[nx-cache] Nx remote cache $2" ;;
  *) echo "[bazel-cache] Bazel remote cache $2" ;;
  esac
}

# env_lines <tool> <port> are the lines of the job's environment that point the tool at its cache.
env_lines() {
  case "$1" in
  turbo) printf 'TURBO_API=http://127.0.0.1:%s\nTURBO_TOKEN=warpbuild\nTURBO_TEAM=warpbuild\n' "$2" ;;
  nx) printf 'NX_SELF_HOSTED_REMOTE_CACHE_SERVER=http://127.0.0.1:%s\n' "$2" ;;
  esac
}

skip() {
  for tool in bazel turbo nx; do
    if wants "$tool"; then say "$tool" "not configured: $*"; fi
  done
  leave
}

# A block left from before points Bazel at a server that is not running, so leaving without a server takes it out.
leave() {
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

# An agentd whose cache serve takes no --tools serves Bazel's cache and no other.
serve=""
flags=""
for tool in bazel turbo nx; do
  wants "$tool" || continue
  if [ "$tool" = bazel ] || printf '%s\n' "$help" | grep -e '--tools' | grep -qw -e "$tool"; then
    serve="${serve:+$serve,}$tool"
  else
    say "$tool" "not configured: $agentd does not serve it"
  fi
done
[ -n "$serve" ] || leave
case "$help" in
*--tools*) flags=" --tools $serve" ;;
esac

# systemctl start returns once cache serve listens and has written its port files and the bazelrc block.
cat >"$work/unit" <<EOF
[Unit]
Description=WarpBuild build caches
Wants=network-online.target
After=network-online.target mnt-warpbuild\\x2dcache.mount

[Service]
Type=notify
Environment=WARPBUILD_BAZEL_CACHE_WRITE=$write
ExecStart=$agentd cache serve$flags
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
  echo "[build-cache] WARNING: could not stop fstrim, which would trim the cache disk slowly: $(printf '%s' "$out" | tr '\n' ' ')"
fi
started=1
$sudo_cmd "$systemctl_cmd" start "$unit" || skip "$unit did not become ready"

told=""
case ",$serve," in
*,bazel,*)
  say bazel "configured at 127.0.0.1:$(cat "$port_file") for Bazel 6.3 or later; $mode"
  told=1
  ;;
esac
# What a job-started hook adds to GITHUB_ENV replaces the workflow's and the job's env for the job's steps, so the
# label wins over a remote cache they name. A step's own env still wins over it.
for tool in turbo nx; do
  case ",$serve," in *",$tool,"*) ;; *) continue ;; esac
  port="$(cat "$run_dir/$tool-port" 2>/dev/null)"
  case "$port" in
  "" | *[!0-9]*) say "$tool" "not configured: cache serve named no port" ;;
  *)
    if [ -n "${GITHUB_ENV:-}" ] && env_lines "$tool" "$port" >>"$GITHUB_ENV"; then
      say "$tool" "configured at 127.0.0.1:$port; $mode"
      told=1
    else
      say "$tool" "not configured: the job's environment file cannot be written"
    fi
    ;;
  esac
done
# A server that no tool of the job was told of serves nobody.
[ -n "$told" ] || leave
exit 0
