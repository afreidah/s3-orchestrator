---
description: "Configuration knobs affecting throughput, latency, and resource use: connection pools, admission limits, and transport settings."
---

This guide covers configuration knobs that affect throughput, latency, and resource usage.

## Connection Pool Sizing

```yaml
database:
  max_conns: 50          # max pool connections (default: 50)
  min_conns: 10           # min idle connections (default: 10)
  max_conn_lifetime: "5m" # max connection age (default: 5m)
```

### Sizing Formula

Each S3 request uses at least one database connection. Background workers (rebalancer, replicator, cleanup, usage flush) each hold a connection during their tick. Advisory lock acquisition uses a dedicated connection.

```
max_conns = max_concurrent_requests + (active_workers x 2) + 10
```

| Workload | max_concurrent_requests | Recommended max_conns |
|----------|------------------------|----------------------|
| Dev / testing | 10 | 50 (default) |
| Low traffic (<100 RPS) | 50 | 50 (default) |
| Medium traffic (100-500 RPS) | 100 | 100-150 |
| High traffic (500+ RPS) | 200+ | 200+ |

### Guidelines

- **Multi-instance deployment**: divide your PostgreSQL `max_connections` across instances. Each instance's `max_conns` should be `(max_connections - 20) / instance_count` (reserve 20 for superuser and monitoring connections).
- `min_conns` keeps idle connections warm. Set it to roughly half of `max_conns` to avoid connection setup latency on traffic spikes.
- `max_conn_lifetime` rotates connections to pick up DNS changes and distribute load across replicas. The 5-minute default works well in most environments.
- The orchestrator does not export pool-level Prometheus metrics for the pgx
  connection pool. To check for saturation, query PostgreSQL directly
  (`SELECT count(*) FROM pg_stat_activity WHERE usename = 's3orchestrator' AND datname = 's3orchestrator'`,
  with the user and database from your `database` config)
  or read the per-process `pg_stat_activity` row. Orchestrator-side request
  saturation is best inferred from `s3o_inflight_requests` and
  `s3o_admission_rejections_total`.

## Admission Control

```yaml
server:
  max_concurrent_requests: 1000  # default: 1000 (applied when split pools are not configured)
  # max_concurrent_reads: 0     # separate limit for GET/HEAD (0 = global limit)
  # max_concurrent_writes: 0    # separate limit for PUT/POST/DELETE (0 = global limit)
  # admission_wait: "1s"        # longest a request waits for a slot (default: 1s)
```

Limits the number of S3 requests being processed concurrently. A request that finds the limit reached waits up to `admission_wait` for a slot, and is rejected with `503 SlowDown` and a `Retry-After: 1` header if none comes, instead of exhausting backend connections and goroutines.

### Global vs split pools

By default, `max_concurrent_requests` applies a single limit to all operations. For workloads where write storms should not starve reads, set `max_concurrent_reads` and `max_concurrent_writes` instead. Setting either one gives reads (GET, HEAD) and writes (PUT, POST, DELETE) independent pools that cannot block each other; the one left at `0` takes `max_concurrent_requests`, or 1000 when that is unset too.

### Sharing a pool between virtual buckets

A full pool queues each request by virtual bucket: every declared virtual bucket has a queue of its own, and every request naming a virtual bucket nobody declared shares one. When a slot frees, it goes to the waiting virtual bucket holding the fewest slots, and between virtual buckets holding as many, to the request that has waited longest. A virtual bucket running a bulk import keeps the slots it holds, but every other virtual bucket's next request is served before its next one, so they share the pool instead of queueing behind it. On an idle pool any virtual bucket can use every slot.

A pool queues at most as many requests as it has slots. A request arriving at a full queue pushes out the newest request of the virtual bucket with the most waiting, so one virtual bucket cannot fill the queue either; if its own virtual bucket has as many waiting as any, it is refused instead.

Background workers are admitted from the write pool, or the one pool when they are not split, as one more queue beside the virtual buckets. They take their turn at freed slots the same way and never hold more than half the pool, so background work keeps going however busy clients are and leaves clients at least half.

### Admission wait

`admission_wait` bounds how long a request waits in its queue. The request's context is also respected: a client that gives up first is not counted as a rejection and is sent no response. A waiting request costs its connection and goroutine, and nothing else, since admission runs before the body is read.

### When to set this

- **Default**: 1000 concurrent requests when no read/write split is set, and a 1s wait. Fine for low-traffic single-instance deployments.
- **Recommended starting point**: set to 2-3x your `database.max_conns` value. Every S3 operation needs at least one database query, so there's no benefit admitting more requests than the connection pool can serve.
- **Split pools**: if your workload is read-heavy, set `max_concurrent_reads` higher than `max_concurrent_writes` to protect read availability during upload bursts.
- **Admission wait**: keep it well under the clients' request timeout. A shorter wait refuses sooner under sustained overload and hands the retry to the client's backoff; a longer one rides out longer bursts.

### Monitoring

- `s3o_admission_rejections_total{pool, reason}` - requests refused a slot, because the queue was full (`queue_full`) or the wait ran out (`wait_expired`)
- `s3o_admission_queued{pool}` - requests waiting for a slot
- `s3o_admission_wait_seconds{pool}` - how long the requests that waited did, whether or not a slot came
- `s3o_early_rejections_total` - uploads refused before their body was read (no backend can take them)
- `s3o_inflight_requests` - gauge of currently processing requests by method. Use this to find the right limit value.

## Backend Timeout

```yaml
server:
  backend_timeout: "30s"
```

This timeout applies to each individual S3 API call to a backend (GET, PUT, HEAD, DELETE). It does not cover the full request lifecycle - just the backend leg.

### Provider-Specific Recommendations

| Provider | Recommended Timeout | Notes |
|----------|-------------------|-------|
| MinIO (local) | `5s` | Local network, should be very fast |
| AWS S3 | `15-30s` | Generally fast, occasional slow first-byte for large objects |
| Backblaze B2 | `30s` | Consistent but not the fastest |
| OCI Object Storage | `30-60s` | Can have slower first-byte times, especially for large objects |
| Cloudflare R2 | `15-30s` | Generally fast |

If you see frequent `context deadline exceeded` errors in logs, increase the timeout. If backends are consistently fast, lowering it helps fail fast when a backend is unhealthy.

## HTTP Server Timeouts

```yaml
server:
  read_header_timeout: "10s"  # protects against slowloris attacks
  read_timeout: "5m"          # total time to read request (including body)
  write_timeout: "5m"         # total time to write response
  idle_timeout: "120s"        # keep-alive idle time
```

### Large Object Workloads

For environments that regularly handle multi-gigabyte objects:

- **Increase `read_timeout` and `write_timeout`** to `15m` or `30m`. A 5 GB upload at 100 MB/s takes ~50 seconds, but slower networks or larger objects need more headroom.
- `read_header_timeout` should stay low (10s) since it only covers headers, not the body.
- `idle_timeout` at 120s is generous for most clients. Lower to 60s if you want to reclaim connections faster.

### High-Connection Environments

If you serve thousands of concurrent clients:

- Lower `idle_timeout` to `30-60s` to reduce connection count.
- Monitor open file descriptors and increase ulimits if needed.

## OS and Container Tuning

### File descriptor limits

The orchestrator holds many concurrent connections: client requests, backend S3 calls, database pool, and background workers (replicator, rebalancer, cleanup). Set the container's nofile ulimit to at least `65535` to avoid fd exhaustion under load.

**Nomad:**
```hcl
config {
  ulimit {
    nofile = "65535:65535"
  }
}
```

**Kubernetes:** Set at the node level or via an init container - pod-level ulimits are not directly configurable in the pod spec.

### Recommended host sysctls

For hosts running the orchestrator under high concurrency, tune these kernel parameters:

| Sysctl | Value | Purpose |
|--------|-------|---------|
| `net.core.somaxconn` | `65535` | Pending connection queue size |
| `net.ipv4.ip_local_port_range` | `10000 65535` | Ephemeral port range for outbound S3 connections |
| `net.ipv4.tcp_tw_reuse` | `1` | Reuse TIME_WAIT sockets during connection churn |
| `net.ipv4.tcp_fin_timeout` | `15` | Faster socket reclamation after close |

### Go runtime: GOMEMLIMIT and GOMAXPROCS

At startup the orchestrator sets the Go memory limit to 90% of the cgroup v2 memory limit it runs under, and logs `memory limit set from cgroup`. The garbage collector then works harder as the process nears the container's ceiling instead of letting it reach the OOM killer, and the remaining 10% covers memory outside the Go heap. This applies under Kubernetes, Nomad, Docker and a systemd unit with `MemoryMax`. An explicit `GOMEMLIMIT` environment variable replaces it, and a process with no cgroup memory limit gets none.

Go sets `GOMAXPROCS` from the cgroup CPU limit itself, so neither needs setting by hand. A Nomad task without `cpu_hard_limit` has no CPU limit in its cgroup, so there `GOMAXPROCS` is the host's core count.

The default `GOGC=100` provides smooth GC behavior with the memory limit set. Setting `GOGC=off` minimizes GC CPU overhead but risks latency spikes from large collections - only use it after profiling your workload.

## Backend HTTP Transport

Each S3 backend gets a dedicated `http.Transport` with tuned connection pool settings, sized for the orchestrator's concurrent workload (rebalancer, replicator, parallel PUTs/GETs). The pool sizes and response-header timeout below are defaults that each backend's `http` block can override (`max_idle_conns`, `max_idle_conns_per_host`, `max_conns_per_host`, `response_header_timeout`, `force_http2`); the dial, keepalive, TLS-handshake and idle timeouts are fixed.

| Setting | Value | Purpose |
|---------|-------|---------|
| `MaxIdleConns` | 100 | Idle connection pool size per backend |
| `MaxIdleConnsPerHost` | 100 | Matches MaxIdleConns since each transport talks to one host |
| `MaxConnsPerHost` | 200 | Hard cap on active connections per backend (prevents unbounded growth during outages) |
| `IdleConnTimeout` | 60s | Recycles idle connections, forcing fresh DNS on reconnect |
| `KeepAlive` | 30s | TCP keepalive probes to detect stale connections |
| `DialTimeout` | 10s | Connection establishment timeout |
| `TLSHandshakeTimeout` | 10s | TLS negotiation timeout |
| `ResponseHeaderTimeout` | 30s | Time to read response headers from a backend |

### DNS Freshness

The 60-second `IdleConnTimeout` addresses DNS staleness for endpoints resolved via Consul DNS or load balancers. When an idle connection is discarded, the next request triggers a fresh DNS lookup, allowing the orchestrator to follow backend endpoint changes without restarts.

### Buffer Pool

All streaming operations (GET proxy, PUT body buffering, CopyObject, multipart assembly, UI downloads) use a shared `sync.Pool` of 32 KB byte buffers via `io.CopyBuffer` instead of `io.Copy`. This eliminates per-call buffer allocations that create GC pressure under high concurrency.

The CopyObject and multipart assembly streaming paths additionally wrap `io.PipeWriter` in pooled 64 KB `bufio.Writer` buffers, batching small writes to reduce syscall frequency on these background operations. Both pools are sized automatically and require no configuration.

## Routing Strategy

```yaml
routing_strategy: "pack"  # or "spread"
```

### pack (default)

Fills backends in config order. When the first backend reaches its quota, writes overflow to the next.

**Best for:**
- Stacking free-tier allocations (fill one provider, then the next)
- Cost optimization (use the cheapest backend first)
- Environments where you want predictable backend utilization

### spread

Tries backends least-utilized first, by the ratio `(bytes_used + orphan_bytes + in-flight) / bytes_limit`.

**Best for:**
- Distributing read load across backends (objects spread evenly)
- Maximizing aggregate throughput (parallel reads from multiple providers)
- Environments where all backends have similar performance characteristics

## Rebalancer Tuning

```yaml
rebalance:
  enabled: true
  strategy: "spread"       # or "pack"
  interval: "6h"
  batch_size: 100
  threshold: 0.1           # 10% utilization spread before triggering
  concurrency: 5
```

### Tradeoffs

| Setting | Higher Value | Lower Value |
|---------|-------------|-------------|
| `batch_size` | More objects moved per run, more API calls | Fewer moves, less API cost |
| `concurrency` | Faster rebalancing, more backend load | Slower but gentler on backends |
| `threshold` | Only rebalances when significantly uneven | Rebalances more aggressively |
| `interval` | Less frequent checks | More responsive to changes |

### Cost-Conscious Environments

If backends charge per API request (OCI, B2):

- Set `batch_size: 25-50` to limit API calls per rebalance run
- Set `concurrency: 2-3` to reduce parallel operations
- Set `threshold: 0.2` to only trigger when utilization is notably uneven
- Set `interval: "12h"` or `"24h"` to reduce frequency

### Performance-First Environments

If backends are local or have generous API allowances:

- Set `batch_size: 500` for faster convergence
- Set `concurrency: 10-20` for maximum parallelism
- Set `threshold: 0.05` for tighter balance

## Replication Worker

```yaml
replication:
  factor: 2
  worker_interval: "5m"
  batch_size: 50
  concurrency: 5
  unhealthy_threshold: "10m"
```

- `worker_interval` controls how often the worker checks for under-replicated objects. Lower intervals mean faster catch-up after writes but more database queries.
- `batch_size` limits objects processed per worker tick. Higher values catch up faster but create more backend I/O.
- `concurrency` controls how many objects are replicated in parallel within each tick. Higher values speed up convergence but increase backend load.
- `unhealthy_threshold` sets the grace period before the replicator treats copies on a backend refusing reads as unavailable and creates replacements on backends serving reads. Set higher to avoid churn during brief outages; set lower for faster redundancy recovery. Requires `backend_circuit_breaker.enabled: true`.
- The worker runs a catch-up pass on startup, so initial replication doesn't wait for the first interval.

The worker is not the only way copies are made. With [`write_path.parallel_copies`](configuration.md#write_pathparallel_copies) enabled, each write uploads its copies itself, and the replicator only fills what a write could not place: failed uploads, writes made during an outage, imports, and writes that found the `max_in_flight` ceiling full. That removes the replicator's read-back - a full GET plus the source backend's egress - for every new object, and leaves the worker settings above governing the catch-up work alone. The extra copies' bytes go out at write time instead, so on a deployment whose uplink is the bottleneck, measure PUT throughput before leaving it on.

For large backlogs (e.g., enabling replication on an existing dataset), temporarily increase `batch_size` to `500`, set `concurrency: 10`, and lower `worker_interval` to `"30s"`, then revert after catch-up.

## Cleanup Worker

```yaml
cleanup_queue:
  concurrency: 10
```

- `concurrency` controls how many orphaned objects are deleted in parallel per worker tick (default: 10). Higher values clear the queue faster during drain operations or sustained backend recovery, but increase backend load.

## Usage Flush

```yaml
usage_flush:
  interval: "30s"           # base flush interval
  adaptive_enabled: false   # default false; set true to shorten interval near limits
  adaptive_threshold: 0.8   # 80% of limit triggers fast flush (when adaptive_enabled: true)
  fast_interval: "5s"       # interval when near limits (when adaptive_enabled: true)
```

The orchestrator tracks API requests, egress, and ingress in memory and periodically flushes to the database. This is a tradeoff between accuracy and database load:

- **Lower `interval`**: more accurate usage tracking, more database writes
- **Higher `interval`**: less database load, but usage enforcement has more lag
- **Adaptive flushing** automatically switches to `fast_interval` when any backend exceeds `adaptive_threshold` of its limits. This keeps enforcement tight near limits without paying the cost of frequent flushes during normal operation.

For environments without usage limits, the flush still runs (it powers the monthly usage figures) but accuracy is less critical. The 30-second default is fine.

The fleet-wide gauges are republished on the same tick. They read counters each write keeps rather than the object ledger, so the cost does not grow with the fleet.

### Redis Shared Counters

In multi-instance deployments, each instance maintains independent counters by default. Redis replaces per-instance atomics with shared counters, eliminating the cross-instance blind spot:

```yaml
redis:
  address: "redis.example.com:6379"
  key_prefix: "s3orch"
  failure_threshold: 3
  open_timeout: "15s"
```

Redis adds ~0.2ms per write operation (`HINCRBY` in a MULTI pipeline) and ~0.2ms per limit check (`HGETALL`). For most workloads the latency is negligible compared to backend S3 calls. If Redis becomes unavailable, the circuit breaker falls back to local counters automatically - no manual intervention needed.

**When to use Redis:**
- Running 2+ instances with usage limits enabled
- High write throughput where the 30s flush gap could cause meaningful overshoot

**When Redis is unnecessary:**
- Single instance deployments
- No usage limits configured
- Low throughput where the flush interval provides sufficient accuracy

## Backend Circuit Breaker

```yaml
backend_circuit_breaker:
  enabled: true
  failure_threshold: 5   # consecutive failures before opening (default: 5)
  open_timeout: "5m"     # delay before probing recovery (default: 5m)
```

Per-backend circuit breakers stop sending traffic after `failure_threshold` consecutive errors. Network failures and 401s count against the whole backend and stop every call to it; 5xx, 429 and 403 count against the call that got them and stop only that call, so a backend refusing downloads keeps serving deletes and listings. It takes no new writes while downloads are refused, since nothing written there could be read back. Other 4xx responses, such as a missing key or an unsatisfiable range, come from a working backend and do not count. A breaker opens immediately - no timeout waiting - and the requests it stops route around the backend. After `open_timeout`, the breaker's check tests recovery (`HeadBucket` for the whole backend, a repeat of the call for a single call; see [backend_circuit_breaker](configuration.md#backend_circuit_breaker)); while it keeps failing, the interval between checks doubles up to 5 minutes (or `open_timeout`, if longer). Client requests are never used as probes.

### Tuning Guidelines

| Setting | Higher Value | Lower Value |
|---------|-------------|-------------|
| `failure_threshold` | More tolerant of transient errors, slower to open | Faster detection, but may trip on brief hiccups |
| `open_timeout` | Fewer health checks, slower recovery detection | Faster recovery, more health checks against a potentially broken backend |

### Provider-Specific Recommendations

| Provider | Threshold | Timeout | Notes |
|----------|-----------|---------|-------|
| AWS S3 / R2 | `5` | `5m` | Defaults work well; outages are rare |
| OCI Object Storage | `3` | `5m` | OCI can return auth errors in bursts during credential rotation |
| Backblaze B2 | `5` | `5m` | B2 maintenance windows are short |
| MinIO (local) | `3` | `30s` | Local failures are usually configuration issues - probe quickly |

### When to Enable

- **Multi-backend with replication** - highly recommended. Reads fail over to replicas on healthy backends, writes route to other backends, and the replication worker creates replacement copies after a sustained outage (`replication.unhealthy_threshold`). A single backend failure becomes invisible to clients.
- **Single backend** - less useful. The circuit opens but there's nowhere to fail over to. Requests return `ErrBackendUnavailable` instead of timing out, which is still an improvement (faster failure).
- **Cost-sensitive environments** - each check is a real call, admitted and charged against the backend's usage limits like any other operation. With a 5-minute timeout, that's at most 12 checks/hour for each open breaker, and none once the request limit is reached. A backend that is down entirely opens only its backend breaker, so it costs one `HeadBucket` check per interval. Health-aware replication also creates additional copies during sustained outages, which consume backend I/O and storage.

### Monitoring

- `s3o_circuit_breaker_state{name="<backend>"}` - 0=closed, 1=open
- `s3o_circuit_breaker_transitions_total{name="<backend>"}` - state change counter

A sustained `state=1` for a backend means it's been unreachable. Check the backend's credentials and connectivity.

## Upload Buffering Memory

Every PUT is materialized before it reaches a backend, so a failed write can be retried against another one without asking the client to resend. Bodies up to 32 MiB are held in memory; larger ones spill to a temporary file.

That makes the upload footprint `32 MiB x max_concurrent_writes` - but only if the spill lands on disk. The default spill location is the OS temp directory, and `/tmp` is tmpfs under the systemd default and in most container images. On those hosts the spill is still RAM, and the real worst case goes back to being the size of the objects in flight:

```yaml
server:
  spill_dir: "/var/lib/s3-orchestrator/spill"   # real disk, not tmpfs
  max_concurrent_writes: 16
```

Two ways to size this, and it is worth deciding which one you are doing:

- **Spill to disk.** Point `spill_dir` at a real filesystem and budget `32 MiB x max_concurrent_writes` of RAM (512 MiB at 16 writers) plus enough disk for the largest objects in flight at once.
- **Keep everything in RAM.** Leave the default and budget `largest_object x max_concurrent_writes`. At a 5 GB `max_object_size` and 16 writers that is 80 GB, which is not a budget - it is an OOM waiting for a large enough upload.

The bulk rewrite passes (compress-existing, encrypt-existing and their reverses) materialize every object they touch, so a fleet-wide pass over large objects is the most reliable way to find out which of the two you actually configured.

Check what `/tmp` is before assuming:

```bash
findmnt -no FSTYPE /tmp    # tmpfs means the spill is RAM
```

## Rate Limiter Memory

```yaml
rate_limit:
  enabled: true
  requests_per_sec: 100
  burst: 200
  cleanup_interval: "1m"   # how often stale entries are evicted (default: 1m)
  cleanup_max_age: "5m"    # entries not seen within this window are evicted (default: 5m)
```

The per-IP rate limiter stores a token bucket for every unique client IP. A background goroutine sweeps the map every `cleanup_interval` and removes entries not seen within `cleanup_max_age`.

### Memory under attack

Under sustained high-cardinality traffic (e.g., DDoS with spoofed source IPs), the map can accumulate up to `cleanup_max_age / cleanup_interval` sweeps' worth of unique IPs before eviction catches up. Each entry is roughly 100 bytes, so 1 million unique IPs ~ 100 MB.

To limit memory growth under attack:

- Lower `cleanup_max_age` to `1m` or `2m` - entries are evicted faster at the cost of re-creating limiters for legitimate clients who pause briefly.
- Lower `cleanup_interval` to `30s` - sweeps run more frequently, keeping the high-water mark lower.

### Monitoring

- `s3o_rate_limit_rejections_total` - counter of rejected requests. A sustained non-zero rate means the limiter is actively throttling traffic.

## Tracing Sample Rate

The `telemetry.tracing.sample_rate` controls what fraction of requests generate OpenTelemetry trace spans exported to the collector (Tempo, Jaeger, etc.). This does not affect Prometheus metrics or structured logs - only distributed traces.

```yaml
telemetry:
  tracing:
    sample_rate: 0.1   # 10% of requests traced
```

| Workload | Recommended Rate | Rationale |
|----------|-----------------|-----------|
| Development | `1.0` | Trace every request for debugging |
| Staging | `0.1` | Enough to see patterns; 10x less volume |
| Production < 100 RPS | `0.1` | ~10 traces/sec is manageable |
| Production 100-1000 RPS | `0.01` | ~1-10 traces/sec |
| Production > 1000 RPS | `0.001-0.01` | Reduce collector storage and CPU |

At `1.0` with 1000 RPS, the trace collector receives ~1000 spans/sec per request hop (multiple spans per request: HTTP -> manager -> backend). This can generate gigabytes of trace data per day and significant CPU overhead for serialization and export.

Prometheus metrics always capture 100% of requests regardless of sample rate - use metrics for alerting and dashboards, traces for debugging specific requests.

## Load Testing

The `loadtest/` directory contains tools for benchmarking the orchestrator under realistic S3 traffic. All tools handle SigV4 authentication automatically.

To characterise a deployment end to end rather than tune one knob, [`performance-envelope.md`](performance-envelope.md) is the runbook: it defines the scenarios these tools drive and gives result tables to fill in for your own hardware.

### Tools

**vegeta (Go)** - constant-rate latency profiling. Best for answering "what is P99 latency at N requests/second?"

**k6** - scenario-based workflow simulation. Best for answering "how does the system behave under realistic mixed traffic patterns?"

### Quick Start

Start the demo environment, then run the Make targets:

```bash
make nomad-demo   # or make kubernetes-demo

# Constant-rate PUT throughput
make loadtest-put LOADTEST_RATE=200 LOADTEST_SIZE=4096

# Constant-rate GET latency (pre-seeds objects first)
make loadtest-get LOADTEST_RATE=500 LOADTEST_SEED=1000

# Mixed PUT/GET workload
make loadtest-mixed LOADTEST_RATE=300 LOADTEST_DURATION=2m

# k6 burst test (admission control)
make loadtest-burst

# k6 mixed CRUD workflow
make loadtest-k6
```

The vegeta targets accept these variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `LOADTEST_RATE` | `100` | Requests per second |
| `LOADTEST_DURATION` | `30s` | Test duration |
| `LOADTEST_SIZE` | `1024` | Object size in bytes |
| `LOADTEST_SEED` | `100` | Objects to pre-upload for GET/mixed |
| `LOADTEST_WORKERS` | `10` | Concurrent workers |
| `LOADTEST_ENDPOINT` | `http://localhost:9000` | S3 endpoint |
| `LOADTEST_BUCKET` | `photos` | Target bucket |

### Interpreting Results

**vegeta output:**

```
Requests      [total, rate, throughput]         3000, 100.03, 100.02
Latencies     [min, mean, 50, 90, 95, 99, max]  3.2ms, 4.2ms, 4.1ms, 4.8ms, 5.1ms, 6.6ms, 12.3ms
Success       [ratio]                           100.00%
Status Codes  [code:count]                      200:3000
```

- **P99 latency** is the most important number for production sizing. If P99 exceeds your SLA target, reduce the request rate or add instances.
- **Success ratio** below 100% means requests were rejected (429 rate limit or 503 admission control). Check `Status Codes` to see which.
- **Throughput** vs **rate**: if throughput is significantly lower than the configured rate, the server cannot keep up.

**k6 output:**

- `put_success` / `get_success` - per-operation success rates
- `shed_503` (burst test) - number of requests rejected by admission control
- `http_req_duration` - latency percentiles across all operations

### What to Watch in Grafana

While load tests run, the Grafana dashboard shows system behavior in real time:

- **Quota & Storage** - per-backend utilization during writes
- **Request Performance** - latency percentiles, status code distribution, request rate
- **Circuit Breaker** - backend health state transitions under load
- **Replication** - pending replica count and copy duration after write bursts
- **Cleanup Queue** - rows queued for deletion by deletes and overwrites, and the ones left for retry

### Baseline Workflow

To compare before/after a code change:

1. Start clean: `make clean && make nomad-demo`
2. Run the baseline: `make loadtest-put LOADTEST_RATE=500 LOADTEST_DURATION=1m`
3. Save the output (latencies, throughput, success ratio)
4. Apply the code change, rebuild: `make clean && make nomad-demo`
5. Run the same test with identical parameters
6. Compare P50/P95/P99 latencies and throughput

### Sizing Guidelines

These reference numbers were measured on a single instance with three local MinIO backends, replication factor 2, and AES encryption enabled:

| Workload | Rate | P99 Latency | CPU | Notes |
|----------|------|-------------|-----|-------|
| PUT 1KB | 100/s | ~7ms | ~50% | Steady with replication spikes |
| GET 1KB | 100/s | ~3ms | ~50% | Includes decryption |
| Mixed 1KB | 300/s | ~8ms | ~140% | 50/50 PUT/GET |
| Burst (100 VUs) | ~280/s | ~96ms | 150-200% spikes | k6 scenario, all PUTs |

CPU percentages are relative to the container's CPU allocation. Memory remained flat across all tests at 1KB object sizes. PUT bodies up to 32 MiB are held in memory before upload, so with larger objects memory grows with object size times concurrent writes.

## Object Data Cache

The optional in-memory LRU cache (`cache:` config section) trades memory for reduced backend API calls and egress. When the same objects are read repeatedly, cache hits avoid a full round-trip to the storage backend.

```yaml
cache:
  enabled: true
  max_size: "256MB"
  max_object_size: "10MB"
  ttl: "5m"
```

### Memory vs Egress Tradeoff

The cache consumes container memory proportional to `max_size`. Size it based on available headroom after accounting for the Go heap, connection pools, buffer pools, and streaming concurrency:

| Container Memory | Recommended `max_size` | Notes |
|-----------------|----------------------|-------|
| 512 MB | 64-128 MB | Leave room for GC and streaming buffers |
| 1 GB | 128-256 MB | Good for most workloads |
| 2+ GB | 256-512 MB | Large working sets or many concurrent readers |

The cache lives on the Go heap, inside the memory limit the process sets from its container (see [Go runtime: GOMEMLIMIT and GOMAXPROCS](#go-runtime-gomemlimit-and-gomaxprocs)). A full cache leaves the rest of the limit for request buffers and everything else, so keep `max_size` well under it, as the table above does.

### When Caching Helps Most

- **Read-heavy workloads** - a small set of objects serves the majority of reads (thumbnails, config files, static assets). A high `s3o_cache_hits_total` / (`hits` + `misses`) ratio confirms the cache is effective.
- **Egress-limited backends** - backends with monthly egress caps (OCI free tier, B2 free tier). Each cache hit avoids an egress charge.
- **High-latency backends** - caching eliminates backend round-trips, improving P50 and P99 latency for hot objects.

### When Caching Adds Little Value

- **Write-heavy or write-once-read-once workloads** - objects are rarely read more than once, so the cache turns over constantly with minimal hits.
- **Objects too large for the cache** - if most objects exceed `max_object_size`, they bypass the cache entirely.
- **Uniform access patterns** - when reads are evenly distributed across many unique objects, the working set exceeds `max_size` and eviction rates stay high.

### Monitoring

- `s3o_cache_hits_total` / `s3o_cache_misses_total` - compute the hit ratio. Below ~50%, the cache may be undersized or the workload is not a good fit.
- `s3o_cache_evictions_total` - a sustained high eviction rate means objects are being evicted before they can be re-read. Increase `max_size` or lower `max_object_size` to fit more objects.
- `s3o_cache_size_bytes` - if this consistently sits well below `max_size`, the cache is oversized and you can reclaim memory.
- `s3o_cache_entries` - useful alongside `cache_size_bytes` to understand average cached object size.

### Multi-Instance Staleness

The cache is per-instance and not shared, but it never serves a stale object. Entries are keyed by the storage path of the copy they came from, and every write stores its bytes under a new path. A GET looks the key up in the database first and only checks the cache for the paths the current rows name, so after a write on any instance the old entry is unreachable. A hit therefore costs one location lookup but no backend call. While the database is unavailable the cache is not consulted. The `ttl` setting bounds memory held by entries no row names any more, not staleness.
