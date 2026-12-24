---
title: Observability
description: Health, metrics, logs, and a local stack for watching them under load.
---

## Endpoints

- `GET /health` — liveness and readiness. Dependency-free by design: the cache
  directory must exist for the process to have started, and upstreams are reached
  lazily, so a plain OK is the honest liveness answer. Always unauthenticated.
- `GET /metrics` — Prometheus exposition. Always unauthenticated.

Full series list: [metrics reference](/terrastrata/reference/metrics/).

## The header worth reading first

Every mirror and registry response carries `X-Cache`:

| Value | Meaning |
|---|---|
| `HIT` | Served from cache |
| `MISS` | Fetched upstream to satisfy this request, then served |
| `STALE` | Upstream failed, or did not answer within 5 seconds, during revalidation; last-known-good served |
| `BYPASS` | A module source terrastrata cannot cache, passed through |

`curl -sI` against a coordinate is usually faster than a metrics query when you
are trying to answer "is this thing actually caching".

## Logs

Structured JSON on stdout, one `http request` line per request:

| Field | |
|---|---|
| `method`, `path`, `route`, `status`, `bytes` | `route` is the matched pattern, the same value as the metrics label |
| `duration` | Nanoseconds |
| `cache` | The `X-Cache` value |
| `request_id` | Also echoed to the client as `X-Request-Id` |
| `remote`, `forwarded_for`, `user_agent` | Behind an ingress `remote` is always the ingress. `forwarded_for` is the `X-Forwarded-For` header, only as trustworthy as whatever sets it |
| `aborted` | Present when the response was cut off partway |

`request_id` is on **every** line a request causes, including the ones about its
upstream fetch, its cache writes and its S3 upload, so filtering on it tells the
whole story of one failed `terraform init`. An inbound `X-Request-Id` is reused, so
a trace id from your gateway carries through; one that is longer than 128
characters or contains anything but letters, digits and `-_.:/+=;` is replaced.

Successful probes and scrapes (`/health`, `/metrics`) are logged at `debug`.
Credentials never appear: user info and query strings are stripped from every
logged URL.

## Scraping

```bash
--set serviceMonitor.enabled=true
# --set serviceMonitor.labels.release=kube-prometheus-stack   # if selected by label
```

The chart also sets `prometheus.io/*` pod annotations, which only apply to classic
annotation-based scrape configs.

## Alerts

The chart ships these as a `PrometheusRule`:

```bash
--set serviceMonitor.enabled=true --set prometheusRule.enabled=true
# --set prometheusRule.labels.release=kube-prometheus-stack   # if selected by label
# --set 'prometheusRule.disabled={TerrastrataServingStale}'   # leave some out
```

| Alert | Severity | Fires when | What to do |
|---|---|---|---|
| `TerrastrataIntegrityFailure` | critical | An object from S3 failed verification | Find out who can write to the bucket. The log line `durable cache object failed verification` names the object and says why |
| `TerrastrataRequestsFailing` | critical | Over 5% of requests end in a 5xx or cut off, for 10 minutes | Clients are failing. Check the upstream and cache alerts, then the logs |
| `TerrastrataUnverifiedArchives` | warning | Archives from S3 were served with nothing to check them against | Expected only while a registry is down. Otherwise find out why it cannot be reached |
| `TerrastrataServingStale` | warning | Cached version lists stand in for a failing registry, for 5 minutes | Nothing is broken yet, but new versions are invisible and uncached ones fail |
| `TerrastrataUpstreamFailing` | warning | Over half the requests to one registry fail, for 10 minutes | The `outcome` label says how: rate limiting, timeouts, 5xx |
| `TerrastrataCacheErrors` | warning | A cache layer keeps failing, for 15 minutes | `local`: volume full or read-only. `durable`: bucket or credentials |
| `TerrastrataUploadsBacklog` | warning | More than 20 uploads to S3 pending, for 15 minutes | S3 is slow or failing |
| `TerrastrataCacheOverBudget` | warning | The local cache stays 10% over `CACHE_MAX_BYTES`, for 15 minutes | Eviction is failing; look for `cache evict failed` |

Most of them describe a system that looks healthy from the client's side while
quietly not doing its job, which is the case worth paging someone for.

Two more, depending on what you expect:

```promql
# Modules are resolving but not being cached.
rate(terrastrata_module_downloads_total{outcome="bypass"}[15m]) > 0

# The cache is evicting constantly: the budget is too small for your provider set.
rate(terrastrata_cache_evictions_total[30m]) > 0
```

## A local stack

`deploy/local/` runs terrastrata with Prometheus and Grafana (with a provisioned
dashboard), optional MinIO for the S3 layer, and a TLS front so real `terraform`
and `tofu` clients can be pointed at it. It exists for exercising the cache under
load and watching these series move before you rely on them in production.
