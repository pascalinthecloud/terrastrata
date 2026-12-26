# Security Policy

## Reporting a vulnerability

Please report security issues **privately** via GitHub Security Advisories
("Report a vulnerability" on the repository's Security tab), or by email to the
maintainer. Do not open a public issue for undisclosed vulnerabilities.

We aim to acknowledge reports within a few business days and to provide a fix or
mitigation timeline after triage.

## Supported versions

terrastrata is pre-1.0. Security fixes are applied to the latest released minor
version.

## Security model

terrastrata is designed to run on an **internal network**, in front of the public
Terraform registry.

- **No authentication by default.** Set `AUTH_TOKEN` to require a bearer token on
  the mirror endpoints. Note that Terraform's `network_mirror` client does *not*
  send authentication headers, so bearer auth is intended for gateways that
  inject the header or for non-Terraform consumers. Network policy / ingress
  controls remain the primary boundary. `/health` and `/metrics` are always open;
  `/metrics` reveals which registries are mirrored and how much they are used.
- **Path traversal protection.** Every request coordinate (hostname, namespace,
  type, version, platform, filename) is strictly validated before it is used in a
  cache key or an upstream URL (`internal/pathsafe`). The filesystem cache
  additionally contains all keys within its root directory.
- **Integrity verification.** Provider archives are verified against the
  registry-published SHA-256 checksum before they are cached or served, and again
  when they come back from S3. **Module archives are not**: their protocol
  publishes no checksums, so they rest on TLS to the registry and to GitHub, and
  on whoever can write to the bucket.
- **Shared storage is not trusted with provider archives.** Archives and archives
  indexes from S3 are checked before they reach the local cache or a client. If the
  registry is unreachable *and* the cache holds no digest, an archive is served
  unverified, and counted. **Version lists, of providers and modules, are not
  checked**: nothing published vouches for them. Whoever can write to the bucket
  can hide versions until `INDEX_TTL` has passed (for good with `INDEX_TTL=0`), and
  no metric or alert reports it. Restrict who can write to the bucket.
- **Upstream TLS.** Upstream requests use TLS verification, on every redirect hop,
  and are bounded in time and size.
- **Credentials** (`AUTH_TOKEN`, S3 keys, credentials in `UPSTREAM_BASE`) are kept
  out of logs, metrics and responses, and signed download URLs out of logs. One
  exception by necessity: a module source terrastrata cannot cache is passed to the
  client as the registry gave it, with whatever token it carries.
- **Request-controlled data** is bounded before it is logged or used as a metric
  label.
- **Minimal runtime.** The container image is distroless (no shell, no package
  manager), runs as a non-root user with a read-only root filesystem and all
  Linux capabilities dropped.
- **Supply chain.** CI runs `govulncheck`, `golangci-lint` (including `gosec`),
  and a Trivy image scan on every change.

## Hardening recommendations

- Terminate TLS at your ingress/gateway; terrastrata serves plain HTTP.
- Restrict access with a NetworkPolicy (chart: `networkPolicy.enabled`) to your
  ingress controller and Prometheus.
- Give terrastrata's S3 credentials to nothing else.
- Alert on `terrastrata_cache_integrity_failures_total` (chart:
  `prometheusRule.enabled`).
- Pin the container image by digest in production.
