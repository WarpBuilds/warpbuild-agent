# warpbuild-agent

Application for runner lifecycle management

## Buildkite jobs

The manager advertises `job-token-v1` when it can run `buildkite-agent` and authenticate to WarpBuild.
Deploy a backend that sends `job_token_required: true`, a job ID and a launch attempt.
The manager rejects allocations that carry a cluster token.

When the VM is ready, the manager calls `pre_hook` for a short-lived job acquisition token.
It passes the token to `buildkite-agent` through its environment and starts only the assigned job.
If the job is unavailable, WarpBuild checks its state before it retries.

## Generating the API client from the OpenAPI specification in backend-core

Use Redocly to generate the API client.

```bash
./scripts/generate-from-openapi-redocly.sh pkg/warpbuild --go 1.0.0
```

The filters in redocly.yaml are used to generate the API client.
