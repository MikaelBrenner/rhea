# rhea

[![CI](https://github.com/MikaelBrenner/rhea/actions/workflows/ci.yml/badge.svg)](https://github.com/MikaelBrenner/rhea/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**rhea** is a blazing-fast, in-memory HTTP/1.1 & HTTP/2 caching reverse proxy written in Go. Drop a single binary (or 14 MB scratch container) in front of one or more upstream servers with a clean `rhea.toml` file—requiring **zero changes to your backend**—to slash origin load and keep tail latency flat under load.

## Why rhea?

Most reverse proxies ask you to wade through pages of directives just to cache a few hot endpoints safely. **rhea** stays deliberately thin and focused:

- **Zero-allocation cache-hit fast path**: Built directly on Go's `net/http` with a sharded `RWMutex` + Clock LRU store, pooled key buffers, and immutable response entries (`0 B/op, 0 allocs/op` per cache hit).
- **Zero upstream changes required**: Configure TTLs, stale windows, and route rules declaratively in `rhea.toml` even when your origin emits no `Cache-Control` headers.
- **Strictly opt-in routing with subroute exclusions**: Unconfigured routes proxy transparently without caching. Enable caching per route with exact, `:param` / `*` segmented, or `/*` prefix patterns—and carve out live subroutes with `exclude` (or re-include more specific subroutes).
- **Stale-while-revalidate (SWR) + singleflight**: Coalesces concurrent cold misses into a single upstream request, and serves stale entries immediately during `stale_ttl` while refreshing once in the background.
- **Config-first with safe defaults**: Automatically bypasses non-`GET`/`HEAD` requests, `Range` requests, requests carrying `Authorization` or `Cookie`, responses with `Set-Cookie` or `Cache-Control: private` / `no-store`, non-2xx statuses, and oversized bodies (`> max_body_size`, streamed directly without buffering in RAM). Every guard is overridable per route.
- **Memory & entry bounded**: Enforces both per-route `max_entries` and a global `max_memory` byte cap with concurrent Clock/Second-Chance eviction plus periodic expired-entry reaping.
- **Production-ready ops**: Multiple upstreams (host & path-prefix routing), automatic HTTPS via Let's Encrypt / ACME **or** static TLS certs (hot-reloaded with zero downtime), validated hot-reload (`SIGHUP`, file watch, or `POST /reload`) that flushes **only changed routes**, graceful shutdown, structured `log/slog` logging, `X-Cache`/`Age` response headers, and a dedicated internal JSON Admin API (`/stats`, `/purge`, `/reload`).

---

## Quickstart

### Option 1: Docker Compose Demo (fastest way to see rhea in action)

```bash
docker compose up --build
```

This starts a sample backend (`demo-backend`) with a simulated 150ms `/api/catalog/*` endpoint behind `rhea` on `:8080`, plus the admin API on `127.0.0.1:9091`.

Try it out:

```bash
# 1. Cold cache miss (~150ms from demo-backend)
curl -i http://localhost:8080/api/catalog/shoes?utm_source=demo
# -> X-Cache: MISS

# 2. Warm cache hit (<1ms, query param utm_source ignored!)
curl -i http://localhost:8080/api/catalog/shoes?utm_source=other
# -> X-Cache: HIT, Age: ...

# 3. Excluded live subroute (always proxied transparently)
curl -i http://localhost:8080/api/catalog/live/ticker
# -> X-Cache: BYPASS

# 4. Inspect cache stats (JSON)
curl -s http://127.0.0.1:9091/stats | jq

# 5. Purge by prefix
curl -s -X POST http://127.0.0.1:9091/purge \
  -H "Content-Type: application/json" \
  -d '{"prefix": "/api/catalog"}'
```

### Option 2: Install or Build from Source

Requires Go 1.26+.

```bash
# Install directly via Go
go install github.com/MikaelBrenner/rhea/cmd/rhea@latest

# Or clone and build locally
git clone https://github.com/MikaelBrenner/rhea.git
cd rhea
make build
```

Validate and run with your config file:

```bash
./bin/rhea -config examples/rhea.toml -validate
./bin/rhea -config examples/rhea.toml
```

CLI flags:

| Flag | Default | Description |
| --- | --- | --- |
| `-config`, `-c` | `rhea.toml` (or `$RHEA_CONFIG`) | Path to the TOML configuration file |
| `-validate` | `false` | Validate the configuration file and exit (`0` if valid, `1` on error) |
| `-version` | `false` | Print build version, commit, and build date and exit |

---

## Configuration Reference (`rhea.toml`)

rhea uses strict TOML decoding: unknown keys fail validation immediately so typos never go unnoticed.

```toml
[server]
listen = ":8080"
shutdown_timeout = "15s"
read_header_timeout = "10s"
idle_timeout = "120s"
upstream_timeout = "30s"

[server.tls]
enabled = false
# Option A: Static TLS certificates (hot-reloaded on SIGHUP / POST /reload)
cert_file = ""
key_file = ""
# Option B: Automatic HTTPS via Let's Encrypt / ACME
# acme_domains = ["api.example.com"]
# acme_email = "ops@example.com"
# acme_cache_dir = "/var/lib/rhea/certs"
# acme_http_listen = ":80"

[admin]
listen = "127.0.0.1:9091"
bearer_token = "" # Optional; RHEA_ADMIN_TOKEN env var overrides this value

[cache]
max_memory = "256MB"
max_body_size = "10MB"
shards = 64
reap_interval = "30s"

[logging]
level = "info"   # debug | info | warn | error
format = "text"  # text | json

[reload]
watch_file = true # SIGHUP and POST /reload are always supported

[[upstreams]]
name = "api"
target = "http://localhost:10200"
path_prefix = "/api"
# host = "api.example.com"  # Optional exact or "*.example.com" host match
# strip_prefix = false
# preserve_host = false

  [[upstreams.routes]]
  path = "/api/catalog/*"
  ttl = "60s"
  stale_ttl = "300s"
  max_entries = 5000
  exclude = [
    "/api/catalog/live/*",
    "/api/catalog/*/inventory",
  ]
  ignore_query_params = ["utm_*", "fbclid"]
  vary_headers = ["Accept-Language"]

  [[upstreams.routes]]
  path = "/api/catalog/live/featured"
  ttl = "10s"
  stale_ttl = "30s"
  max_entries = 10

[[upstreams]]
name = "web"
target = "http://localhost:3000"
path_prefix = "/"
```

### Section Details

#### `[server]` & `[server.tls]`
- `listen` (default `":8080"`, or `":443"` when TLS is enabled): Public proxy listen address.
- `shutdown_timeout` (default `"15s"`): Graceful drain timeout on `SIGINT`/`SIGTERM`.
- `read_header_timeout` (default `"10s"`), `idle_timeout` (default `"120s"`), `upstream_timeout` (default `"30s"`).
- `[server.tls]`: Set `enabled = true` and configure **either** static `cert_file` + `key_file` (automatically reloaded on config reload via `GetCertificate`) **or** `acme_domains` + `acme_email` + `acme_cache_dir` (automatic Let's Encrypt HTTPS with HTTP-01 listener on `acme_http_listen`, default `":80"`).

#### `[admin]`
- `enabled` (optional bool): Defaults to `true` whenever `listen` is non-empty. Set `enabled = false` to disable the admin listener completely.
- `listen` (default `"127.0.0.1:9091"`): Internal bind address for the admin HTTP API.
- `bearer_token`: Optional Bearer token (constant-time verified). Setting the `RHEA_ADMIN_TOKEN` environment variable overrides this field so secrets don't need to live on disk.

#### `[cache]`
- `max_memory` (default `"256MB"`): Global in-memory byte ceiling across all cached responses (supports `B`, `KB`, `KiB`, `MB`, `MiB`, `GB`, `GiB`, `TB`, `TiB`).
- `max_body_size` (default `"10MB"`): Responses larger than this threshold bypass the cache and stream directly from upstream.
- `shards` (default `64`): Power-of-two shard count for lock-free parallel reads.
- `reap_interval` (default `"30s"`): Background sweep interval to reclaim hard-expired entries.

#### `[[upstreams]]` & `[[upstreams.routes]]`
- **Upstream selection**: Matched by host specificity (exact host > wildcard `*.example.com` > any host) and then longest `path_prefix` on segment boundaries (`/api` matches `/api` and `/api/items`, not `/apiv2`).
- **Route matching (strictly opt-in, most-specific wins)**:
  1. Exact match (`/api/catalog/live/featured`)
  2. Segmented single-wildcard / parameter match (`/api/users/:id/profile` or `/api/catalog/*/inventory`)
  3. Trailing prefix wildcard (`/api/catalog/*` or `/api/catalog/**`)
  - If the most-specific matching route has a matching `exclude` pattern, the request bypasses the cache.
  - Because most-specific wins, adding an exact route like `/api/catalog/live/featured` automatically re-includes that subroute even when a broader route `/api/catalog/*` excludes `/api/catalog/live/*`.
- **Route options**:
  - `path` (required): Route match pattern.
  - `ttl` (required, `> 0`): Fresh cache lifetime.
  - `stale_ttl` (default `"0s"`): Additional stale-while-revalidate window after `ttl`.
  - `max_entries` (default `1000`): Maximum cached entries for this route.
  - `exclude`: Subroute exclusion patterns.
  - `ignore_query_params`: Exact query parameter names or prefix globs (e.g., `"utm_*"`) stripped from cache keys.
  - `vary_headers`: Additional request headers included in the cache key (on top of method, host, path, normalized query, and normalized `Accept-Encoding`).
  - `ignore_upstream_cache_control` (default `false`): Ignore `Cache-Control: private` / `no-store` directives.
  - `allow_with_auth` (default `false`): Allow caching requests carrying an `Authorization` header.
  - `allow_with_cookies` (default `false`): Allow caching requests with `Cookie` and responses with `Set-Cookie`.
  - `cacheable_statuses` (default: all `2xx` except `206 Partial Content`): Explicit list of cacheable HTTP status codes (e.g., `[200, 301, 404]`).
  - `cache_headers` (default `true`): Emit `X-Cache` (`HIT`, `MISS`, `STALE`, `BYPASS`) and `Age` response headers.

---

## Admin HTTP API & Hot-Reload

When `[admin]` is enabled, `rhea` exposes a JSON control plane on `[admin].listen` (default `127.0.0.1:9091`). If `bearer_token` or `RHEA_ADMIN_TOKEN` is set, include `-H "Authorization: Bearer <token>"`.

### `GET /stats`
Returns uptime, version, global cache counters, hit ratio, memory utilization, and a per-route breakdown:

```bash
curl -s http://127.0.0.1:9091/stats
```

```json
{
  "version": "1.0.0",
  "uptime_seconds": 42,
  "cache": {
    "entries": 128,
    "memory_bytes": 542180,
    "max_memory_bytes": 256000000,
    "hits": 9842,
    "misses": 130,
    "stale_hits": 45,
    "bypasses": 310,
    "evictions": 0,
    "purges": 2,
    "revalidations": 45,
    "revalidation_errors": 0,
    "hit_ratio": 0.987,
    "routes": [
      {
        "route_id": "api:/api/catalog/*",
        "entries": 128,
        "max_entries": 5000,
        "memory_bytes": 542180,
        "hits": 9842,
        "misses": 130,
        "stale_hits": 45,
        "evictions": 0
      }
    ]
  }
}
```

### `POST /purge`
Specify **exactly one** purge mode (`all`, `route`, `prefix`, or `path`):

```bash
# Purge everything
curl -X POST http://127.0.0.1:9091/purge -d '{"all": true}'

# Purge a specific route by ID ("<upstream>:<route_path>")
curl -X POST http://127.0.0.1:9091/purge -d '{"route": "api:/api/catalog/*"}'

# Purge by path prefix (optional host / upstream filters)
curl -X POST http://127.0.0.1:9091/purge -d '{"prefix": "/api/catalog/shoes", "host": "api.example.com"}'

# Purge an exact path (omit query to purge all query/encoding variants, or include query for exact match)
curl -X POST http://127.0.0.1:9091/purge -d '{"path": "/api/catalog/shoes/42", "query": "color=red"}'
```

### Zero-Downtime Hot-Reload (`SIGHUP`, File Watch, or `POST /reload`)
Trigger a reload via `kill -HUP <pid>`, by saving `rhea.toml` (when `reload.watch_file = true`), or via:

```bash
curl -X POST http://127.0.0.1:9091/reload
```

rhea validates the new configuration completely before swapping anything. If invalid, the existing configuration and warm cache remain untouched. On success, **only removed or modified routes are flushed** while unchanged routes stay warm, and static TLS certificates are rotated in-place.

---

## Architecture Overview

```mermaid
flowchart TD
    Req["Incoming HTTP/1.1 or HTTP/2 Request"] --> Match["Lock-free Router (Host + Prefix + Most-Specific Route)"]
    Match -->|"No cached route, excluded, non-GET/HEAD, Auth/Cookie"| Bypass["Streaming Reverse Proxy (X-Cache: BYPASS)"]
    Match -->|"Eligible cached route"| Key["Pooled Zero-Alloc Key Assembly (Method+Host+Path+Query+AE+Vary)"]
    Key --> Lookup["Sharded RWMutex + Clock LRU Lookup"]
    Lookup -->|"Fresh Hit"| Hit["Write Pre-Clipped Headers + Body (X-Cache: HIT, Age)"]
    Lookup -->|"Stale Hit (within stale_ttl)"| Stale["Serve Immediately (X-Cache: STALE, Age)"]
    Stale --> BgSWR["Bounded Async SWR Refresh -> Update Cache"]
    Lookup -->|"Miss / Hard Expired"| SF["Singleflight Coalesced Upstream Fetch"]
    SF --> Origin["Tuned Upstream Transport (DisableCompression: true)"]
    Origin --> Check["Cacheable Status, Cache-Control, <= max_body_size?"]
    Check -->|"Yes"| Store["Insert into Route + Global Bounded Store (X-Cache: MISS)"]
    Check -->|"Oversized"| Stream["Direct Stream Fallback (X-Cache: BYPASS)"]
    Check -->|"No"| Pass["Return without Storing (X-Cache: BYPASS)"]
```

Key performance design choices:
- **Zero-alloc cache hits**: `Router.Match` walks path segments with index slices (`0 allocs`), `cache.AppendKey` writes into a `sync.Pool` buffer (`0 allocs`), `Store.GetBytes` hashes inline FNV-1a and performs a compiler-optimized `map[string(bytes)]` lookup under `RLock` (`0 allocs`), and `writeCachedResponse` assigns pre-clipped (`len==cap`) header slices plus pre-allocated `X-Cache`/`Age` slices (`0 allocs`).
- **No read-path write-lock contention**: Concurrent readers hitting the exact same hot URL acquire only a shared `RLock` and flip an atomic second-chance bit when unset—never mutating linked lists on reads.
- **Deadlock-free dual bounds**: Each shard maintains intrusive global and per-route Clock rings; eviction sweeps acquire at most one shard lock at a time.
- **Resilient singleflight**: Origin fetches run under a server-scoped timeout context rather than the leader client's context, so an early client disconnect never aborts coalesced followers.

---

## Benchmarks

Measured on Linux `amd64` (`Intel Xeon @ 2.30 GHz`, 2 vCPUs, Go 1.26.0). Reproduce locally with `make bench` and `make loadtest`.

### Go Microbenchmarks (`make bench`)

| Benchmark | Time / op | Bytes / op | Allocs / op |
| --- | ---: | ---: | ---: |
| `BenchmarkStoreGetBytes_HotKey_Parallel-2` | **136.7 ns/op** | **0 B/op** | **0 allocs/op** |
| `BenchmarkCacheHit_1KB_Parallel-2` (full HTTP handler) | **513.9 ns/op** | **0 B/op** | **0 allocs/op** |
| `BenchmarkCacheHit_16KB_Parallel-2` (full HTTP handler) | **538.1 ns/op** | **0 B/op** | **0 allocs/op** |
| `BenchmarkCacheHit_1KB-2` (single-threaded handler) | **875.9 ns/op** | **0 B/op** | **0 allocs/op** |
| `BenchmarkStoreSet_WithEviction-2` | 1171 ns/op | 290 B/op | 2 allocs/op |
| `BenchmarkCacheHit_WithQueryNormalization-2` | 2077 ns/op | 152 B/op | 7 allocs/op |

### End-to-End HTTP Load Test (`make loadtest`, 32 concurrent workers, 5s, 4 KB payload)

**Scenario 1 — Realistic backend with 10ms processing latency:**

| Target | Requests | RPS | p50 | p95 | p99 | Origin Hits | Errors |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Direct upstream | 14,225 | 2,844 | 11.09ms | 12.57ms | 14.10ms | 14,241 | 0 |
| **rhea (Cache HIT)** | **104,803** | **20,956** | **1.33ms** | **3.49ms** | **5.66ms** | **0** | **0** |

> **7.4x** higher throughput, **2.5x** lower p99 latency, **100% origin offload** (14,241 → 0 origin hits).

**Scenario 2 — Zero-latency in-memory upstream (measuring pure proxy/cache overhead over loopback TCP):**

| Target | Requests | RPS | p50 | p95 | p99 | Origin Hits | Errors |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Direct upstream | 105,907 | 21,178 | 1.31ms | 3.36ms | 5.86ms | 105,908 | 0 |
| **rhea (Cache HIT)** | **105,130** | **21,021** | **1.34ms** | **3.34ms** | **5.06ms** | **0** | **0** |

> Matches a bare zero-delay `net/http` server over TCP with **0 origin hits** and lower p99 latency.

---

## Development

```bash
make build     # Build static binary into bin/rhea
make test      # Run all unit and integration tests
make race      # Run full test suite with Go's race detector (-race)
make vet       # Run go vet
make lint      # Run golangci-lint (uses .golangci.yml)
make bench     # Run Go microbenchmarks with allocation stats
make loadtest  # Run end-to-end HTTP load comparison against a direct upstream
make docker    # Build minimal multi-stage scratch Docker image (~14 MB)
```

## License

MIT — see [LICENSE](LICENSE).
