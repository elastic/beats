# bump-otel

Opens one pull request per active branch that updates the OpenTelemetry Collector dependencies to the latest upstream release.

## At a glance

| | |
| --- | --- |
| Platform | GitHub Actions |
| Source | [`.github/workflows/bump-otel.yml`](../bump-otel.yml) |
| Trigger | `workflow_dispatch`, `schedule` (daily) |

## Purpose

Keeps the Collector core and contrib modules on every active branch in step with upstream releases. Each branch is bumped by its own run instead of backporting a bump of `main`, because backports of these updates conflict on `go.mod`, `go.sum` and `NOTICE.txt`.

The update is done by [`dev-tools/cmd/bump_otel`](../../../dev-tools/cmd/bump_otel), which:

- reads the target release's `otelcol-contrib` manifest from `open-telemetry/opentelemetry-collector-releases`. The manifest gives the exact version of each component, including components that graduated to v1.x;
- updates the core and contrib modules in `go.mod`, the versions in `x-pack/otel/distributions/beats-otel-collector/manifest.yaml` and `OCB_VERSION` in `x-pack/otel/Makefile`. It checks versions not listed in the manifest against the Go module proxy, never moves a version backwards and skips modules with a `replace` directive.

The workflow then runs `make notice`, which also runs `go mod tidy`.

## When it runs

- `schedule`: daily at 06:00 UTC, so a new release is picked up within a day.
- `workflow_dispatch`: optionally with a `release` input (for example `v0.167.0`) to target a specific release instead of the latest one.

## Execution flow

```mermaid
flowchart TD
  j1["filter"]
  j2["bump (one job per active branch)"]
  j1 --> j2
```

| Job | Runs when / runner | Depends on | Configured work |
| --- | --- | --- | --- |
| filter | runner `ubuntu-slim` | None declared | Lists the active branches with `elastic/oblt-actions/elastic/active-branches@v1`. |
| bump | runner `ubuntu-latest`, one job per active branch | `filter` | Skips the branch if its open pull request has commits by anyone other than `github-actions[bot]`. Otherwise builds `bump_otel` from the workflow's ref, runs it on a checkout of the branch, runs `make notice`, mints an ephemeral token with `elastic/oblt-actions/github/create-token@v1`, and creates or updates the pull request with `peter-evans/create-pull-request`. Sends a Slack message on failure. |

## Inputs, outputs, and access

| Item | Details |
| --- | --- |
| Inputs | `release` (optional, `workflow_dispatch` only). |
| Outputs | A pull request per branch from `bump-otel-<branch>`, titled `[<branch>][Automation] Update OTel Collector to <core stable>/<core beta>` and labeled `automation`, `dependencies`, `skip-changelog`, `backport-skip` and `Team:Elastic-Agent-Data-Plane`. |
| Permissions | workflow: `{"contents": "read"}`; filter: `{"contents": "read"}`; bump: `{"contents": "read", "pull-requests": "read", "id-token": "write"}`. Writes go through the ephemeral token, which has `contents: write` and `pull_requests: write`. |
| Secrets | `GITHUB_TOKEN`, `SLACK_BOT_TOKEN`, and an ephemeral GitHub App token from Vault, granted by the `token-policy-cb50e9d6f92a` TokenPolicy ([`token-policy-beats-bump-otel.yaml`](https://github.com/elastic/catalog-info/tree/main/resources/github-token-policies/token-policy-beats-bump-otel.yaml) in `elastic/catalog-info`) |

## Operational notes

- Pull requests are opened with the ephemeral GitHub App token, not `GITHUB_TOKEN`, so that `pull_request` workflows such as `golangci-lint` run on them. The token policy is bound to this workflow's file name: renaming the workflow requires updating the policy.
- Until it is merged, a pull request is force-pushed on every run, so it moves to newer releases as they come out.
- To fix a pull request, for example after an upstream breaking change, push a commit to its branch. The workflow then stops updating that pull request. If a newer release comes out before it is merged, close the pull request so the next run opens a new one.
- The bump can also be run locally from the repository root:

  ```sh
  go run ./dev-tools/cmd/bump_otel [-release v0.167.0]
  make notice
  ```

## Sources

- Workflow: [`.github/workflows/bump-otel.yml`](../bump-otel.yml)
- Bump tool: [`dev-tools/cmd/bump_otel`](../../../dev-tools/cmd/bump_otel)
