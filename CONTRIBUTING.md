# Contributing to terrastrata

Thanks for your interest in improving terrastrata! This document covers the
development workflow and project conventions.

By participating, you agree to abide by our [Code of Conduct](CODE_OF_CONDUCT.md).
Found a security issue? Please follow the [Security Policy](SECURITY.md) and
report it privately rather than opening a public issue.

## Prerequisites

- Go **1.26+**
- Optional: `golangci-lint` v2, `govulncheck`, Docker (with buildx), Helm 3,
  `kubectl`

## Development workflow

```bash
make test     # unit tests with the race detector
make lint      # golangci-lint (config in .golangci.yml)
make vuln      # govulncheck
make build     # build ./bin/terrastrata
make run       # run locally against registry.terraform.io (cache in ./cache)
```

Run a local instance and exercise it:

```bash
make run
curl -s localhost:8080/health
curl -s localhost:8080/registry.terraform.io/hashicorp/null/index.json
```

## Project layout

```
cmd/terrastrata     Application entrypoint and server wiring
internal/config     Environment-driven configuration + validation
internal/cache      Two-layer cache (local FS + optional S3), verification, eviction
internal/pullthrough  Serving from cache, fetching what is missing; used by both protocols
internal/fetch      Upstream HTTP client: https only, bounded, retried, measured
internal/flight     Request coalescing that survives panics
internal/iox        Stream helpers: size caps, stall detection
internal/mirror     Network mirror protocol: paths, translation, archive verification
internal/modules    Module registry protocol (opt-in): discovery, repacking, signed URLs
internal/pathsafe   Validation of path components
internal/freshness  TTL envelope for cached documents
internal/prewarm    Startup cache seeding
internal/httpx      Middleware (request-id, logging, recovery, bearer auth)
internal/observ     Structured logging and Prometheus metrics
deploy/             Kubernetes manifests and Helm chart
docs/               Documentation site (Astro + Starlight), published to Pages
```

## Documentation

The site in `docs/` is the canonical documentation; the README is deliberately
short and points at it. Anything user-facing — a new environment variable, a
changed default, a new failure mode worth troubleshooting — belongs there in the
same pull request as the change.

```bash
cd docs
npm ci
npm run dev    # http://localhost:4321/terrastrata
npm run build  # what CI runs
```

Pull requests build the site without deploying, so a broken page fails review
rather than the site. Pushes to `main` that touch `docs/` deploy it.

## Conventions

- **Standard library first.** New third-party dependencies need a clear
  justification; we keep the dependency surface small for auditability.
- **Tests** accompany behavioral changes. Prefer `httptest` over network calls;
  table-driven tests where natural.
- **Security:** any path segment that becomes a cache key or upstream URL must go
  through the validators in `internal/pathsafe`. Anything fetched from upstream
  goes through `internal/fetch`.
- **Metrics:** a new series needs an entry in the metrics reference; a test
  compares the two, and checks the names used by the dashboard and the alerts.
- **Formatting:** `gofmt`/`goimports` clean; `make lint` must pass.
- **Commits:** imperative mood, conventional-commit prefixes (`feat:`, `fix:`,
  `docs:`, …) are appreciated but not mandatory.

## Pull requests

1. Fork and branch from `main`.
2. Ensure `make test lint vuln` all pass.
3. Describe the change and the motivation. Reference any related issue.
