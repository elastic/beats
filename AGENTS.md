## Repository Overview

Elastic Beats is a Go monorepo containing lightweight data shippers for the Elastic Stack. The module path is `github.com/elastic/beats/v7`. Go version: see `.go-version`.

## Build System

The primary build tool is **Mage** (Go-based). Makefile wraps mage for some targets. Each beat has its own `magefile.go`; shared build logic lives in `dev-tools/mage/`.

### Per-Beat Commands (run from the beat's directory, e.g. `cd filebeat`)

```bash
mage build              # Build the beat binary
mage unitTest           # Run Go unit tests
mage integTest          # Run integration tests (requires Docker)
mage goIntegTest        # Go integration tests only
mage pythonIntegTest    # Python integration tests only
mage update             # Regenerate fields, configs, dashboards, includes
mage fields             # Regenerate fields.yml and fields.go
mage config             # Regenerate config files
mage check              # Run checks (lint, headers, go mod)
mage docker:composeUp   # Start integration test containers, wait until healthy
mage docker:composeDown # Stop integration test containers
mage crossBuild         # Cross-compile for all platforms
SNAPSHOT=true DEV=true PLATFORMS=$GOOS/$GOARCH PACKAGES=tar.gz mage package  # Build and package the beat
```

For `mage package`, set `PLATFORMS` to match the current OS/architecture. Check with `go env GOOS GOARCH` before running. Common values: `linux/amd64`, `linux/arm64`, `darwin/amd64`, `darwin/arm64`. `PACKAGES` sets the format: `tar.gz`, `zip`, `rpm`, `deb`, `docker` (comma-separated).

### Running Tests

**Do not run all unit or integration tests** (e.g. `mage unitTest` from root) unless explicitly requested. They take too long and require too many dependencies. Always run tests scoped to the package you're working on:

```bash
# Run a single test or package tests
cd filebeat  # or any beat directory
go test -v -race -run TestName ./path/to/package/...

# Stress test to find flaky tests (runs a test repeatedly with x/tools/cmd/stress)
# It runs FOREVER (stress -timeout is per-run, not total); bound it with an outer `timeout`.
timeout 5m script/stresstest.sh [--tags integration] [--race] ./path/to/package ^TestName$ -p 32 [-failfast]
```

### Integration Tests

Integration tests may need external dependencies that can be started with mage
or manually. The Go test binary is built automatically via `TestMain`.

```bash
# Run integration tests for a specific package
go test -v -race -run TestName -tags integration ./path/to/package/...
```

### Running a Beat

```bash
DEV=true mage build
./filebeat -e --strict.perms=false -c filebeat.yml -path.home=<temp_dir>
```

Always pass `--strict.perms=false` during development — it disables strict config
file permission checks. Set `-path.home` to a temporary directory to avoid
writing data/logs into the source tree.

### Pre-Push Check

Before pushing, run `mage check` from the beat directory — it's a required CI check and catches lint, header, and module issues early.

### Root-Level Commands

```bash
mage fmt                     # Format code + add license headers
make check                   # Full check suite (lint, headers, go mod, python)
```

### Linting

```bash
# Running golangci-lint for the whole codebase is slow, prefer running only on changed lines by default.
golangci-lint run --max-issues-per-linter 0 --max-same-issues 0 --new-from-merge-base upstream/main
```

## Architecture

### Beats

| Beat | Description |
|------|-------------|
| `filebeat` | Lightweight agent that ships log files and journals |
| `metricbeat` | Collects metrics from systems and services |
| `heartbeat` | Monitors availability of services and endpoints, detecting uptime/downtime |
| `auditbeat` | Gathers audit data from systems to track security events, user activities, and compliance requirements |
| `packetbeat` | Analyzes network traffic by capturing and inspecting packets for application and network visibility |
| `winlogbeat` | Collects Windows Event logs for centralized monitoring and troubleshooting of Windows systems |
| `x-pack/osquerybeat` | Manages and queries Osquery endpoints (Elastic license) |
| `x-pack/dockerlogbeat` | Ships Docker container logs as a Docker log driver plugin (Elastic license) |
| `x-pack/otel` | OTel Collector components that wrap beats as receivers, processors, and exporters for the Elastic Distribution of OpenTelemetry (Elastic license) |

Each beat follows the pattern: `cmd/` (CLI entry), `beater/` (implements `beat.Beater` interface from `libbeat/beat/beat.go`), `module/` or `input/` (data collection).

### libbeat (shared framework)

All beats build on `libbeat/`, which provides:
- `beat/` — `Beater` interface (Run/Stop), `Beat` struct, `Pipeline`/`Client` for event publishing
- `outputs/` — Output plugins (Elasticsearch, Logstash, Kafka, Redis, etc.)
- `processors/` — Event processing pipeline
- `publisher/` — Internal publishing pipeline
- `cmd/` — Shared CLI infrastructure and beat instance bootstrapping
- `autodiscover/` — Dynamic service discovery (Docker, Kubernetes)
- `management/` — Elastic Agent management integration
- `statestore/` — Persistent state

### x-pack

`x-pack/` contains Elastic-licensed extensions for each beat and x-pack-only beats. Each `x-pack/{beat}` extends the corresponding OSS beat with additional modules, inputs, or features.

### Licensing Boundary

OSS code (Apache 2.0) **cannot** import from `x-pack/` or `elastic-agent-client`. This is enforced by `depguard` in `.golangci.yml`. X-pack code can import OSS code freely.

## Code Rules

- Logging: accept `*logp.Logger` as a parameter. For tests prefer `logptest`
- Use `github.com/stretchr/testify` in tests — always add a message explaining the failure. Use `assert` by default, `require` only when you actually need to interrupt the test
- Use `uuid`
- Write unit tests for new functionality. Use table-driven tests when appropriate
- Document exported functions and types
- Keep comments concise, focused on "why" not "what"
- Update documentation when changing behavior

## Security

Before reviewing code for vulnerabilities or triaging a security report, read `THREAT_MODEL.md`. It defines which inputs are untrusted, which components matter most, and which classes of findings are out of scope.

## Documentation

For changes that affect published documentation or documentation generation, use the `docs-authoring` skill (`.agents/skills/docs-authoring/SKILL.md`).

## Code References

When referencing code, always use exact locations and names:
- Format: `filepath:line_number` or `filepath:start-end`
- Use specific element names (functions, methods, variables)
- Quote exact text from code and logs — zero paraphrasing

## Changelog

If the change is user-visible (not tests, CI, refactoring, or docs), add a changelog fragment: run `go run github.com/elastic/elastic-agent-changelog-tool@latest new` and edit the emitted fragment following the instructions in its comments. Otherwise, add the `skip-changelog` label to the PR.

## Commits and PRs

Rules for AI-assisted contributions: [AI.md](./AI.md). **Contributors outside Elastic must agree on the approach before writing code.** Do not open a pull request unless it references an issue labeled `help wanted` or `good first issue`, or one where a maintainer has agreed to the approach. A newly opened issue is not an invitation to submit a fix. If no such issue exists, stop and tell the user to discuss the change on an issue first. Pull requests without prior agreement may be closed without review.

When writing commit messages, explain WHAT changed and WHY — the rationale and motivation, not just a description of the diff. The commit title is used as the squash-merge message. Add a trailer line `Assisted-By: <tool name>` for each AI tool used.

When creating PRs, follow the template in `.github/PULL_REQUEST_TEMPLATE.md`, including the **Generative AI disclosure** section.
