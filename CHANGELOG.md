# Changelog

All notable changes to this project are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

A review of the whole code base for security, reliability and observability.

### Upgrade notes

- An `AUTH_TOKEN` with whitespace around it, typically the trailing newline of a
  file, now fails at startup. It could never match a request before, so every
  client was getting a 401.
- `terrastrata_http_requests_total` can carry the codes `499` and `aborted`, and
  the outcome labels of `terrastrata_versions_index_total` and
  `terrastrata_module_downloads_total` gained `not_found` and `canceled`. Both used
  to be counted as `error`.
- Successful requests to `/health` and `/metrics` are logged at `debug`.
- Helm chart: `terminationGracePeriodSeconds` is now 55 or 60 seconds (an idle pod
  still exits at once), the service account token is no longer mounted, and
  replicas sharing a `ReadWriteMany` volume update one after the other instead of
  all at once.
- Shutdown may take up to 25 seconds instead of 15 (`SHUTDOWN_TIMEOUT`), and exits
  with status 1 if work had to be abandoned.

### Security

- **Objects from S3 are verified before they become visible.** An archive was
  first copied into the local cache and checked there, so a concurrent request
  could be served a tampered one, and with a full or read-only volume the check
  did not happen at all.
- **Archives indexes from S3 are checked too.** Whoever could write to the bucket
  could point Terraform at a download server of their own, with hashes to match.
- **https upstreams are no longer followed to http.** Only the first URL was
  checked, not where it redirected to. For module archives, which have no
  checksums, that left nothing to detect a manipulated download.
- **Module archives: symlink chains can no longer escape.** Each link of a chain
  looked harmless by itself; together they led out of the module directory. Hard
  links to a symlink, device nodes and FIFOs are refused, setuid bits dropped.
- **Module archives: the unpacked size is capped** at 1 GiB and 100,000 entries. A
  small archive could expand without limit.
- Hostname, namespace and type are matched regardless of case, as Terraform does.
  Every spelling used to get its own cache entries and metric series, which let a
  client multiply both.
- Credentials in `UPSTREAM_BASE` and signed download URLs no longer appear in logs
  or errors. The credentials go to the configured registry only, not to a subdomain
  or another port it redirects to.
- Inbound `X-Request-Id` values, header sizes, logged request paths and metadata
  documents are bounded.

### Fixed

- **A panic while fetching no longer ends the process.** It was raised outside the
  request that caused it, where the recovery middleware could not catch it.
- **A stalled download no longer blocks a provider for good.** Later requests for
  the same file waited for the first one, which had no time limit once the
  response had started.
- **An outage no longer adds a minute to every request.** A cached version list is
  served after 5 seconds without an answer, and right away for 30 seconds after a
  failure, while it is refreshed in the background.
- **Pending S3 uploads are finished on shutdown** instead of dropped, no more than
  four run at a time, and S3 requests time out. A file evicted while its upload is
  waiting is still uploaded.
- An empty reply from the registry (a `200` without any versions) no longer
  replaces the last good version list. Package metadata without a filename no longer
  removes a platform from a version for good.
- A cached file that cannot be read to its end breaks off the response. It used to
  look complete to the client.
- Requests for the same file that is missing locally share one download from S3.
- Module archives are checked against their gzip checksum, so a damaged download
  is not cached.
- A module whose source URL has expired is resolved again instead of failing until
  someone clears the cache.
- A private module registry that fails to answer service discovery leads to a 502
  and a retry after 15 seconds, no longer to a 404 for modules that exist. One that
  refuses discovery is taken to use the default path.
- Modules that cannot be cached are reported as `X-Cache: BYPASS`, as documented.
- Eviction works on volumes with a directory it may not read (`lost+found`), starts
  as soon as the budget is crossed rather than up to 5 minutes later, and temp
  files left by a crash are cleaned up.
- A cached version list with a timestamp in the future is no longer fresh forever.
- `CACHE_MAX_BYTES` rejects values such as `NaN` and `Inf`.
- Pre-warming warns about a requested platform that a version is not published for.
- Helm chart: the install notes no longer suggest an `http://` mirror URL, which
  Terraform refuses; `config.listenAddr` with another port works; a
  `ReadWriteOncePod` volume is treated like `ReadWriteOnce`.
- Grafana dashboard: the cache hit ratio was far too low below one lookup per
  second, and two series of the memory panel shared one ID.

### Added

- **Metrics for upstream requests** (by registry, operation and outcome, with
  latency and bytes), **for each cache layer** (operations, latency, pending
  uploads, budget), for archives served unverified, module version lists, requests
  in flight, bytes served, and the running build. All are in the
  [metrics reference](https://pascalinthecloud.github.io/terrastrata/reference/metrics/)
  and on the dashboard.
- **`request_id` on every log line a request causes**, including those about its
  upstream fetch and S3 upload. The access log gained route, cache status, user
  agent and `X-Forwarded-For`.
- `SHUTDOWN_DELAY` and `SHUTDOWN_TIMEOUT`.
- Helm chart: alerting rules (`prometheusRule`), a NetworkPolicy
  (`networkPolicy`), `shutdown`, and `persistence.emptyDirSizeLimit`.

### Changed

- The provider mirror and the module registry share one implementation of fetching,
  coalescing, caching and serving (`internal/fetch`, `internal/flight`,
  `internal/iox`, `internal/pullthrough`). Each had its own copy, with the same
  defects in both.
- Quick upstream failures (refused connections, 5xx, 429) are retried twice.

## [0.6.0] - 2026-12-20

### Added

- **Helm chart: `priorityClassName`.** Sets an existing PriorityClass on the pods,
  so the mirror can keep its place, or give way, when a cluster runs short of
  capacity. Empty by default, which renders the same manifests as before.

## [0.5.4] - 2026-11-24

### Security

- **The image is rebuilt with Go 1.27.4.** The 0.5.3 image was built with Go
  1.27.1, whose standard library has known vulnerabilities (CVE-2026-111943 in
  `crypto/x509`, GO-2026-6859 in `net/http`) that the scheduled image scan flags.
  Go module dependencies are updated to their latest patch releases as well.

### Fixed

- **The module registry upstream now does service discovery** instead of assuming
  `/v1/modules/`. It reads `/.well-known/terraform.json` and uses the advertised
  `modules.v1` path, as Terraform's own client does, so a private registry that
  serves modules from somewhere else — Artifactory's
  `/artifactory/api/terraform/<repo>/v1/modules/`, for instance — works without
  extra configuration instead of 404ing on every request with nothing explaining
  why. Registries with no discovery document keep working on the old assumption,
  and both outcomes are logged with the resolved path. Discovery happens once per
  process (retried at most every five minutes while it fails), and a document
  advertising a plain-http address is refused against an https upstream.

### Added

- The bundled Grafana dashboard shows durable-layer integrity: a stat in the
  top row (green at zero, red above it) and a bar series of rejections over
  time. The metric was documented as alert-worthy but appeared on none of the
  dashboard's sixteen panels, which made the advice hollow. `deploy/local/`'s
  README gains the procedure for making one fail on purpose, so the panel can be
  seen working rather than trusted.

## [0.5.3] - 2026-09-03

### Security

- **Provider archives read back from the S3 layer are re-verified before being
  served.** That layer is shared between replicas, outlives all of them, and is
  writable by anything holding the bucket credentials — the one cache input
  terrastrata did not produce and check itself. An archive arriving from it is now
  re-hashed and compared against the registry's published digest, fetched over the
  network so it is beyond the reach of bucket credentials, which catches even an
  attacker who rewrote the archive and the cached archives index together. When
  the registry is unreachable the `zh:` digest in our own cached index is used
  instead: weaker, but it still catches single-object tampering and corruption, and
  it keeps the mirror working through an outage. An object neither source can
  vouch for is served rather than refused.

  A rejection is reported as a **cache miss** rather than an error, so the archive
  is refetched from upstream and both layers are repaired — the client receives
  correct bytes and never sees a failure. `terrastrata_cache_integrity_failures_total`
  counts rejections and should be flat at zero. The check runs only on the first
  read of an object from the durable layer, so it costs one hash per object per
  replica, not one per request.

### Added

- A logo (`docs/public/logo.svg`, three strata for the cache layers a request
  falls through), used as the docs site favicon and — as Helm chart 0.5.3 — as the
  chart's Artifact Hub `icon`, which previously rendered as a placeholder. The
  chart's `home` now points at the documentation site.

### Documentation

- The supply-chain page explains that CycloneDX licences are *detected* and
  therefore live under `components[].evidence.licenses`, not
  `components[].licenses`. Reading the latter makes the BOM look licence-free when
  every component is in fact covered.

## [0.5.2] - 2026-09-03

### Added

- **A documentation site** (Astro + Starlight) at
  <https://pascalinthecloud.github.io/terrastrata/>, built and deployed from
  `docs/` by GitHub Actions. It is now the canonical documentation: getting
  started, a full configuration and Helm values reference, guides for multiple
  registries, modules, HA, observability and supply chain, a metrics reference,
  a troubleshooting page, and worked examples for Azure DevOps, GitHub Actions,
  MinIO-backed local development and pre-warming. The README is trimmed to an
  overview, a quick start, and links — it had grown to 494 lines, which is past
  the point where one file serves a reader well, and duplicating that content in
  two places would only let it drift.
- Helm chart (0.5.2): the Artifact Hub `documentation` link points at the site
  instead of a README anchor.

- **Bills of material on every release.** Each GitHub Release now carries the
  per-platform SPDX SBOM buildkit produces for the image (Go modules plus the
  distroless base) and a CycloneDX 1.6 BOM of the binary's own dependency graph.
  The SPDX documents already existed as registry attestations; releases now ship
  them as files anyone can download. CI additionally uploads the CycloneDX SBOM
  as a build artifact on every run, so dependency changes are visible per commit.
- **Dependency scanning beyond `govulncheck`.** `osv-scanner` now runs against
  `go.mod` (reporting affected dependency *versions* whether or not our code
  reaches them, which is the view an SBOM consumer takes), and
  `actions/dependency-review-action` gates pull requests on newly introduced
  high-severity advisories and copyleft licences. `govulncheck` stays as the
  call-graph-aware, low-noise check, and Trivy still scans the built image.
- The E2E job now covers the module path **with `AUTH_TOKEN` set**: a second
  terrastrata instance runs with auth on, and a real `terraform init` resolves a
  module through it using a `credentials` block. That init only succeeds if the
  signed archive URL is accepted without an `Authorization` header — Terraform
  sends credentials to the registry endpoints but never to the
  `X-Terraform-Get` fetch — so the whole chain is exercised by a real client
  rather than approximated. The same step asserts a `401` on an unauthenticated
  registry endpoint and a `403` on an unsigned or tampered archive request.

### Security

- **Module archive URLs are now signed when `AUTH_TOKEN` is set.** The archive
  endpoint has to sit outside the bearer middleware — Terraform attaches registry
  credentials only to registry requests, never to the `X-Terraform-Get` fetch
  that follows — which left it as the one route `AUTH_TOKEN` did not cover: any
  caller who could reach the port could pull cached module archives and drive
  upstream fetches. The (authenticated) download endpoint now mints an archive
  URL carrying a 15-minute HMAC over the module coordinates, keyed on
  `AUTH_TOKEN`, and the archive endpoint answers `403` to anything else —
  checking the signature before it reads the cache or calls upstream. With no
  token configured nothing changes: URLs are unsigned and the endpoint is open.
- **The GitHub-tarball repack now validates link targets.** It checked every
  entry *name* for traversal but passed `symlink`/`hardlink` *targets* through
  untouched, so a module could ship `main.tf -> ../../../../etc/passwd` and
  terrastrata would re-serve it as an archive it had examined — with no checksum
  anywhere on the module path to catch it. Targets escaping the tree, and
  absolute targets, now fail the repack; in-tree links are kept, with a hard
  link's target stripped of the wrapper directory like every other path (it
  previously pointed at a path the repacked archive no longer contained).

## [0.5.1] - 2026-09-03

### Added

- CI runs the real **OpenTofu** CLI against the mirror alongside Terraform, and
  asserts the two registries serve genuinely different bytes for the same
  provider coordinate — the property that makes a shared cache safe.
- Helm chart (0.5.1): Artifact Hub annotations (links, license, images,
  maintainers), so the published chart lists properly on artifacthub.io.

### Changed

- Documentation now states OpenTofu support explicitly. terrastrata always spoke
  the protocol OpenTofu uses, and multi-upstream made mirroring both registries
  from one instance practical, but nothing said so. Verified end to end with
  `tofu init` (OpenTofu 1.12.5), which installs and checksum-verifies a provider
  served from the cache.

## [0.5.0] - 2026-08-04

### Added

- **Multi-upstream mirroring**: one terrastrata can now mirror several registries
  — Terraform, OpenTofu, a private registry — each under its own `{hostname}`
  path segment, sharing a single cache, PVC, and S3 bucket. `UPSTREAM_BASE`
  accepts a comma-separated list where each entry is a URL (the served hostname
  is the URL's host) or `hostname=url` when the two differ:

  ```
  UPSTREAM_BASE=https://registry.terraform.io,https://registry.opentofu.org
  ```

  Cache keys were already namespaced by hostname, so registries publishing the
  same `namespace/type` cannot alias each other. A hostname that is not
  configured still returns 404 rather than being proxied.
- Helm chart (0.5.0): `config.upstreams`, a list of `{hostname?, url}` that
  replaces `config.upstreamBase` when set.

### Changed

- `terrastrata_versions_index_total` gains an `upstream` label, so a stale-serving
  outage can be attributed to a specific registry. Queries that already aggregate
  (`sum by (outcome)`, as the bundled Grafana dashboard does) are unaffected;
  queries selecting raw series will see the extra label.
- `MIRROR_HOSTNAME` now overrides the hostname of the **first** `UPSTREAM_BASE`
  entry. With a single upstream — the only case that existed before — this is
  exactly its previous meaning.

## [0.4.0] - 2026-08-04

### Added

- Optional Terraform **module registry** support (`MODULES_ENABLED=true`, off by
  default), serving `/.well-known/terraform.json` and `/v1/modules/`. Module
  version lists, resolved locations, and archives are cached in the same
  two-layer cache as provider zips, with the same TTL revalidation,
  serve-stale-on-outage, and request coalescing.

  Unlike providers this is a *registry*, not a mirror — Terraform has no module
  mirror protocol — so each module's `source` must be rewritten to point at
  terrastrata (`source = "tf-mirror.internal/<ns>/<name>/<system>"`).

  Two behaviors worth knowing: the public registry hands out `git::` sources for
  every module (not the https tarball its protocol docs show), which terrastrata
  maps onto GitHub's codeload tarball so no git client is needed; and module
  archives are cached **unverified**, because the protocol publishes no
  checksums. Sources that cannot be fetched (non-GitHub `git::`, `ssh://`,
  `s3::`) are passed through with `X-Cache: BYPASS` instead of failing.
- `terrastrata_module_downloads_total{outcome}` metric (`cached`/`bypass`/`error`).
  A rising `bypass` rate means modules are resolving but not being cached.
- Helm chart (0.4.0): `modules.enabled` and `modules.upstreamBase`.

### Changed

- Path-component validation moved to `internal/pathsafe` and the versions-index
  freshness envelope to `internal/freshness`, both now shared by the provider and
  module paths. No behavior change.

## [0.3.1] - 2026-08-03

### Added

- Helm chart (0.3.1): optional `ServiceMonitor` (`serviceMonitor.enabled=true`)
  for Prometheus-operator and VictoriaMetrics-operator stacks, which ignore the
  `prometheus.io/*` pod annotations. Set `serviceMonitor.labels` if your
  Prometheus selects monitors by label.
- End-to-end CI test: the real Terraform CLI runs `terraform init` through the
  mirror (behind a TLS proxy) and the second install must be served entirely
  from cache.
- The Helm chart is published to GHCR as a cosign-signed OCI artifact on each
  release: `helm install tf-mirror oci://ghcr.io/pascalinthecloud/charts/terrastrata`.

### Fixed

- Docs: the agent `.terraformrc` examples showed a plain-http mirror URL;
  Terraform requires `https` for `network_mirror`, so agents must go through
  the TLS-terminating Ingress/Gateway.

## [0.3.0] - 2026-07-24

### Fixed

- Layered cache: an S3 hit is served even when warming it into the local layer
  fails (degraded disk); previously the request errored and fell back upstream.
- Zip checksum verification accepts uppercase hex digests and rejects malformed
  (non-SHA-256) digests before downloading.
- Panicking requests now appear in metrics and the access log with status 500;
  previously they were only visible to the client.

### Changed

- **Breaking:** requests whose `{hostname}` path segment does not match the
  mirror's hostname now return 404 instead of being proxied to the configured
  upstream. The hostname defaults to the host of `UPSTREAM_BASE`; set
  `MIRROR_HOSTNAME` when clients address the mirror's providers by a different
  name. Objects previously cached under mismatched hostnames become unreachable
  (harmless — eviction ages them out, or delete them manually).
- Provider download URLs published by the registry must be `https` unless
  `UPSTREAM_BASE` itself is `http` (local/dev setups).
- `terrastrata_versions_index_total` gained the outcome label value
  `"coalesced"`: requests that waited on a concurrent revalidation no longer
  count as `"revalidated"`, so that series now tracks real upstream fetches.
  Update dashboards that sum specific outcome values.
- Helm chart: `config.cacheMaxBytes` now defaults to `18GB` (matching the
  default 20Gi PVC) so a default install cannot fill its volume; set it to `""`
  for the previous unbounded behavior.
- CI: all GitHub Actions pinned by commit SHA, chart/manifest validation job
  (helm lint + kubeconform), and a weekly Trivy re-scan of the published image.

### Added

- AWS default credential chain for S3: leave `S3_ACCESS_KEY`/`S3_SECRET_KEY`
  empty to use IRSA, instance profiles, or environment credentials. The Helm
  chart skips the credentials Secret accordingly and supports
  `serviceAccount.annotations` for IRSA role binding.
- `Content-Length` on cache-served responses.

## [0.2.0] - 2026-06-11

### Added

- Request coalescing (singleflight): concurrent cold requests for the same
  coordinate collapse into a single upstream fetch, preventing a thundering herd.
- Size-bounded LRU eviction for the local cache via `CACHE_MAX_BYTES`
  (e.g. `18GB`); empty/`0` disables it.
- Prometheus metrics for versions-index freshness outcomes and pre-warm results.
- Multi-replica high availability in the Helm chart: S3-backed mode with an
  optional `PodDisruptionBudget`, default pod anti-affinity, a
  `topologySpreadConstraints` passthrough, and a render-time guard against the
  unsafe `ReadWriteOnce` + multi-replica combination.

### Changed

- Bumped all pinned GitHub Actions to their Node 24 runtime majors.
- Cache read path skips the mtime touch when eviction is disabled; the evictor
  uses a cheaper two-pass sweep.
- Helm chart version `0.1.0` → `0.2.0`.

## [0.1.0] - 2026-06-10

Initial release.

### Added

- Terraform provider network mirror protocol: versions index and archives index
  endpoints, with translation to the upstream registry protocol on cache miss.
- Two-layer pull-through cache: atomic local filesystem store and an optional
  S3-compatible durable layer (`Layered` composition with async S3 writes and
  local warm-on-S3-hit).
- SHA-256 verification of provider archives against the registry-published
  checksum before caching or serving.
- Versions-index TTL revalidation (`INDEX_TTL`) with serve-last-known-good on
  upstream failure (`X-Cache: STALE`).
- Optional startup pre-warming (`PREWARM_PROVIDERS` / `PREWARM_PLATFORMS`) via
  in-process request replay.
- Prometheus `/metrics` (cache hit/miss and HTTP request counts/latency),
  `/health` endpoint, structured JSON access logs, and per-request `X-Request-Id`.
- Optional constant-time bearer-token auth (`AUTH_TOKEN`) on mirror endpoints.
- Hardened HTTP server (read/write/idle timeouts), strict path validation
  (traversal-proof), and graceful shutdown.
- Distroless non-root container image; Kubernetes manifests and a Helm chart.
- CI (test, lint, govulncheck, Trivy scan) and a release pipeline publishing a
  signed (cosign keyless), multi-arch image with SBOM and provenance to GHCR.

[Unreleased]: https://github.com/pascalinthecloud/terrastrata/compare/v0.6.0...HEAD
[0.6.0]: https://github.com/pascalinthecloud/terrastrata/compare/v0.5.4...v0.6.0
[0.5.4]: https://github.com/pascalinthecloud/terrastrata/compare/v0.5.3...v0.5.4
[0.5.3]: https://github.com/pascalinthecloud/terrastrata/compare/v0.5.2...v0.5.3
[0.5.2]: https://github.com/pascalinthecloud/terrastrata/compare/v0.5.1...v0.5.2
[0.5.1]: https://github.com/pascalinthecloud/terrastrata/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/pascalinthecloud/terrastrata/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/pascalinthecloud/terrastrata/compare/v0.3.1...v0.4.0
[0.3.1]: https://github.com/pascalinthecloud/terrastrata/compare/v0.3.0...v0.3.1
[0.3.0]: https://github.com/pascalinthecloud/terrastrata/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/pascalinthecloud/terrastrata/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/pascalinthecloud/terrastrata/releases/tag/v0.1.0
