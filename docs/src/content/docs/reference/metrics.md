---
title: Metrics
description: The Prometheus series terrastrata exposes, and which ones deserve alerts.
---

`GET /metrics` serves a private Prometheus registry (always unauthenticated),
including Go runtime and process collectors alongside the series below.

## Cache and traffic

| Series | Labels | Meaning |
|---|---|---|
| `terrastrata_cache_lookups_total` | `resource`, `result` | Cache lookups by resource kind (`versions`, `archives`, `zip`, `module_versions`, `module_location`, `module_archive`) and `hit`/`miss` |
| `terrastrata_http_requests_total` | `route`, `code` | Requests by matched route pattern and status code. Two codes are not HTTP: `499` is a client that left before it got a response, `aborted` a response terrastrata cut off because the cached file could not be read to its end |
| `terrastrata_http_request_duration_seconds` | `route` | Latency histogram. Buckets run to 120s because a cold provider zip from upstream can legitimately take tens of seconds |
| `terrastrata_http_response_bytes_total` | `route` | Body bytes sent to clients |
| `terrastrata_http_requests_in_flight` | | Requests being served right now |

The `route` label is the matched `ServeMux` pattern rather than the raw path, so
cardinality stays bounded no matter what clients request.

## Upstream

| Series | Labels | Meaning |
|---|---|---|
| `terrastrata_upstream_requests_total` | `upstream`, `operation`, `outcome` | Requests to registries and archive hosts. Every retry counts |
| `terrastrata_upstream_request_duration_seconds` | `upstream`, `operation` | Latency histogram. For archives it covers the whole download |
| `terrastrata_upstream_received_bytes_total` | `upstream`, `operation` | Body bytes received. Against `terrastrata_http_response_bytes_total` it shows what the cache saves you |

`upstream` is the mirrored hostname for providers and the registry's host for
modules, also for the downloads those registries hand off to GitHub or a CDN.

Operations: `provider_versions`, `provider_download` (the metadata naming one
platform's archive), `provider_archive`, `module_discovery`, `module_versions`,
`module_download`, `module_archive`.

Outcomes: `ok`, `not_found`, `rate_limited` (429), `client_error` (other 4xx),
`server_error` (5xx), `timeout` (including a download that stalled), `error` (DNS,
TLS, refused or reset connections, an interrupted download).

## Freshness

| Series | Labels | Meaning |
|---|---|---|
| `terrastrata_versions_index_total` | `upstream`, `outcome` | How a versions-index request was satisfied, per mirrored registry |

Outcomes: `fresh` (served inside the TTL), `revalidated` (this request refetched
upstream), `coalesced` (waited on a concurrent refetch), `stale` (last-known-good
served because upstream failed or was too slow), `not_found` (upstream says there
is no such provider), `canceled` (the client left first), `error` (upstream failed
and nothing was cached to fall back on).

:::tip[Worth an alert]
A rising `outcome="stale"` rate means an upstream registry is failing and you are
running on cached data. Nothing is broken for your users yet — which is exactly
why it needs to page someone rather than go unnoticed. The `upstream` label tells
you which registry.
:::

## Modules

| Series | Labels | Meaning |
|---|---|---|
| `terrastrata_module_versions_total` | `outcome` | How a module version list was satisfied; outcomes as [above](#freshness) |
| `terrastrata_module_downloads_total` | `outcome` | `cached` (served from terrastrata's own archive), `bypass` (a source it cannot cache, passed through), `not_found`, `canceled`, `error` |

:::tip[Worth an alert]
A rising `outcome="bypass"` rate means modules are resolving but **not** being
cached — clients are going to the original source. See
[module registry](/terrastrata/guides/module-registry/) for which sources bypass.
:::

## Cache layers

`cache_lookups_total` above says whether a *request* was a hit. These say what each
layer did to get there: `layer` is `local` (the volume) or `durable` (S3).

| Series | Labels | Meaning |
|---|---|---|
| `terrastrata_cache_operations_total` | `layer`, `operation`, `result` | `get` with `hit`/`miss`/`error`, `put` with `ok`/`error` |
| `terrastrata_cache_operation_duration_seconds` | `layer`, `operation` | Latency histogram. For `get`, until the object is open for reading |
| `terrastrata_cache_pending_uploads` | | Uploads to S3 queued or running |
| `terrastrata_cache_size_bytes` | | Local cache size: measured every 5 minutes, estimated from what is written in between |
| `terrastrata_cache_max_bytes` | | The configured `CACHE_MAX_BYTES`; `0` means unbounded |
| `terrastrata_cache_evictions_total` | | Files evicted to stay inside the budget |
| `terrastrata_cache_evicted_bytes_total` | | Bytes evicted |

:::tip[Worth an alert]
`result="error"` never fails a request, because the cache is best-effort: a full
volume or an expired S3 key just quietly turns the cache off. This is where it
shows.
:::

## Integrity

| Series | Meaning |
|---|---|
| `terrastrata_cache_integrity_failures_total` | Objects from the durable layer rejected: a provider archive with the wrong digest, or an archives index pointing somewhere other than this mirror |
| `terrastrata_cache_unverified_archives_total` | Provider archives from the durable layer served without a check, because the registry was unreachable and the cache held no digest either |

:::tip[Worth an alert]
Both should be flat at zero. An integrity failure means shared storage held
something other than what the registry publishes — corruption at best, tampering at
worst. The request itself succeeded (the object was refetched and the cache
repaired), so nothing else will tell you.
:::

## Process

| Series | Meaning |
|---|---|
| `terrastrata_build_info{version,commit}` | Always 1; the labels say which build is running |
| `terrastrata_prewarm_total{resource,result}` | Startup pre-warm successes and failures |

## Scraping

With an operator-based stack (kube-prometheus-stack, VictoriaMetrics operator),
enable the chart's ServiceMonitor:

```bash
--set serviceMonitor.enabled=true
# plus serviceMonitor.labels if your Prometheus selects monitors by label
```

The `prometheus.io/*` pod annotations the chart also sets only apply to classic
annotation-based scrape configs.
