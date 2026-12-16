#!/bin/bash

# this only used for script debug (uncomment if needed)
# echo "Script ID: 3"
echo "Running prehook for WarpBuild runner instance '$RUNNER_NAME'..."
echo -e "\nLogging environment variables..."

echo "GITHUB_RUN_ID=$GITHUB_RUN_ID"
echo "GITHUB_RUN_ATTEMPT=$GITHUB_RUN_ATTEMPT"
echo "GITHUB_JOB=$GITHUB_JOB"
echo "GITHUB_REPOSITORY=$GITHUB_REPOSITORY"
echo "GITHUB_BASE_REF=$GITHUB_BASE_REF"
echo "GITHUB_HEAD_REF=$GITHUB_HEAD_REF"
echo "GITHUB_REF=$GITHUB_REF"
echo "GITHUB_REF_TYPE=$GITHUB_REF_TYPE"
echo "GITHUB_REPOSITORY_ID=$GITHUB_REPOSITORY_ID"
echo "RUNNER_NAME=$RUNNER_NAME"
echo "RUNNER_OS=$RUNNER_OS"
echo "WARPBUILD_RUNNER_SET_ID=$WARPBUILD_RUNNER_SET_ID"

if [ -n "$WARPBUILD_SNAPSHOT_KEY" ]; then
    echo "WARPBUILD_SNAPSHOT_KEY=$WARPBUILD_SNAPSHOT_KEY"
fi

if [ -z "$WARPBUILD_RUNNER_VERIFICATION_TOKEN" ]; then
    echo "WARPBUILD_RUNNER_VERIFICATION_TOKEN is not set."
    exit 1
fi

if [ -z "$RUNNER_NAME" ]; then
    echo "RUNNER_NAME is not set."
    exit 1
fi

cat <<EOF > warpbuild_body.json
{
  "vcs_workflow_run_id": "$GITHUB_RUN_ID",
  "vcs_workflow_run_attempt": "$GITHUB_RUN_ATTEMPT",
  "repo_entity": "$GITHUB_REPOSITORY",
  "repo_base_ref": "$GITHUB_BASE_REF",
  "repo_head_ref": "$GITHUB_HEAD_REF",
  "repo_ref": "$GITHUB_REF",
  "repo_ref_type": "$GITHUB_REF_TYPE",
  "repository_id": "$GITHUB_REPOSITORY_ID",
  "build_cache_tools": ["bazel", "turbo", "nx"]
}
EOF


echo -e "\n Invoking WarpBuild pre_hook..."

max_parent_retries=10
retry_delay_seconds=2 # Define delay between parent retries (in seconds)

while [[ max_parent_retries -gt 0 ]]; do
  # Use wget with retries, retry interval, no certificate check, and exit on failure
  wget --tries=5 --waitretry=2 --retry-connrefused \
    --retry-on-host-error --retry-on-http-error=502 \
    --retry-on-http-error=504 --retry-on-http-error=401 \
    --content-on-error \
    --no-check-certificate --continue \
    --header="Content-Type: application/json" \
    --header="Authorization: Bearer $WARPBUILD_RUNNER_VERIFICATION_TOKEN" \
    -O warpbuild_response --post-file=warpbuild_body.json \
    "$WARPBUILD_HOST_URL/api/v1/runners_instance/$RUNNER_NAME/pre_hook" || exit_code=$? || true

  if [ -n "$exit_code" ]; then
      echo "Failed to send request to warpbuild. Logging response..."
      cat warpbuild_body.json
      cat warpbuild_response
      max_parent_retries=$(expr $max_parent_retries - 1)
      echo "Retries left: $max_parent_retries"
      unset exit_code
      rm warpbuild_response
      sleep $retry_delay_seconds
  else
      echo "Request completed successfully."
      break
  fi

done

if [[ max_parent_retries -eq 0 ]]; then
    echo "All retries exhausted. StartJob API call failed. Exiting..."
    exit 1
fi

rm warpbuild_body.json

# Execute addon setup scripts returned by the backend
TOOLS_DIR="$(cd "$(dirname "$0")/../.." && pwd)"

if [ -f warpbuild_response ]; then
  # What the backend has for the job's log, such as a label option this runner does not have.
  jq -r '.notices // [] | .[]' warpbuild_response 2>/dev/null || true

  script_count=$(jq -r '.setup_scripts | length // empty' warpbuild_response 2>/dev/null || echo "0")
  [ -z "$script_count" ] && script_count=0

  if [ "$script_count" -gt 0 ]; then
    echo -e "\nExecuting $script_count addon setup script(s)..."
    for i in $(seq 0 $((script_count - 1))); do
      script_name=$(jq -r ".setup_scripts[$i].name // \"addon-$i\"" warpbuild_response 2>/dev/null || echo "addon-$i")
      script_path=$(jq -r ".setup_scripts[$i].script_path // empty" warpbuild_response 2>/dev/null || true)

      echo -e "\n[addon:$script_name] Starting..."

      addon_script="${TOOLS_DIR}/${script_path}"
      if [ -z "$script_path" ] || [ ! -f "$addon_script" ]; then
        echo "[addon:$script_name] FAILED: script not found at $addon_script"
        exit 1
      fi

      # Run addon in subshell so env vars don't leak to parent
      chmod +x "$addon_script"
      (
        env_keys=$(jq -r ".setup_scripts[$i].env // {} | keys[]" warpbuild_response 2>/dev/null || true)
        for key in $env_keys; do
          val=$(jq -r ".setup_scripts[$i].env[\"$key\"]" warpbuild_response 2>/dev/null || true)
          export "$key=$val"
        done
        bash "$addon_script"
      )
      addon_exit=$?

      if [ $addon_exit -ne 0 ]; then
        echo "[addon:$script_name] FAILED with exit code $addon_exit"
        exit 1
      fi
      echo "[addon:$script_name] Completed successfully."
    done
  fi
fi

rm -f warpbuild_response

# BYOC substitute to ACTIONS_RUNNER_HOOK_JOB_STARTED
# See: https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/run-scripts
byoc_pre_hook="$WARPBUILD_ACTIONS_RUNNER_HOOK_JOB_STARTED"
if [ -n "$byoc_pre_hook" ]; then
    echo -e "\nWARPBUILD_ACTIONS_RUNNER_HOOK_JOB_STARTED is set to: $byoc_pre_hook"

    if [ "${byoc_pre_hook:0:1}" != "/" ]; then
        echo "User-defined pre-hook script path must be absolute: $byoc_pre_hook"
        exit 1
    fi

    if [ ! -f "$byoc_pre_hook" ]; then
        echo "User-defined pre-hook script not found at: $byoc_pre_hook"
        exit 1
    fi

    echo "Executing user-defined pre-hook"
    hook_ext="${byoc_pre_hook##*.}"
    if [ "$hook_ext" = "sh" ]; then
        if command -v bash >/dev/null 2>&1; then
            bash --noprofile --norc -e -o pipefail "$byoc_pre_hook"
        else
            sh -e "$byoc_pre_hook"
        fi
    elif [ "$hook_ext" = "ps1" ]; then
        if command -v pwsh >/dev/null 2>&1; then
            pwsh -command ". '$byoc_pre_hook'"
        else
            echo "Cannot run .ps1 pre-hook: pwsh is not installed."
            exit 1
        fi
    else
        echo "User-defined pre-hook script has an unsupported extension. Supported: .sh, .ps1"
        exit 1
    fi
    echo "User-defined pre-hook completed successfully."
fi

# Transparent cache: point the job's cache calls at the cache server on this VM.
# The agent writes the marker file next to this script only when it has patched the runner, so
# this does nothing on a stock runner. It runs in a subshell and can never fail the job.
transparent_cache_setup() {
    local marker
    marker="$(dirname "$0")/.warpbuild-transparent-cache"
    [ -f "$marker" ] || return 0

    local port address runner_dir github_url worker_log
    port=$(sed -n 's/^port=//p' "$marker")
    address=$(sed -n 's/^address=//p' "$marker")
    runner_dir=$(sed -n 's/^runner_dir=//p' "$marker")

    # GitHub's real address is in the runner's newest Worker log. Match the whole line, because the
    # same text can appear inside the workflow's own script. Try for up to 2 seconds.
    for _ in 1 2 3 4; do
        worker_log=$(ls -t "$runner_dir"/_diag/Worker_*.log 2>/dev/null | head -1)
        github_url=$(sed -nE 's/^[[:space:]]*"ResultsServiceUrl": "(https?:\/\/[^"]*)",?[[:space:]]*$/\1/p' "$worker_log" 2>/dev/null | head -1)
        [ -n "$github_url" ] && break
        sleep 0.5
    done
    # A secret of the job that is a piece of the address is masked in the log, as "***".
    case "$github_url" in *\**) github_url="" ;; esac
    [ -n "$github_url" ] || github_url=$(sed -n 's/^github_results_url=//p' "$marker")
    if [ -z "$github_url" ]; then
        echo "::warning::WarpBuild cache: could not find GitHub's results address. Cache and artifact steps may fail."
        return 0
    fi

    # GitHub's own address, for a build engine on another machine. It cannot reach the cache server
    # on this VM, so WarpBuild's Docker actions hand it this address.
    echo "WARPBUILD_GITHUB_RESULTS_URL=$github_url" >> "$GITHUB_ENV"

    # ACTIONS_CACHE_URL is the address of GitHub's old cache service, which is gone. The setup-*
    # actions still skip caching when it is not set, so it gets the same address.
    # A VM that has just booted can be slow to make its first connection, so a failed check gets
    # one more try.
    local url
    if curl -fsS --noproxy '*' -m 5 -X POST --data "$github_url" "http://127.0.0.1:$port/_warpbuild/ready" >/dev/null 2>&1 \
        || curl -fsS --noproxy '*' -m 5 -X POST --data "$github_url" "http://127.0.0.1:$port/_warpbuild/ready" >/dev/null 2>&1; then
        url="http://$address:$port/"
        echo "WarpBuild cache is on for this job."
        # A job that sets HTTP_PROXY would send cache and artifact calls for this VM to its proxy.
        echo "NO_PROXY=${NO_PROXY:+$NO_PROXY,}$address" >> "$GITHUB_ENV"
        echo "no_proxy=${no_proxy:+$no_proxy,}$address" >> "$GITHUB_ENV"
        # The depot CLI (v2.76.3 on) gives these back to the job as ACTIONS_RESULTS_URL and
        # ACTIONS_CACHE_URL before it hands them to Depot's builders, which cannot reach this VM.
        echo "UPSTREAM_ACTIONS_RESULTS_URL=$github_url" >> "$GITHUB_ENV"
        echo "UPSTREAM_ACTIONS_CACHE_URL=$github_url" >> "$GITHUB_ENV"
    else
        url="$github_url"
        echo "::warning::WarpBuild cache is not available for this job. Using GitHub's cache."
    fi
    echo "ACTIONS_RESULTS_URL=$url" >> "$GITHUB_ENV"
    echo "ACTIONS_CACHE_URL=$url" >> "$GITHUB_ENV"
}
( transparent_cache_setup ) || true

echo -e "\nPrehook for WarpBuild runner instance '$RUNNER_NAME' completed successfully."
