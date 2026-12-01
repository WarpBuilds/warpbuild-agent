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
( transparent_cache_report ) || true
