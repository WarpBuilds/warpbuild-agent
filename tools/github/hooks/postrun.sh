#!/bin/bash
# The runner runs this at the end of every job that had WarpBuild cache on. It never fails the job.

# The cache server notes each Docker cache save it gave up in the drops file next to this script,
# one reason per line. The build went on, so the job log is the only place that tells.
transparent_cache_report() {
    local drops count reasons
    drops="$(dirname "$0")/.warpbuild-transparent-cache-drops"
    [ -s "$drops" ] || return 0
    count=$(wc -l < "$drops" | tr -d ' ')
    reasons=$(sort "$drops" | uniq -c | sed -E 's/^ *([0-9]+) (.*)$/\2 (\1)/' | paste -sd ';' - | sed 's/;/; /g')
    echo "::warning::WarpBuild cache: $count Docker cache save(s) in this job were not saved: $reasons. The build was not affected. The next build may be slower."
}
# Saves can be answered before they are in storage, and go there while the job runs. Wait for them
# here, inside the job, so the VM is not torn down before they are stored. The cache server waits
# at most 2 minutes, and answers "pending=N failed=N". A server that stopped is started again by
# the agent within seconds, and then tells which saves it lost, so it is asked a few times.
transparent_cache_wait() {
    local port answer pending failed try asked
    port=$(sed -n 's/^port=//p' "$(dirname "$0")/.warpbuild-transparent-cache" 2>/dev/null)
    [ -n "$port" ] || return 0
    command -v curl >/dev/null 2>&1 || return 0
    for try in 1 2 3 4 5; do
        answer=$(curl -s --noproxy '*' -m 130 -X POST "http://127.0.0.1:$port/_warpbuild/wait-saves") && asked=1 && break
        [ "$try" = 5 ] || sleep 3
    done
    if [ -z "$asked" ]; then
        echo "::warning::WarpBuild cache: could not check that this job's cache saves were uploaded. Some may not be saved."
        return 0
    fi
    pending=$(echo "$answer" | sed -n 's/.*pending=\([0-9]*\).*/\1/p')
    failed=$(echo "$answer" | sed -n 's/.*failed=\([0-9]*\).*/\1/p')
    if [ "${failed:-0}" -gt 0 ]; then
        echo "::warning::WarpBuild cache: $failed cache save(s) in this job could not be uploaded and were not saved. The job was not affected. The next run may be slower."
    fi
    if [ "${pending:-0}" -gt 0 ]; then
        echo "::warning::WarpBuild cache: $pending cache save(s) were still uploading after 2 minutes and may not be saved."
    fi
}
( transparent_cache_wait ) || true
( transparent_cache_report ) || true
