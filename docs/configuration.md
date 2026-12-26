---
description: "Walkthrough of every YAML block in the config file, with examples, validation rules, and links to the per-topic operational docs."
title: "Configuration Walkthrough"
linkTitle: "Configuration"
---

This page walks every YAML block in the config, with examples and validation rules. Each subsection below has a corresponding per-topic doc with operational depth:

- [buckets](#buckets) -> [docs/authentication.md](authentication.md) for SigV4 + credential semantics
- [database](#database) -> [docs/database.md](database.md) for engine choice + schema + migrations
- [backends](#backends) -> [docs/backends.md](backends.md) for routing, quotas, provider quick-ref
- [rebalance / replication](#rebalance) -> [docs/replication.md](replication.md)
- [encryption / integrity](#encryption) -> [docs/encryption.md](encryption.md)
- [cache](#cache) -> [docs/backends.md](backends.md) (object data cache)
- [cleanup_queue / lifecycle / write_path](#cleanup-queue) -> [docs/cleanup-and-lifecycle.md](cleanup-and-lifecycle.md)
- [telemetry](#telemetry) -> [docs/monitoring.md](monitoring.md)
- notifications -> [docs/notifications.md](notifications.md)

---


This section covers each config section in detail. `packaging/config.yaml` is a starting template covering the common sections.

All config values support `${ENV_VAR}` expansion - the orchestrator calls `os.Expand` on the entire YAML file before parsing. Use this for secrets:

```yaml
database:
  password: "${DB_PASSWORD}"
```

### server

```yaml
server:
  listen_addr: "0.0.0.0:9000"    # required
  log_level: "info"               # debug, info, warn, error (default: info, reloadable via SIGHUP)
  max_object_size: 5368709120     # 5 GB default
  # spill_dir: "/var/lib/s3-orchestrator/spill"  # where bodies over 32 MiB buffer (default: OS temp dir)
  max_concurrent_requests: 0      # max concurrent S3 requests (0 with no read/write split = 1000)
  # max_concurrent_reads: 0       # separate limit for GET/HEAD; setting either splits the pools (0 = global limit)
  # max_concurrent_writes: 0      # separate limit for PUT/POST/DELETE; setting either splits the pools (0 = global limit)
  # admission_wait: "1s"          # longest a request waits for a slot when its pool is full (default: 1s)
  # max_header_bytes: 1048576     # max total request header size (default: 1 MiB)
  # max_header_value_count: 500   # max header values per request (default: 500)
  backend_timeout: "30s"          # per-operation timeout for backend S3 calls
  read_header_timeout: "10s"      # max time to read request headers (default: 10s)
  read_timeout: "5m"              # max time to read entire request including body (default: 5m)
  write_timeout: "5m"             # max time to write response (default: 5m)
  idle_timeout: "120s"            # max time to wait for next request on keep-alive (default: 120s)
  shutdown_delay: "5s"            # delay before HTTP drain on SIGTERM (default: 0, no delay)
```

- `listen_addr` is the only required field.
- `max_object_size` caps the size of any object, whether written with a single PUT or assembled from a multipart upload: each part and the completed upload's combined size are checked against it, and an object over it is refused with `413 EntityTooLarge`. PutObject materializes the body so a write can fail over to another backend, but only bodies up to 32 MiB are held in memory; anything larger spills to a temporary file. Peak memory from uploads is therefore bounded by `32 MiB x max_concurrent_writes` rather than by `max_object_size`, at the cost of disk for the spilled ones.
- `spill_dir` is where those spill files are written. The default is the OS temp directory, which is `/tmp` on Linux - and `/tmp` is tmpfs under the systemd default and in most container images, which means the spill that exists to keep large objects off the heap puts them straight back in RAM. **If your objects exceed 32 MiB, point this at real disk**, or size the host for `max_object_size x max_concurrent_writes` after all. The directory must exist at startup; the orchestrator refuses to start otherwise rather than failing the first large upload. Files are unlinked as soon as they are created, so nothing survives a crash and the directory needs no cleaning.
- `max_concurrent_requests` limits the number of S3 requests processed simultaneously. When the limit is reached, a new request waits for a slot in its virtual bucket's queue, and is rejected with `503 SlowDown` and `Retry-After: 1` if none comes within `admission_wait`. Size it together with `database.max_conns`; see [Performance Tuning - Connection Pool Sizing](performance-tuning.md#connection-pool-sizing).

  **There is no unlimited mode.** Leaving all three of `max_concurrent_requests`, `max_concurrent_reads` and `max_concurrent_writes` at `0` applies a default of 1000 combined requests rather than disabling admission control. A deployment sized on the assumption that it has no cap is one that will meet `503 SlowDown` without knowing where it came from. Set the value explicitly if 1000 is not what you want.
- `max_concurrent_reads` and `max_concurrent_writes` provide separate concurrency limits for reads (GET, HEAD) and writes (PUT, POST, DELETE). Setting either one replaces `max_concurrent_requests` with independent pools so write storms cannot starve reads; the one left at `0` takes `max_concurrent_requests`, or 1000 when that is unset too. **Background workers contend with HTTP writes, not reads** - cleanup, replication, rebalance, pending reaper, and over-replication acquire admission slots from the same pool sized to `max_concurrent_writes`. In merged mode (`max_concurrent_requests` only), every HTTP request and every background worker shares the single global pool. Background workers hold at most half of their pool. Size `max_concurrent_writes` to accommodate both peak HTTP write traffic and the worst-case overlap of background worker activity (typically the replication factor x replicator concurrency for the dominant case). See issue #835 for the design rationale.
- `admission_wait` is how long a request waits for a slot when its pool is full. Each declared virtual bucket waits in a queue of its own, and every request naming a virtual bucket nobody declared shares one. A slot that frees goes to the waiting virtual bucket holding the fewest, so one virtual bucket's bulk import cannot keep the others waiting behind it. A pool queues at most as many requests as it has slots; past that, the newest request of the virtual bucket with the most waiting is refused. See [Performance Tuning - Admission control](performance-tuning.md#admission-control).
- `max_header_bytes` caps the total size of a request's headers, and `max_header_value_count` caps how many header values one request may carry. Both default to the `net/http` values (1 MiB and 500), so leaving them unset gives the same behaviour as any other Go server. They exist for deployments that want a tighter bound than the stdlib's: a request with thousands of small headers costs the server memory and parsing time before any handler sees it, and the default 500 is well above what an S3 client sends. Exceeding either limit fails the request during header parsing, before routing or authentication. Both are non-reloadable - they are set on the listener at startup, so changing them needs a restart.
- `backend_timeout` bounds individual S3 API calls to backends. Increase if you have slow backends or large objects.
- `read_header_timeout` protects against slow-read attacks that hold connections open by sending headers slowly. The 10-second default is generous for any legitimate client.
- `read_timeout` and `write_timeout` bound the total time for reading/writing entire requests and responses. The 5-minute defaults accommodate large object transfers. Streaming admin operations are exempt from `write_timeout`: a scrub or compress-existing pass holds its NDJSON response open for the life of the run, which on a real fleet is longer than any timeout worth applying to a request meant to finish. Every other response is still bound by it, so there is no need to raise the value to accommodate a long pass.
- `idle_timeout` controls how long keep-alive connections stay open waiting for the next request.
- `shutdown_delay` adds a pause between marking the instance as not-ready and starting the HTTP drain on SIGTERM. Set this to ~5s in environments where service deregistration is asynchronous (Consul, Kubernetes) so load balancers stop routing before connections are closed. Default `0` means no delay.
- `read_header_timeout` must not exceed `read_timeout`, and `backend_timeout` must not exceed `write_timeout`; validation refuses the config otherwise.
- `tls` terminates TLS on the orchestrator itself. With `cert_file` and `key_file` both set the server listens with TLS; with both empty it serves plain HTTP. `min_version` is `"1.2"` (default) or `"1.3"`, and `client_ca_file` names a CA bundle to require and verify client certificates (mTLS). The certificate and key files are re-read on SIGHUP, so a renewed certificate needs no restart:

  ```yaml
  server:
    tls:
      cert_file: "/etc/s3-orchestrator/tls/cert.pem"
      key_file: "/etc/s3-orchestrator/tls/key.pem"
      min_version: "1.2"
      # client_ca_file: "/etc/s3-orchestrator/tls/clients-ca.pem"
  ```

### buckets

Each bucket defines a virtual namespace with one or more credential sets.

```yaml
buckets:
  - name: "app1-files"
    # max_multipart_uploads: 100  # optional; limit active multipart uploads (0 = unlimited)
    credentials:
      - access_key_id: "AKID_APP1"
        secret_access_key: "secret1"

  - name: "app2-files"
    credentials:
      - access_key_id: "AKID_APP2_INGEST"
        secret_access_key: "secret2"
      - access_key_id: "AKID_APP2_ANALYTICS"
        secret_access_key: "secret3"
```

**Generating credentials:** Use `openssl rand` to produce random keys:

```bash
# Generate an access key ID (20 chars, uppercase + digits)
openssl rand -hex 10 | tr '[:lower:]' '[:upper:]'

# Generate a secret access key (40 chars, base64)
openssl rand -base64 30
```

**Validation rules:**
- Bucket names must not contain `/`.
- Bucket names must be unique across the config.
- Access key IDs must be globally unique across all buckets.
- Each bucket must have at least one credential set.
- Each credential needs both halves: `access_key_id` and `secret_access_key`.
- Each CORS rule needs at least one origin and one method, methods must be ones the S3 surface implements, an origin may carry at most one `*`, and `max_age` must not be negative.
- `stored_form` may name only `compressed`, `encrypted` and `hashed`, and names `encrypted` only when `encryption.enabled` is set.
- `replication_factor` is 0 or between 1 and the number of backends.

Multiple credentials on the same bucket let different services share a namespace with independent keys. Every credential reaching a bucket has identical access to it - there is no read-only credential, and both keys above can list, upload, overwrite and delete everything under `app2-files`. The names say which service holds each key, not what it may do with it.

What separate keys buy is independent rotation and revocation, and an audit trail that attributes an action to the service that took it. Narrowing what a credential may do is a stored grant's job, not the config file's; scoping one below the whole bucket is tracked in [#1495](https://github.com/afreidah/s3-orchestrator/issues/1495). See [Authentication](authentication.md#several-credentials-on-one-bucket).

SigV4 credentials also support presigned URLs automatically. Clients can generate time-limited presigned URLs using any AWS SDK presign client - no additional configuration is needed on the orchestrator side.

#### Config versus the provisioning API

Buckets and credentials can also be created through the admin API and the `bucket`, `user`, `credential` and `grant` CLI commands, which store them in the database instead of this file. Both sets are live at once: the registry the request path authenticates against is assembled from the two together at startup and on every reload.

Config wins. A bucket name or an access key declared here takes precedence over a stored one, and the API refuses to modify or delete anything this file declares, answering `403`. What you read here is what the deployment does, so a bucket removed from this file is removed from service even if a row of the same name exists.

The reverse is not true: nothing here removes a stored bucket, and a `SIGHUP` reload preserves everything created through the API. A stored bucket whose name this file also declares is dropped from the merge and reported as a notice on `GET /admin/api/provisioning` and in the server log.

The two differ in what they can express. A credential declared here reaches exactly the bucket that declared it. A stored credential belongs to a user, and that user holds a grant per bucket it reaches, so one keypair can reach several buckets and a bucket can be granted to several users. A config credential is merged in as a user reaching one bucket, so the request path resolves both the same way.

#### Browser access (CORS)

A browser will not send a cross-origin request until a preflight `OPTIONS` succeeds, and it sends that preflight without credentials. A bucket a web application uploads to directly - the usual presigned-URL flow, where the browser PUTs to the orchestrator instead of streaming through your API - needs a `cors` block naming the origins allowed to reach it.

```yaml
buckets:
  - name: "app1-files"
    credentials:
      - access_key_id: "AKID_APP1"
        secret_access_key: "secret1"
    cors:
      - allowed_origins: ["https://app.example.com", "https://*.staging.example.com"]
        allowed_methods: ["GET", "PUT"]
        allowed_headers: ["content-type", "x-amz-*"]
        expose_headers: ["ETag"]
        max_age: 3600
```

| Field | Description |
|---|---|
| `allowed_origins` | Origins permitted to make cross-origin requests. Accepts at most one `*` per entry, so `https://*.example.com` and a bare `*` both work. Required. |
| `allowed_methods` | Methods the browser may use: `GET`, `HEAD`, `PUT`, `POST`, `DELETE`. Required. |
| `allowed_headers` | Request headers the browser may send, matched case-insensitively. `*` and trailing forms like `x-amz-*` are accepted. |
| `expose_headers` | Response headers a script may read. Without `ETag` here, a browser upload cannot see the identifier of the object it just wrote. |
| `max_age` | Seconds the browser may cache the preflight result. Omit it and the browser preflights every request. |

Rules are matched in the order written, and the first admitting the origin, method and announced headers wins. A bucket with no `cors` block refuses every preflight, which is what a bucket reached only by server-side clients wants.

A preflight is answered from these rules alone, before authentication, because a browser cannot sign one. It grants nothing on its own: the request that follows authenticates exactly as any other does. Refused preflights are counted in `s3o_cors_preflight_total{result="rejected"}` - a climbing rejected count with no allowed count means the rules do not cover the origin your application is served from.

`Access-Control-Allow-Credentials` is deliberately not supported. Authentication here travels in SigV4 headers or a presigned query string, never in cookies, so credentialed CORS mode buys nothing and would forbid wildcard origins.

#### Stored form

A bucket's `stored_form` names the layers its new objects are stored with: `compressed`, `encrypted` and `hashed`. A bucket that leaves it out takes the deployment's, which is `compressed` when `compression.enabled` is set, `encrypted` when `encryption.enabled` is set, and `hashed` when `integrity.enabled` is set. A bucket that sets it gets exactly the layers it lists and nothing from the deployment, and an empty list stores its objects with no layer at all.

```yaml
buckets:
  - name: "restic"
    credentials:
      - access_key_id: "AKID_RESTIC"
        secret_access_key: "secret4"
    # restic compresses and encrypts before uploading. Doing either again
    # buys nothing and holds two more copies of every pack in memory.
    stored_form: ["hashed"]

  - name: "traces"
    credentials:
      - access_key_id: "AKID_TEMPO"
        secret_access_key: "secret5"
    stored_form: []
```

`compressed` still declines an object under `compression.min_size` or one that does not reach `compression.min_ratio`, as it does for the deployment. `encrypted` needs the key source an enabled `encryption` block loads, so it is refused while encryption is off; a stored bucket asking for it after encryption is turned off has its writes refused rather than stored as plaintext.

A change applies to new writes only. Objects already stored keep the form they were written in, and the scrubber keeps verifying those that carry a hash. `compress-existing`, `encrypt-existing` and `backfill-checksums` bring existing objects up to their bucket's layers and leave a bucket that does not carry the layer alone; `decompress-existing` and `decrypt-existing` run on every bucket.

#### Replication factor

A bucket's `replication_factor` is how many copies each of its objects is kept at, from 1 to the number of backends. Zero, the default, takes `replication.factor`. Expendable data kept at 1 stores half as much as it would at 2 and stays out of the replicator's work.

```yaml
buckets:
  - name: "traces"
    credentials:
      - access_key_id: "AKID_TEMPO"
        secret_access_key: "secret5"
    replication_factor: 1
```

Unlike the stored form, a change reconciles existing objects: the replicator copies a bucket's objects up to a raised factor, and the over-replication cleaner removes copies past a lowered one, including down to 1. A deployment at `replication.factor: 1` with no bucket setting its own runs neither.

### database

The `driver` field selects between SQLite (embedded, zero-dependency) and PostgreSQL (required for multi-instance deployments). When `driver` is omitted, the orchestrator infers `postgres` if `host` is set, otherwise `sqlite`.

**SQLite (default for single-instance):**

```yaml
database:
  driver: sqlite
  path: "s3-orchestrator.db"     # default: s3-orchestrator.db
```

SQLite requires no external dependencies. The database file is created automatically on first start. Advisory lock-based leader election is replaced by a process-local mutex, so multi-instance deployments are not supported with SQLite.

**PostgreSQL (required for multi-instance):**

```yaml
database:
  driver: postgres
  host: "db.example.com"        # required
  port: 5432                     # default: 5432
  database: "s3orchestrator"     # required
  user: "s3orchestrator"         # required
  password: "${DB_PASSWORD}"
  ssl_mode: "require"            # default: require (use "disable" for local dev)
  max_conns: 50                  # default: 50
  min_conns: 10                  # default: 10
  max_conn_lifetime: "5m"        # default: 5m
```

Pool settings (`max_conns`, `min_conns`, `max_conn_lifetime`) control the pgx connection pool. See [Performance Tuning - Connection Pool Sizing](performance-tuning.md#connection-pool-sizing) for detailed guidance.

### routing_strategy

Controls how the orchestrator selects a backend when writing new objects.

```yaml
routing_strategy: "pack"       # "pack" or "spread" (default: pack)
```

- **pack** (default) - fills the first backend in config order until its quota is full, then overflows to the next. Best for stacking free-tier allocations sequentially.
- **spread** - tries backends least-utilized first, by the ratio `(bytes_used + orphan_bytes + in-flight) / bytes_limit`. Best for distributing storage evenly across backends.

Both strategies respect quota limits and usage limits - full or over-limit backends are always skipped.

### backends

Each backend is an S3-compatible storage service with its own credentials and optional quota.

```yaml
backends:
  - name: "oci"
    endpoint: "https://namespace.compat.objectstorage.us-phoenix-1.oraclecloud.com"
    region: "us-phoenix-1"
    bucket: "my-oci-bucket"
    access_key_id: "${OCI_ACCESS_KEY}"
    secret_access_key: "${OCI_SECRET_KEY}"
    force_path_style: true
    quota_bytes: 21474836480     # 20 GB
```

**Endpoint URLs by provider:**

| Provider | Endpoint format | `force_path_style` |
|----------|----------------|-------------------|
| OCI Object Storage | `https://<namespace>.compat.objectstorage.<region>.oraclecloud.com` | `true` |
| Backblaze B2 | `https://s3.<region>.backblazeb2.com` | `true` |
| AWS S3 | `https://s3.<region>.amazonaws.com` | `false` |
| MinIO | `http://<host>:9000` | `true` |
| Wasabi | `https://s3.<region>.wasabisys.com` | `true` |

**Quota:** Set `quota_bytes` to limit how much data a backend can hold. Set to `0` or omit for unlimited. Quota is tracked in the metadata database and updated atomically with every write/delete. Each multipart part claims room on the upload's backend before its bytes land and is refused with `507 InsufficientStorage` when the backend is full; `CompleteMultipartUpload` needs room for the assembled object while the parts are still stored. Either every backend sets `quota_bytes` or none does - a config that mixes the two is refused at startup - and two or more unlimited backends require `replication.factor` of at least 2.

**Max object size:** Some providers impose per-object size limits (e.g. Supabase rejects uploads over 50 MB with 413 EntityTooLarge). Set `max_object_size` to prevent the orchestrator from routing writes, rebalance moves, or replication copies to a backend when the object exceeds the limit:

```yaml
    max_object_size: 52428800    # 50 MB (0 = unlimited)
```

**Usage limits:** Optional monthly caps on API requests, egress, and ingress per backend:

```yaml
    api_request_limit: 20000     # monthly API calls (0 = unlimited)
    egress_byte_limit: 1073741824  # 1 GB monthly egress (0 = unlimited)
    ingress_byte_limit: 0        # unlimited ingress
```

When a backend exceeds a usage limit, writes overflow to the next eligible backend. Limits reset each month automatically.

**Read cost.** Set `read_cost` on each backend to a non-negative integer that represents its relative egress cost. For example, use `90`, `10`, and `0` for three backends with high, low, and zero egress costs. Lower values are tried first among copies in the same pressure group, and ties keep the metadata lookup order. Backends under pressure are still tried last. A missing value defaults to `0`, so it ties with an explicit `0`. When every backend uses the default, the existing read order is preserved.

With at least one nonzero `read_cost`, normal read failover skips copies on draining backends. If all copies are draining, the request returns `503 Service Unavailable`. Higher-cost copies remain available if a cheaper read fails or exceeds a usage limit. Degraded-mode broadcast keeps its own ordering. Changes to `read_cost` require a restart.

**Request pools:** providers meter operations in classes with separate allowances and disagree about the grouping, so a single `api_request_limit` either wastes the loose classes or blows the strict one. Name the grouping instead:

```yaml
    unmetered: [DeleteObject, DeleteObjects, AbortMultipartUpload]
    request_limits:
      - name: class_a
        operations: [PutObject, CopyObject, ListObjects, ListObjectsV2]
        limit: 5000
      - name: class_b
        operations: [GetObject, HeadObject, GetParts]
        limit: 50000
```

Pools are additive: an operation charges every pool containing it and needs headroom in all of them. `"*"` matches every operation not listed as `unmetered`, and `limit: 0` counts without refusing. `api_request_limit` still works and desugars to one `all` pool over `"*"`; setting both on a backend is rejected. See [backends.md](backends.md) for the full operation vocabulary.

**Usage cycle:** where a backend's monthly usage cycle starts, to match the provider's own reset:

```yaml
    usage_reset_day: 14                         # default: 1; 1 to 28
    usage_reset_timezone: America/Los_Angeles   # default: UTC; IANA zone name
```

The cycle starts at midnight on `usage_reset_day` in `usage_reset_timezone`. Some providers reset on the calendar month in their own zone (GCP rolls over at midnight Pacific); others reset on the day the account or subscription started, which their billing page shows. Usage is recorded in hourly UTC buckets, and a backend's cycle is the sum of its buckets from the cycle's start, so the zone must stay a whole number of hours from UTC all year; a zone such as `Asia/Kolkata` is rejected. Both settings are reloadable, and a change applies to the cycle in progress.

**HTTP transport:** Each backend gets its own connection pool. The defaults suit a proxy serving concurrent client traffic alongside the rebalancer and replicator, but deployments range from a Raspberry Pi to a high-concurrency gateway, so they can be tuned per backend:

```yaml
    http:
      max_idle_conns: 100             # default: 100
      max_idle_conns_per_host: 100    # default: 100
      max_conns_per_host: 200         # default: 200
      response_header_timeout: 30s    # default: 30s
      force_http2: true               # default: true
```

Every field is optional and omitting the block leaves the backend dialled exactly as before. A value of `0` means "use the default" rather than "unlimited"; negative values are rejected at startup.

Set `force_http2: false` to make one backend negotiate HTTP/1.1. HTTP/2 against some proxy and gateway combinations collapses throughput by most of an order of magnitude - one report measured about 10 MiB/s through the orchestrator against about 74 MiB/s direct to the same backend, with HTTP/1.1 restoring 60-80 MiB/s. The interaction has not been isolated to any single component, so this is an escape hatch rather than a fix. It is the targeted form of the process-wide `GODEBUG=http2client=0`: only the backend you set it on is affected, and every other one keeps HTTP/2.

If throughput to one backend is far below what you measure against it directly, this is the first thing to try.

**Unsigned payload:** By default, uploads stream directly to backends without buffering the entire body in memory. The AWS SDK normally buffers the request body to compute a SigV4 payload hash (SHA-256), but the orchestrator uses `UNSIGNED-PAYLOAD` to skip this. Without streaming, large uploads (multipart completion, replication) can cause out-of-memory kills.

For HTTPS endpoints, unsigned payload is enabled by default. For plain HTTP endpoints, it is auto-disabled unless explicitly set - AWS S3 rejects unsigned payloads over HTTP, but most S3-compatible backends (MinIO, R2, etc.) accept them. Set `unsigned_payload: true` on HTTP backends to enable streaming:

```yaml
    unsigned_payload: true   # stream uploads without buffering (auto-enabled for HTTPS)
```

Set `unsigned_payload: false` to force payload hashing and preserve SDK retries
for non-seekable incoming streams. The body is materialized before upload:
up to 32 MiB in memory, larger bodies in a self-unlinking temporary file. Use
`server.spill_dir` or the service's `TMPDIR` to select protected storage with
enough space for concurrent uploads. This is useful for transient backend
`503 SlowDown` responses; a directly streamed unsigned body cannot be rewound
for an SDK retry. Buffering delays the start of the backend upload, while
already-seekable bodies are reused without an extra copy.

Streaming never means an unknown length: every upload declares its size up front, so `Content-Length` is always sent and `Transfer-Encoding: chunked` is never used. That matters because SigV4 signs `content-length`, so a request that streams without it cannot validate - backends that require the header answer `411`, and backends that merely check the signature answer `403 SignatureDoesNotMatch`.

**Disable checksum:** AWS SDK v2 defaults to sending streaming checksums (CRC64NVME) on uploads. Some S3-compatible providers - notably Google Cloud Storage - reject these with `SignatureDoesNotMatch`. Set `disable_checksum: true` on backends that don't support the AWS checksum headers:

```yaml
    disable_checksum: true   # required for GCS HMAC interoperability
```

This sets the SDK's `RequestChecksumCalculation` and `ResponseChecksumValidation` to `WhenRequired`, disabling automatic checksum injection without affecting SigV4 request signing.

**Strip SDK headers:** AWS SDK v2 adds headers (`amz-sdk-invocation-id`, `amz-sdk-request`, `accept-encoding`) and a query parameter (`x-id`) that are included in the SigV4 signed header set. Google Cloud Storage does not include these when verifying the signature, causing `SignatureDoesNotMatch` errors. Set `strip_sdk_headers: true` to remove them before request signing:

```yaml
    strip_sdk_headers: true   # required for GCS HMAC interoperability
```

For GCS backends, you typically need both `disable_checksum: true` and `strip_sdk_headers: true`:

```yaml
  - name: "gcs"
    endpoint: "https://storage.googleapis.com"
    region: "auto"
    bucket: "my-bucket"
    access_key_id: "GOOG..."
    secret_access_key: "..."
    force_path_style: true
    disable_checksum: true
    strip_sdk_headers: true
```

**Credential source:** `credential_source` selects how the orchestrator obtains credentials for the backend. Default is `static`, which uses the `access_key_id` / `secret_access_key` fields above. Set to `default_chain` to delegate to the AWS SDK's default credential chain (env vars, EC2 IMDS, SSO, `~/.aws/credentials`, STS assume-role). When `default_chain` is set, the two key fields must be omitted - leaving stale keys behind is rejected at validation so they cannot silently shadow the SDK-resolved credentials.

Use `default_chain` when:

- The orchestrator runs on an EC2 instance with an IAM role attached (IMDS-vended credentials rotate every ~6 hours and cannot be tracked by YAML).
- Local development uses SSO (`aws sso login`) instead of long-lived keys.
- You want the SDK to resolve credentials via STS assume-role chains.

```yaml
  - name: "aws-prod"
    endpoint: "https://s3.amazonaws.com"
    region: "us-east-1"
    bucket: "my-prod-bucket"
    credential_source: "default_chain"
    # access_key_id / secret_access_key intentionally omitted
```

Note: the config loader already expands `${ENV_VAR}` references at load time, so `access_key_id: ${AWS_ACCESS_KEY_ID}` covers the env-var case under `credential_source: static`. Use `default_chain` for credential sources the loader cannot reach (IMDS, SSO, STS) and for cases where refresh matters.

### telemetry

```yaml
telemetry:
  metrics:
    enabled: true
    path: "/metrics"             # default: /metrics
    # listen: "127.0.0.1:9091"  # serve on separate address (keeps /metrics off the public port)
    # require_listener: true    # default; fail startup if that address cannot be bound
    # pprof: false              # default; mount /debug/pprof/* on the `listen` address
  tracing:
    enabled: false
    endpoint: "localhost:4317"   # OTLP gRPC endpoint
    insecure: true               # no TLS to collector
    sample_rate: 1.0             # fraction of requests that generate traces (use 0.01-0.1 in production)
```

Metrics are served on the same port as the S3 API unless `listen` is set. `pprof` mounts the Go profiling endpoints on that separate listener only, never on the S3 port; it is off by default. Tracing exports spans via gRPC OTLP (e.g., to Tempo or Jaeger); `endpoint` is required when tracing is enabled, and `sample_rate` defaults to 1.0.

**`require_listener`** decides what happens when a configured `listen` address cannot be bound - a port conflict, a permission problem, an address that does not exist on the host. It defaults to `true`: startup fails and says why.

That default is deliberate. The alternative is an orchestrator that serves S3 traffic and reports itself healthy while Prometheus receives nothing, which looks correct from every angle except a graph nobody is watching yet. Both sockets are bound before the process reports ready, so the conflict surfaces as a startup error rather than after the load balancer has been told to send traffic.

Set it to `false` for development or embedded use, where the port may well be taken and best-effort metrics are fine. Startup then proceeds with a warning naming the address that failed. The setting only applies to a separate `listen` address; metrics served inline share the main socket and have nothing of their own to fail.

A metrics listener that dies *after* startup also stops the process, for the same reason.

**Production sample rate guidance:** A `sample_rate` of 1.0 traces every request, which is appropriate for development and low-traffic deployments. For production workloads above ~100 RPS, reduce to 0.01-0.1 to avoid overwhelming the trace backend with storage, network, and CPU overhead. Metrics and logs are unaffected by sample rate.

### circuit_breaker

The circuit breaker is always active. These settings tune its sensitivity.

```yaml
circuit_breaker:
  failure_threshold: 3           # consecutive DB failures before opening (default: 3)
  open_timeout: "15s"            # interval between recovery pings while open (default: 15s)
  cache_ttl: "60s"               # key->backend cache TTL during degraded reads (default: 60s)
  degraded_reads_enabled: true   # serve reads from backends while the DB is down (default: true)
  parallel_broadcast: false      # fan-out reads to all backends in parallel (default: false)
  degraded_broadcast_parallelism: 0 # cap concurrent probes during parallel broadcast; 0 = no cap (default: 0)
```

Set `degraded_reads_enabled: false` to fail reads with `503` during a database outage instead of broadcasting to the backends. That trades availability for cost and blast radius: a broadcast spends one API call per backend per read, so a long outage under read load can burn a metered backend's monthly allowance before anyone notices.

Only failures that say the database cannot serve count toward `failure_threshold`: a broken or refused connection, and the PostgreSQL errors or SQLite result codes for an unreachable server, refused credentials, exhausted resources, shutdown, or a file that cannot be read or written. An error about one request - a duplicate key, a serialization conflict, a constraint violation, a cancelled statement - does not, and neither does a client hanging up mid-request.

When the database is unreachable, the orchestrator enters degraded mode: reads broadcast to all backends (with caching), writes return `503`. While the circuit is open, every query is refused without reaching the database, and the breaker watchdog pings the database every `open_timeout`; the circuit closes as soon as a ping succeeds, without waiting for client traffic.

Each write stores its bytes at `<key>!<id>`, and only the database records the id. A degraded read therefore lists each backend it tries, starting at the object key, and reads the most recently modified of the bare key and its `!<id>` copies. It then reads that copy's first bytes, and for a compressed copy its tail, to learn how it is stored, the same way import does: a compressed copy is decoded and an encrypted one returns `503`. That is one extra list call and one small ranged read per backend per read, plus one more for a compressed copy, counted against usage limits like any other.

The newest copy is not always the committed one. An upload whose commit failed leaves its bytes until the pending reaper resolves it, and a deleted object whose backend delete failed stays on the backend until the cleanup worker's retry succeeds. A degraded read can serve either in that window.

By default, degraded reads try each backend sequentially. When `parallel_broadcast` is enabled, all backends are tried concurrently and the first success wins - reducing worst-case read latency from `N * backend_timeout` to roughly the fastest backend's response time. Enable this if read latency during outages is critical, but note that each parallel broadcast sends API requests to all backends simultaneously, which counts against monthly usage limits.

For fleets with many configured backends, set `degraded_broadcast_parallelism` to cap how many backends are probed at once. With a positive value, probes run as a rolling window: the first N launch immediately and each failure replenishes the slot with the next pending backend, so at most N goroutines (and at most N concurrent backend API calls / TLS handshakes) are in flight at any time. The default of `0` means fan out to every backend at once.

`backend_timeout` also bounds the cleanup of losing probes after a winner is declared or the client goes away, so a backend that hangs instead of honouring cancellation cannot strand a goroutine. The `s3o_degraded_broadcast_drain_timeout_total` metric increments whenever that bound is hit, surfacing a misbehaving backend.

The other defaults are sensible for most deployments. Increase `cache_ttl` if you have many read-heavy clients and want fewer backend round-trips during outages.

### backend_circuit_breaker

Per-backend circuit breakers isolate failures at the individual backend level, and within a backend at the level of each call. Each backend has a backend breaker and one breaker per call (`PutObject`, `GetObject`, `HeadObject`, `DeleteObject`, `DeleteObjects`, `CopyObject`, `ListObjects`):

- **Backend breaker.** Counts failures that say the whole backend is broken: no HTTP response at all (connection refused, DNS, TLS, timeout at the transport) or a `401`. Once it opens, no call reaches the backend. A `HeadBucket` check tests recovery, and every call comes back with it.
- **Call breakers.** Each counts the backend's refusals of its own call: a `403`, a `429` or a `5xx`. A provider that refuses only some calls - downloads over a monthly download quota, for example - loses only those, and keeps serving deletes and listings. A backend refusing either uploads or downloads gets no new objects, replicas or moves: a copy that cannot be read back would leave the object unreadable. Each call breaker tests recovery by repeating its own call.

A breaker opens after `failure_threshold` consecutive failures. After the timeout elapses its check runs, backing off up to 5 minutes between checks while it fails. Disabled by default.

The checks for GET and HEAD retry the last key the backend refused; a `404` there counts as recovered, since the key may have been deleted meanwhile. The checks for listing, the deletes, PUT and copy use one reserved key, `.s3o-probe`, at the root of the backend's bucket: they list it, delete it, and write it as an empty object, overwriting it in place. No client object can have that key, since every object is stored under its bucket's name and a bucket name cannot start with a dot. The orchestrator never lists it back, so reconcile and sync neither import it nor charge it to quota. It appears only in a backend whose write or copy breaker has opened, and it can be deleted at any time.

```yaml
backend_circuit_breaker:
  enabled: true
  failure_threshold: 5             # consecutive failures before opening (default: 5)
  open_timeout: "5m"               # delay before probing recovery (default: 5m)
```

Unlike the database circuit breaker, which triggers degraded mode for the entire system, backend circuit breakers affect only the individual backend. Reads fall back to other replicas, and writes route to other backends with available quota. The breakers trip purely on organic traffic failures; the only extra API calls are the checks while a breaker is open, each charged as the operation it makes against the backend's usage limits.

The `s3o_circuit_breaker_state{name="<backend>"}` metric reports a backend as open (1) while any of its calls is not served and closed (0) once every call is. Alert on `> 0` for individual backends to detect credential or provider issues; the breaker log lines name which call opened (`breaker_name` is `<backend>/<call>` for a call breaker). Requires a restart to change (not hot-reloadable).

### backend_pressure

A backend that is up but slow never trips a breaker, since nothing fails. Pressure catches it: a backend whose calls have slowed against its own normal speed is tried after the others. Reads try its copy last and writes prefer the other targets, falling back to it only when none of them has room. It is never refused, so an object whose only copy is there still reads. On by default.

Each instance times the calls whose length does not depend on the object's size - HEAD, a GET until its response arrives, and a DELETE - and keeps, per backend, the share of calls slower than `slow_factor` times the backend's baseline and the share ended by `server.backend_timeout`. A call the client ended is not counted. The shares are kept over 10, 60 and 300 seconds, and the 60-second window decides:

- **slow:** at least `slow_share` of the window's calls were slow.
- **timeouts:** at least `timeout_share` of them hit the backend timeout.

A reason holds until its share falls below half its threshold, and a backend with fewer than `min_calls` calls in the window is under no pressure, so one that stops being called is tried normally again. The baseline is the geometric mean of the backend's call times over about an hour, and it takes no calls in while the backend is under pressure, so a long slowdown never becomes its normal. A backend that is slow from the moment the process starts makes that its baseline, and only the timeout reason can catch it.

```yaml
backend_pressure:
  enabled: true                    # default: true
  slow_factor: 3                   # a call over this many times the baseline is slow (default: 3)
  slow_share: 0.25                 # share of slow calls that puts a backend under pressure (default: 0.25)
  timeout_share: 0.05              # share of backend-timeout hits that does (default: 0.05)
  min_calls: 20                    # fewest calls in the window it is judged on (default: 20)
```

The judgement runs every 2 seconds on every instance and needs no lock or Redis: each instance judges from its own calls. The status endpoint and the TUI report each backend's reasons, shares and baseline, the `s3o_backend_pressure`, `s3o_backend_pressured` and `s3o_backend_latency_baseline_seconds` metrics carry them, and `backend.pressure.demoted` and `backend.pressure.restored` [notifications](notifications.md) fire as a backend comes under pressure and leaves it. Hot-reloadable.

### rebalance

Moves objects between backends to optimize storage distribution. Disabled by default - enabling it will generate egress/ingress traffic on your backends.

```yaml
rebalance:
  enabled: true
  strategy: "pack"               # "pack" or "spread" (default: pack)
  interval: "6h"                 # default: 6h
  batch_size: 100                # objects per run (default: 100)
  threshold: 0.1                 # min utilization spread to trigger (default: 0.1)
  concurrency: 5                 # parallel moves per run (default: 5)
```

- **pack** - fills backends in config order, consolidating free space onto the last backend. Good for maximizing free-tier allocations.
- **spread** - equalizes utilization ratios across all backends. Good for distributing load.

Object moves run concurrently within each batch, bounded by `concurrency`. Increase for faster rebalancing; decrease to reduce backend load.

### replication

Creates additional copies of objects on different backends for redundancy.

```yaml
replication:
  factor: 2                      # copies per object (default: 1 = no replication)
  worker_interval: "5m"          # replication cycle (default: 5m)
  batch_size: 50                 # objects per cycle (default: 50)
  concurrency: 5                 # parallel object replications per cycle (default: 5)
  unhealthy_threshold: "10m"     # grace period before replacing copies on backends refusing reads (default: 10m)
```

The replication factor must be `<= number of backends`. A bucket can keep its objects at a factor of its own with [`replication_factor`](#replication-factor). The worker runs while the factor is above 1 or any bucket sets one of its own, once at startup to catch up on any pending replicas and then at the configured interval. Reads automatically fail over to replicas if the primary copy is unavailable.

Replication is **asynchronous by default** - writes go to a single backend and the replicator creates additional copies in the background. When a client overwrites an existing key, all old copies (including replicas) are removed and a single new copy is written. The replication factor drops to 1 until the next replicator cycle creates the additional copies. If the single backend holding the new copy fails before replication runs, the new version of the object is at risk. For most workloads this window (up to `worker_interval`) is acceptable. Lowering `worker_interval` reduces the exposure at the cost of more frequent DB queries and backend I/O.

[`write_path.parallel_copies`](#write_pathparallel_copies) changes that: the write places its own copies and the replicator is left with repair, which narrows the window from a worker interval to the length of one upload.

**Health-aware replication:** When backend circuit breakers are enabled, the replicator watches which backends serve reads. If a backend has refused reads for longer than `unhealthy_threshold` - because it is unreachable, or because its GET breaker is open - copies on that backend are treated as unavailable and replacement copies are created on backends serving reads. This prevents sustained outages from silently reducing redundancy. A backend refusing only other calls keeps its copies counted. The threshold prevents churn during brief transient failures.

### write_path.parallel_copies

Places an object's copies during the write instead of leaving every copy after the first to the replicator.

```yaml
write_path:
  parallel_copies:
    enabled: false               # place further copies during the write (default: false)
    count: 2                     # copies per write (default: replication.factor)
    max_in_flight: 256           # writes whose copies may outlive their response (default: server.max_concurrent_writes)
```

The replicator makes a copy by reading the object back off a backend that holds it and writing it elsewhere, which costs a full GET plus that backend's egress. A write already has the bytes, so placing the copy itself costs one more upload and no read at all. A write places `count` copies or its bucket's factor, whichever is fewer, since copies past the factor would be removed by the over-replication cleaner about as fast as writes could create them; a bucket at factor `1` places one.

The tradeoff is shape rather than total. Total work goes down, but the extra copy's bytes are sent at write time instead of spread across replicator cycles, so a deployment whose uplink is the bottleneck can see PUT throughput fall even as its backend bill does. Measure before leaving it on.

**What a write does.** It claims the top `count` eligible backends, each with its own pending intent, and uploads to all of them at once from one materialized body. The client is answered as soon as the first copy is committed, because waiting for the slowest backend would put it on the critical path of every write. Copies still uploading at that point carry on and commit themselves as they finish.

Partial success is not failure, exactly as it is today with one copy: a backend that declines the claim means fewer copies, an upload that fails leaves its intent for the reaper, and the write fails only when no copy lands. Whatever the write does not place is a shortfall the replicator fills on its next pass.

**The ceiling, and what happens at it.** The copies still uploading when the client is answered belong to no request, so they are tracked in a registry `max_in_flight` bounds. It is a ceiling for a backend that has gone slow rather than a queue: a write that finds it full places one copy and leaves the rest to the replicator, which costs exactly the read-back this feature exists to avoid. The default follows the write pool admission sets up: `server.max_concurrent_writes`, else `max_concurrent_requests`, else 1000, which a fleet keeping up never approaches - the steady state is roughly your write rate times how long one copy takes, so a handful.

Two metrics make it visible. `s3o_detached_uploads_depth` is the copies still uploading right now, and a rising floor there is a backend falling behind without failing. `s3o_replication_write_fanout_skipped_total` counts the writes that hit the ceiling and fell back, so a non-zero rate means either the ceiling is too low for your write rate or one backend needs attention.

**Shutdown.** A graceful shutdown waits for those copies after it has drained HTTP, for up to 30 seconds, before continuing teardown. Anything still running at that point is left exactly as a kill would leave it: the intents stay and the pending reaper resolves them on a later tick, so the drain shortens the common case rather than being what makes the write path safe.

**Overwrites racing their own copies.** An upload that outlives the response can also outlive a later overwrite of the same key. A copy that finishes after a newer write has taken the key is a copy of the replaced object, so it is discarded and the copy rebuilt by replication from one the client was told about. Every write stores its bytes at a path of its own, so the discard deletes only that copy's bytes and never the newer write's copy on the same backend. `s3o_replication_write_copies_total{outcome="untrusted"}` counts these; a sustained rate means clients are overwriting keys faster than copies finish, and each one costs a rebuild.

**Single-object PUT only.** Multipart uploads stay on write-one-then-replicate.

### Cleanup Queue

The cleanup queue is always active. Tunables:

```yaml
cleanup_queue:
  concurrency: 10                # parallel cleanup deletions per tick (default: 10)
  claim_grace_period: 5m         # reclaim stale per-row claims older than this (default: 5m)
  multipart_stale_timeout: 24h   # abort multipart uploads older than this (default: 24h)
```

`multipart_stale_timeout` is consumed by the hourly `CleanupStaleMultipartUploads` sweep - uploads that have been open longer than this are aborted, their parts deleted from the backend, and the multipart rows removed. The default 24h matches the AWS S3 SDK's default abort behavior; lower it on backends with tight free-tier headroom to recover quota faster.

Every transaction that stops recording bytes (a delete, an overwrite, a move removing its source, an integrity failure, over-replication removal, a multipart abort or completion, a discarded intent, a refused placement) queues their deletion as `cleanup_queue` rows in the same transaction, already claimed by the instance running it. After the commit that instance deletes the bytes right away and settles each row: retired when the delete succeeds or returns 404, retried with backoff when it fails.

Each row carries the bytes' `size_bytes`. A backend's orphan bytes are the sum of `size_bytes` over its `cleanup_queue` and `cleanup_dlq` rows, computed by the `backend_capacity` view, so write admission and replica target selection account for space that is not yet released. Nothing maintains a counter.

**Per-row claim pattern.** Every row carries `claimed_at` and `claimed_by` columns. A row queued by a transaction is claimed by that instance from the start. When a worker tick fetches a batch it stamps each row with the current instance's identifier and timestamp, gated by `FOR UPDATE SKIP LOCKED` (Postgres) or SQLite's single-writer serialisation, so two instances ticking concurrently always see disjoint row sets. `claim_grace_period` (default 5m) is how old a claim must be before the worker reclaims it, so a process that died before settling its rows does not leave them stuck; reclaims emit `s3o_cleanup_queue_stale_claims_recovered_total` and a `cleanup_queue.claim_recovered` audit event. Set it above the longest a single settle can take.

The background worker runs every minute and retries with exponential backoff (1 minute to 24 hours). Every settle write matches the claim the row was read under, so a row another instance reclaimed after the grace period is left to its new holder. Scheduling a retry clears the row's claim so it is immediately re-eligible for the next tick. After 10 failed attempts, the row is graduated to the `cleanup_dlq` table by `MoveCleanupToDLQ`, one statement that deletes the queue row and inserts it into `cleanup_dlq`. The bytes are still on disk, so they stay counted as orphan bytes while the DLQ row exists. The DLQ entry retains the full row payload (key, storage key, backend, size, reason, last_error) plus an `original_id` correlation column so an operator can find the original queue entry.

**Monitoring:**

- `s3o_cleanup_queue_depth` staying elevated - orphaned objects are accumulating in the active queue. The gauge briefly includes rows the request path is settling.
- `s3o_cleanup_queue_enqueued_total{reason}` - every row queued for deletion, by reason. It tracks the delete and overwrite rate.
- `s3o_cleanup_queue_processed_total{status}` - rows settled, on the request path and by the worker.
- `s3o_cleanup_queue_processed_total{status="exhausted"}` - counter increments each time an item exhausts retries.
- `s3o_cleanup_queue_processed_total{status="success_absent"}` - counter increments each time a backend DELETE returned 404 and the row was dropped as idempotent success (the backend already agrees the object is gone). A sustained rate here is benign and just means upstream PUTs are silently failing somewhere; spikes are worth correlating with backend health.
- `s3o_cleanup_queue_processed_total{status="claim_lost"}` - rows another instance took over before this one settled them. Every settle write matches the claim the row was read under, so the new holder settles the row and this one leaves it alone. A sustained rate means settles take longer than `claim_grace_period`.
- `s3o_cleanup_queue_stale_claims_recovered_total{backend}` - non-zero rate means a process died before settling its rows or the grace period is too short for realistic worst-case processing time.
- `s3o_cleanup_dlq_depth > 0` - the DLQ holds at least one unrecoverable orphan; alerting here gives operators a direct signal instead of a counter delta.
- `s3o_cleanup_dlq_enqueued_total{backend}` - rate of graduations per backend; a single backend dominating means that backend's delete path is broken.
- `s3o_quota_orphan_bytes` - elevated values mean backends have significant physically unreleased space (DLQ entries are the long-tail contributors).

**Manual cleanup:** Inspect DLQ entries and resolve them deliberately. The bytes are still on the backend, so the workflow is *delete the object out-of-band, then write off the row*. Removing the row releases its bytes from the backend's orphan bytes:

```sql
-- View unrecoverable orphans needing manual intervention
SELECT id, original_id, backend_name, object_key, storage_key, reason, attempts,
       size_bytes, first_enqueued_at, moved_at, last_error
FROM cleanup_dlq
ORDER BY moved_at;

-- After confirming the object is gone (manual S3 delete, reconciler sweep, etc.):
DELETE FROM cleanup_dlq WHERE id = 42;

-- Or, to push a DLQ entry back through automatic retry (e.g. after fixing the backend):
INSERT INTO cleanup_queue (backend_name, object_key, storage_key, reason, size_bytes, next_retry, attempts, last_error)
SELECT backend_name, object_key, storage_key, reason, size_bytes, NOW(), 0, last_error
  FROM cleanup_dlq WHERE id = 42;
DELETE FROM cleanup_dlq WHERE id = 42;
```

### write_path

Every write claims its target by inserting a row into `pending_objects` *before* its bytes land, and the transaction that records the copy deletes that row. That covers client PUTs and their extra copies, replicas, drain and rebalance moves, the rewrite passes and multipart parts. The insert admits the bytes against the backend's room, and a crash between the upload and the commit leaves a recoverable intent the background reaper can resolve. Intents cannot be turned off.

```yaml
write_path:
  pending_pattern:       # the pattern is always on; only the reaper is tunable
    reaper_tick: 1m      # how often PendingReaper sweeps unresolved intents (default: 1m)
    min_age: 5m          # only intents older than this are eligible (default: 5m) - avoids racing in-flight PUTs
    batch_size: 50       # rows claimed per tick (default: 50)
  multipart:
    enforce_min_part_size: true  # require every part but the last to be >= 5 MiB (default: true)
```

**`multipart.enforce_min_part_size`** is the one S3 multipart invariant that is optional. Part-number range, ordering, duplicate and ETag checks are always enforced; the 5 MiB floor is not, because a deployment with existing writers that split more finely than S3 allows needs it off to accept their manifests. Leave it on unless you have such a writer.

**How recovery works.** On every tick the `PendingReaper` worker (`internal/worker/pending.go`) claims a batch of `pending_objects` rows older than `min_age`, HEADs the backend at the recorded key, and resolves each one:

- **HEAD 200** -> the backend received the bytes. Promote the intent to a committed `object_locations` row (`pending_reaper.promoted` audit event).
- **HEAD 404** -> the backend never received the bytes. Drop the intent (`pending_reaper.dropped` audit event). No orphan exists.
- **Non-404 HEAD error** -> leave the intent for the next tick. A sustained backend reachability problem here surfaces as `s3o_pending_intents_resolved_total{status="ambiguous"}`.
- **A later write for the same key already committed** -> drop the intent as superseded and queue its bytes for deletion under reason `superseded_intent` (`pending_reaper.superseded`).
- **A companion intent** (an extra PUT copy, a replica, a move, a rewrite or a multipart part) is never promoted. It is kept when a recorded copy sits at its path (`pending_reaper.companion_kept`); otherwise its bytes are queued for deletion under reason `companion_discarded` (`pending_reaper.companion_discarded`).

**Why `min_age` matters.** The reaper must not race the foreground write path; if `min_age` is too short the reaper can interrogate an intent whose backend PUT is still in flight and either prematurely commit it or churn `ambiguous` resolutions. The 5-minute default is generous; lower it only if you have measured the p99 PUT duration and accept the operational tradeoff.

**Monitoring:**

- `s3o_pending_intents_enqueued_total` - intents inserted, by every write that claims a target: PUTs, extra copies, replicas, moves, rewrites and parts.
- `s3o_pending_intents_resolved_total{status}` - `committed` is the happy path (synchronous commit succeeded); `promoted`, `dropped`, `superseded`, `companion_kept` and `companion_discarded` are reaper resolutions; `ambiguous` is the alert.
- `s3o_pending_intents_depth` - gauge of unresolved intents. Alert when consistently above `batch_size` - the reaper is not keeping up (raise `batch_size`, lower `reaper_tick`, or add concurrency).
- Audit events: `pending_reaper.promoted` / `pending_reaper.dropped` / `pending_reaper.superseded` / `pending_reaper.companion_kept` / `pending_reaper.companion_discarded`.

### rate_limit

Per-IP token bucket rate limiting. When enabled, rate limiting applies to both the S3 proxy and the admin API. Requests exceeding the limit receive `429 SlowDown`.

```yaml
rate_limit:
  enabled: true
  requests_per_sec: 100          # token refill rate (default: 100)
  burst: 200                     # max burst size (default: 200)
  cleanup_interval: "1m"         # stale entry eviction interval (default: 1m)
  cleanup_max_age: "5m"          # evict entries not seen within this window (default: 5m)
  trusted_proxies:               # CIDRs whose X-Forwarded-For is trusted
    - "10.0.0.0/8"
    - "172.16.0.0/12"
```

A background goroutine evicts per-IP entries not seen within `cleanup_max_age` every `cleanup_interval`. Under high source-IP cardinality (e.g., DDoS), the map can hold up to `cleanup_max_age` worth of unique IPs - tune both values down if memory pressure is a concern.

When `trusted_proxies` is configured, the orchestrator extracts the real client IP from the `X-Forwarded-For` header using rightmost-untrusted extraction: it walks the XFF chain from right to left, skipping addresses within trusted CIDRs, and uses the first untrusted address for rate limiting. If the direct peer is not in a trusted CIDR, `X-Forwarded-For` is ignored entirely to prevent spoofing. Without `trusted_proxies`, the direct connection IP is always used.

> **Multi-instance note:** Rate limits are enforced per-instance. Behind a load balancer with round-robin routing, the effective rate for a given client is `requests_per_sec * instance_count`. Divide your desired aggregate rate by the number of API instances when configuring.

### auth

The keypair a deployment administers itself with. It is an ordinary credential resolving to an ordinary user; what makes it root is that the user holds every permission on every resource, not a branch in the request path.

```yaml
auth:
  root:
    access_key_id: "${ROOT_ACCESS_KEY_ID}"
    secret_access_key: "${ROOT_SECRET_ACCESS_KEY}"
```

Generate the pair the same way as a bucket credential:

```bash
echo "Access key: AKIA$(openssl rand -hex 8 | tr '[:lower:]' '[:upper:]')"
echo "Secret key: $(openssl rand -base64 30)"
```

It signs admin API requests, logs into the dashboard, and reaches every bucket the deployment declares. Both halves are required together: declaring one alone is rejected at startup rather than treated as a partial configuration.

Declaring it is optional. A deployment that administers itself through credentials its store already holds can leave the stanza out and run as a pure S3 endpoint. Enabling the dashboard requires it, because a deployment with no credential at all would have nothing able to log in and create the first user.

Once the store holds an administering credential, narrow the root credential's use to break-glass by [granting an operator](cli.md#bucket-user-credential-and-grant) only the control-plane permissions their job needs.

### ui

Built-in web dashboard for operational visibility and management. Disabled by default. Logging in means presenting a credential the deployment holds - the root keypair, or any provisioned one - and the session that follows carries the user that credential proved. Sessions are HMAC-signed cookies with a 24-hour TTL.

```yaml
ui:
  enabled: true
  path: "/ui"                            # URL prefix (default: /ui)
  session_secret: "${UI_SESSION_SECRET}" # required - HMAC key for session cookies
  force_secure_cookies: true             # always set Secure flag on cookies (for behind TLS proxy)
```

`session_secret` is required when `enabled` is `true`, and so is [`auth.root`](#auth): a deployment with no credential at all would have nothing able to log in.

**Session secret:** Session keys are derived deterministically from `session_secret` using HMAC-SHA256, so sessions survive restarts. For multi-instance deployments behind a load balancer, all instances sharing the same `session_secret` will accept each other's sessions. Generate a value with:

```bash
openssl rand -hex 32
```

`session_secret` is independent of any credential - rotating a keypair does not invalidate active sessions, and vice versa.

When enabled, the dashboard is served at `{path}/` on the same port as the S3 API. All dashboard responses include security headers (`X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: strict-origin-when-cross-origin`, `Content-Security-Policy`). Unauthenticated requests are redirected to the login page (HTML) or receive `401` (API).

### usage_flush

Controls how often usage counters are flushed to the database. When adaptive flushing is enabled, the interval shortens automatically when any backend approaches a usage limit, improving enforcement accuracy.

```yaml
usage_flush:
  interval: "30s"            # base flush interval (default: 30s)
  adaptive_enabled: true     # shorten interval when near limits (default: false)
  adaptive_threshold: 0.8    # usage ratio to trigger fast flush (default: 0.8)
  fast_interval: "5s"        # interval when near limits (default: 5s)
```

- `interval` - how often counters are flushed under normal conditions. Lower values reduce staleness but increase database writes.
- `adaptive_enabled` - when `true`, the flush interval drops to `fast_interval` whenever any backend's effective usage exceeds `adaptive_threshold` of its configured limit.
- `adaptive_threshold` - the ratio (0-1 exclusive) at which fast flushing kicks in. At `0.8`, a backend at 80% of any usage limit triggers the fast interval.
- `fast_interval` - must be less than `interval`. Used when adaptive flushing detects a backend near its limits.

> **Multi-instance note:** Without Redis, each instance accumulates usage counters in memory between flushes. With N instances, the enforcement margin near limits is up to `N * interval` worth of unaccounted operations. Adaptive flushing reduces this near limits but doesn't eliminate it. For tighter enforcement, configure [Redis shared counters](#redis) to eliminate the cross-instance blind spot entirely, or reduce `interval` and run fewer API instances.

### redis

Optional shared usage counters for multi-instance deployments. When configured, all instances share usage counters via Redis instead of tracking them independently in memory. This eliminates the cross-instance blind spot between PostgreSQL flushes.

```yaml
redis:
  address: "redis.example.com:6379"  # host:port (required when section is present)
  password: "${REDIS_PASSWORD}"       # AUTH password (omit for no auth)
  db: 0                               # Redis database number (default: 0)
  tls: false                          # enable TLS (default: false)
  key_prefix: "s3orch"                # namespace for multi-tenant Redis (default: s3orch)
  failure_threshold: 3                # consecutive failures before local fallback (default: 3)
  open_timeout: "15s"                 # delay before probing Redis recovery (default: 15s)
```

- `address` - required when the `redis` section is present. The orchestrator PINGs Redis on startup; if it is unreachable, the breaker opens and the instance starts on local counters.
- `key_prefix` - namespaces all Redis keys. Use different prefixes if multiple orchestrator deployments share one Redis instance.
- `failure_threshold` and `open_timeout` - control the circuit breaker that falls back to local counters when Redis is unavailable.

Every instance runs the usage flush without a lock. Shared counters are staged under a flush id before they are written, and the database records the id with the deltas, so a batch two instances both find is applied once. Charges kept in local counters during a Redis outage are flushed by the instance that holds them.

While the breaker is open, the circuit breaker watchdog PINGs Redis once `open_timeout` has passed and again every `open_timeout` after that, and recloses the breaker when Redis answers. The breaker recovery is clean: the failure counter is zeroed so the system tolerates the configured `failure_threshold` of new transient errors before tripping again. No process restart is required after a Redis outage.

Redis is not reloadable - changing Redis settings requires a restart.

### lifecycle

Automatically deletes objects matching a rule's filter whose age exceeds the configured expiration. Useful for temporary uploads, staging artifacts, or anything with a known retention period.

```yaml
lifecycle:
  rules:
    - prefix: "tmp/"
      expiration_days: 7
    - prefix: "logs/"
      tags:
        env: staging
      expiration_days: 7
    - tags:
        scratch: "true"
      expiration_days: 1
```

- `prefix` - key prefix to match.
- `tags` - [tags](tagging.md) the object must carry, as key/value pairs. Every one must match, so a rule with a prefix and tags selects their intersection.
- `expiration_days` - delete objects older than this many days (required, must be > 0).
- At least one of `prefix` or `tags` is required; a rule with neither would expire the whole namespace and is refused at startup.
- Two rules may share a prefix when their tags differ. Two rules with the same filter are refused as a duplicate.
- The cutoff is measured from the object's creation time, not from when a tag was applied, so tagging an object older than the window makes it eligible immediately. See [Cleanup and lifecycle](cleanup-and-lifecycle.md#age-is-measured-from-object-creation).
- Omit the `lifecycle` section or leave `rules` empty to disable lifecycle entirely.
- Rules are evaluated every hour by a background worker with an advisory lock. `lifecycle.batch_size` (default 100) sets how many objects each database query fetches.
- Deletions go through the standard `DeleteObject` path - all copies removed, quotas decremented, and the bytes queued in the cleanup queue and deleted after the commit.
- Hot-reloadable via `SIGHUP`.

### encryption

Server-side envelope encryption with chunked AES-256-GCM. When enabled, the key source is loaded and every bucket without a [stored form](#stored-form) of its own encrypts its new objects before they are stored on backends; reads decrypt transparently. Exactly one key source is required.

```yaml
encryption:
  enabled: true
  chunk_size: 65536                    # default: 64KB (range: 4KB-1MB, must be power of 2)
  master_key: "${ENCRYPTION_KEY}"      # base64-encoded 256-bit key
```

**Generating a master key:**

```bash
openssl rand -base64 32
```

**Key source options** - exactly one of the following must be set:

| Source | Config field | When to use |
|--------|-------------|-------------|
| Inline | `master_key` | Base64-encoded 256-bit key in config or env var. Simplest option. |
| File | `master_key_file` | Path to a file containing exactly 32 raw bytes. Good for bare-metal with config management. |
| Vault Transit | `vault` | Delegate key wrapping/unwrapping to HashiCorp Vault. Best for production with HSM-backed key management. |

**Vault Transit configuration:**

```yaml
encryption:
  enabled: true
  vault:
    address: "http://vault.service.consul:8200"
    token: "${VAULT_TOKEN}"   # or token_file: "/secrets/vault_token", re-read on each renewal tick
    key_name: "s3-orchestrator"
    mount_path: "transit"     # default: transit
    ca_cert: "/etc/ssl/vault-ca.pem"    # optional; PEM CA bundle for verifying Vault's TLS
    renew_interval: "5m"      # how often the token is renewed / re-read (default: 5m)
```

The Vault Transit engine handles wrapping and unwrapping DEKs - the orchestrator never sees the master key material. The `key_name` must reference an existing key in the Transit engine.

Set `ca_cert` when Vault presents a certificate signed by a private CA; without it the system trust store is used. `token` and `token_file` are mutually exclusive, and exactly one is required. `token_file` suits Nomad or Kubernetes workload identity, where the token is rotated on disk by the platform: it is re-read on every `renew_interval` tick rather than only at startup.

**Key rotation support:**

When rotating to a new master key, move the old key to `previous_keys`, or its file to `previous_key_files`, so existing objects can still be decrypted:

```yaml
encryption:
  enabled: true
  master_key: "${NEW_ENCRYPTION_KEY}"         # new primary key
  previous_keys:
    - "${OLD_ENCRYPTION_KEY}"                 # old key, kept for unwrapping
  previous_key_files:
    - /etc/s3-orchestrator/old.key            # old key from a file, 32 raw bytes
```

After updating the config, call the `rotate-encryption-key` admin API with `all_stale` to re-wrap every DEK under the new key. See [Rotating encryption keys](operations.md#rotating-encryption-keys).

**Important notes:**
- Encryption is **not reloadable** - changing encryption settings requires a restart.
- `chunk_size` applies to newly written objects only. Each object records the size it was written with, so existing objects stay readable after it changes.
- Encrypted objects are slightly larger than their plaintext (header + per-chunk overhead). The exact overhead is: 32 bytes (header) + 28 bytes per chunk (nonce + auth tag).

### compression

At-rest compression. When enabled, every bucket without a [stored form](#stored-form) of its own stores its new objects on backends as chunked zstd, served back as the bytes the client wrote: sizes, ETags and content hashes stay those of the logical object. A bucket naming `compressed` in its stored form compresses whether or not this is enabled, and the settings below apply to it either way.

Every read, write, worker and recovery path honours this. It stays off by default, and enabling it affects new writes; `s3-orchestrator admin compress-existing` rewrites objects already stored.

```yaml
compression:
  enabled: true
  level: "default"             # fastest, default, better, or best
  chunk_size: 1048576          # default: 1MB (range: 16KB-64MB)
  min_size: 4096               # objects smaller than this are stored uncompressed
  min_ratio: 0.95              # encoded objects above this fraction of the original are discarded
```

**Why the level is a name.** zstd collapses its numeric 1-19 range into four buckets, so levels 10 and 19 produce byte-identical output. A numeric setting would let you express a distinction the encoder discards. The four names are the four levels it actually implements:

| Level | Trades |
|-------|--------|
| `fastest` | Highest throughput, largest output |
| `default` | Compression speed has not yet collapsed and the ratio is within a few percent of the best |
| `better` | Slower writes for a modestly better ratio |
| `best` | Substantially slower writes; decompression speed is unaffected |

Decompression speed does not degrade as the level rises, so the trade is entirely on the write side.

**Why chunks.** Compression emits backreferences into earlier data, so decoding can only begin at a frame boundary. One frame per object gives a single entry point, meaning any range read has to fetch the whole stored object and discard the prefix. Splitting the object into independently decodable chunks gives one entry point per chunk, so a range read fetches roughly the bytes it asked for. The cost is a seek table and a small ratio penalty, which at the 1MB default is negligible.

Larger chunks compress marginally better and make a small range read pull more than it needs; smaller chunks do the reverse and grow the seek table. 

**Important notes:**
- `enabled` is reloadable, since it only decides which buckets compress by default. Every other field requires a restart.
- `chunk_size` and `level` apply to newly written objects only. Existing objects carry their own layout in their seek table and stay readable after either changes.
- `min_size` exists because a small object can come out larger than it went in: every stored object carries frame headers and a seek table, and below a few kilobytes that overhead can exceed anything compression saves.
- `min_ratio` catches what `min_size` cannot: an object of any size whose content will not compress. The object is encoded, measured, and stored raw when the result is not at least this much smaller. Lower the value to demand a bigger saving before paying for a decode on every read; `1.0` keeps any saving at all.
- Compression runs before encryption, because ciphertext does not compress.

### integrity

SHA-256 content hashing for data integrity verification. When enabled, every bucket without a [stored form](#stored-form) of its own checksums its new objects on write, and the hash is stored alongside the object location in the metadata database. A bucket naming `hashed` in its stored form hashes whether or not this is enabled. Verification works on whichever copies carry a hash: `verify_on_read`, `verify_on_replicate` and the scrubber run as they are set, with or without `enabled`. `verify_on_read` and `verify_on_replicate` both default to `false`. `s3o_integrity_checks_total{operation}` and `s3o_integrity_errors_total{operation}` count the verifications performed and the mismatches found.

```yaml
integrity:
  enabled: true
  verify_on_read: true               # Hash-check every GET response as it streams
  verify_on_replicate: false         # Read each new replica back and hash-check it
  scrubber_interval: "6h"            # Background verification interval (0 = disabled)
  scrubber_batch_size: 100           # Objects per scrub cycle
  scrubber_min_age: "168h"           # Skip copies verified more recently than this
  scrubber_egress_reserve: 0.8       # Share of each egress_byte_limit the scrubber leaves for other reads
```

**How it works:**

- **Write path:** SHA-256 is computed on the plaintext body (before encryption) and stored in `object_locations.content_hash`.
- **Read path (`verify_on_read`):** The hash is computed as the response streams to the client and compared only once every byte has been delivered. On a mismatch the corrupted copy is enqueued for cleanup. A download cut short, by `backend_timeout` or a client disconnect, is never compared, since a prefix of the object cannot match its hash.
- **Replication (`verify_on_replicate`):** Each new copy is read back from its target, decoded to plaintext, and checked against the source's hash before the ledger row that makes it count toward the replication factor is written. A copy whose hash disagrees is deleted and another target is tried.
- **Scrubber:** A background worker works through the copies least recently verified, reads them from their backend, decrypts if needed, and checks the hash. A copy that fails has its bytes discarded and its ledger row removed, so the replicator rebuilds it from a healthy copy. Each read counts against the backend's usage quota.
- **Backfill:** Objects written before their bucket hashed have no stored hash. Use `admin backfill-checksums` to read those objects and compute their hashes; it works through the buckets that hash and leaves the others alone.

**What `verify_on_replicate` costs, and why it is off by default.** Hashing on write is nearly free, because the digest is computed during a buffering pass the write path already performs. Verifying a replica is not: it reads the whole copy back, so every replica costs its size in egress twice instead of once. Enabling integrity therefore does not enable this on its own. Turn it on when the window it closes matters to you - a corrupt copy counts toward the replication factor from the moment its row exists, and until the scrubber reaches it the object reads as fully replicated when it is not.

Only a hash that actually disagrees discards a copy. Three situations leave the copy in place and report it as unverified rather than rejecting it: the source carries no `content_hash` (written before integrity, or not yet backfilled), the target has no egress headroom left under its usage limit, or the read-back failed. A copy that cannot be checked is not a copy known to be bad, and discarding it would leave the object under-replicated for reasons that have nothing to do with its contents. Backends that are not read-after-write consistent make that last case routine.

A mismatch does not say which end is damaged. The copy is byte-for-byte identical to its source, so a source that has already rotted produces a faithful copy of bad bytes and every target disagrees the same way. Both backend names appear in the log; `admin scrub -key <key>` settles which one is wrong.

**Sizing the sweep.** `scrubber_interval` and `scrubber_batch_size` together decide how long a full pass takes: copies divided by batch size, times the interval. Verifying a copy means reading its whole body from the backend, so a complete pass re-reads the entire dataset and that egress is metered on most providers. Pick the period first, monthly being a normal operating point for bit rot, then derive the batch from the fleet size.

The scrubber runs on a tick and never at startup, so an interval longer than the process lifetime means it never runs at all while the dashboard still reports integrity as enabled. `s3o_integrity_oldest_unverified_seconds` is the figure that tells you whether the sweep is keeping up: it should settle around the period implied by these two settings, and a steadily climbing value means the batch is too small or the interval too long.

**`scrubber_min_age` bounds what a pass may re-read.** A copy verified more recently than this is passed over, so the cost of a pass tracks how stale the data is rather than how often the scrubber runs. It matters most where a backend holds fewer copies than `scrubber_batch_size`: without a floor that backend is read in full on every pass, and on a metered provider the monthly egress is its whole size multiplied by the number of passes. The default is 7 days. Raising it toward the period you picked above lowers the ceiling on repeat reads; lowering it toward zero restores the old behaviour, which is rarely what you want.

**`scrubber_egress_reserve` keeps the scrubber out of the egress clients need.** On a backend with an `egress_byte_limit`, the scrubber stops reading once only this share of the monthly limit is left, and the copies it holds are deferred until the month resets. Client reads are still admitted against the whole limit. With the default of 0.8, the scrubber can spend at most the first 20% of a backend's monthly egress, less whatever clients have already used. Backends with no egress limit are unaffected, and 0 lets the scrubber spend the whole limit.

The reserve and `scrubber_min_age` together set what a backend costs to scrub. With a 1 TB monthly limit, scrubbing is capped at 200 GB a month; a backend holding 73 GB with a 7-day floor is re-read about four times a month, roughly 300 GB. That backend reaches the cap partway through the month and its remaining copies are deferred. Raise `scrubber_min_age` until a month of re-reads fits under the cap, or lower the reserve if the backend has egress to spare.

**An operator-triggered scrub takes the same lock as the sweep.** `admin scrub`, the TUI and the dashboard all serialize against the scheduled tick and against each other, so two runs cannot read the fleet twice over. A pass that finds the lock held reports `a scrub pass is already running` and does no reads, rather than queuing behind the holder.

**Usage limits bound the sweep.** A backend that has spent its configured egress or API allowance, or reached its scrub reserve, is excluded from the batch entirely, and the copies it holds are reported as `deferred` rather than checked. They are also excluded from `s3o_integrity_oldest_unverified_seconds` and `s3o_integrity_never_verified_copies`, and published as `s3o_integrity_deferred_copies` instead. Leaving them in the coverage figures would make the age climb by a day every day and never fall, since the sweep can never stamp a copy it may not read; a separate gauge keeps the gap visible without breaking the figure that tracks the backlog the sweep can actually work through. Deferred work is also counted by `s3o_usage_limit_rejections_total{operation="scrub"}`.

**Integrity is hot-reloadable** - changes take effect on SIGHUP without a restart.

### cache

Optional in-memory LRU cache for full GET responses. Reduces backend API calls and egress by serving repeated reads from memory. Per-instance only - not shared across instances. With Redis configured, an admin flush or invalidation reaches every instance's cache.

```yaml
cache:
  enabled: true
  max_size: "256MB"            # total cache capacity (default: 256MB)
  max_object_size: "10MB"      # largest cacheable object (default: 10MB)
  ttl: "5m"                    # per-entry time-to-live (default: 5m)
```

- `max_size` - total memory the cache may consume. Size this based on available container memory after accounting for the Go heap, connection pools, and streaming buffers. A good starting point is 10-25% of the container's memory allocation.
- `max_object_size` - objects larger than this are never admitted to the cache. Prevents a single large object from evicting many smaller frequently-accessed objects. Set this below the typical "hot" object size in your workload.
- `ttl` - maximum time an entry stays cached before automatic expiry. It bounds how long an entry for an overwritten or deleted object holds memory; it does not bound staleness, because such an entry is never served.

Entries are keyed by the storage path of the copy they hold, and each write stores its bytes under a new path, so no write has to invalidate anything and a write on one instance is seen by every other. A hit costs one location lookup in the database. Range requests bypass the cache.

**When to enable:**
- Read-heavy workloads where the same objects are fetched repeatedly (thumbnails, config files, assets)
- Backends with per-request API charges or egress costs
- High-latency backends where caching improves P99 latency

**When to skip:**
- Write-heavy workloads with few repeated reads
- Objects are too large to fit meaningfully in memory
- Single-instance with very low read traffic

The cache is **not hot-reloadable** - changing cache settings requires a restart. When encryption is enabled, the cache stores post-decryption plaintext.

**Metrics:**

| Metric | Labels | Description |
|--------|--------|-------------|
| `s3o_cache_hits_total` | - | Reads served from the cache |
| `s3o_cache_misses_total` | - | Reads that went to a backend |
| `s3o_cache_evictions_total` | - | Entries evicted to make room |
| `s3o_cache_size_bytes` | - | Bytes currently cached |
| `s3o_cache_entries` | - | Objects currently cached |

### reconcile

Periodically scans each backend's bucket and reconciles it against the metadata database: objects the database does not track are imported, and rows for objects the backend no longer holds are removed. Disabled by default; changing it needs a restart. See [Orphan reconciliation](replication.md#orphan-reconciliation).

```yaml
reconcile:
  enabled: true       # default: false
  interval: "24h"     # default: 24h
```

### notifications

Webhook delivery of object and operational events. An empty or absent `endpoints` list disables notifications. See [Notifications](notifications.md) for the event types and payload.

```yaml
notifications:
  endpoints:
    - url: "https://hooks.example.com/s3"   # required
      events: ["s3:ObjectCreated:*", "backend.*"]   # required; wildcard patterns
      prefix: "invoices/"                   # optional; only events whose subject starts with it
      secret: "${WEBHOOK_SECRET}"           # optional; HMAC-SHA256 signing key
      timeout: "5s"                         # default: 5s
      max_retries: 3                        # default: 3
```

### debug

Opt-in diagnostics, all off by default.

```yaml
debug:
  flight_recorder:
    enabled: false    # default; when false, the trace snapshot endpoint returns 503
    min_age: "30s"    # default; soft lower bound on the age of the recorded window
```

The flight recorder keeps a rolling runtime trace in memory, which `s3-orchestrator admin trace-snapshot` downloads for `go tool trace`. It has a continuous overhead, so enable it while investigating an incident.


## Configuration hot-reload


The orchestrator supports hot-reloading a subset of configuration by sending `SIGHUP` to the running process. This lets you update credentials, quotas, rate limits, and other operational settings without restarting the service or dropping client connections.

```bash
kill -HUP $(pidof s3-orchestrator)
```

### Reloadable vs non-reloadable settings

| Setting | Reloadable | Notes |
|---------|:----------:|-------|
| `buckets` (credentials, limits) | Yes | Credentials and `max_multipart_uploads` take effect immediately |
| `auth.root` | Yes | The registry is rebuilt from config merged with the store, so the new keypair takes effect on the next request |
| `buckets[].cors` | Yes | The new rule set takes effect on the next request; a rule the matcher cannot read aborts the whole reload before anything is applied |
| `buckets[].stored_form` | Yes | The next write to the bucket is stored with the new layers |
| `buckets[].replication_factor` | Yes | The next replication cycle rebuilds the queue and brings the bucket's objects to the new factor |
| `rate_limit.requests_per_sec`, `rate_limit.burst` | Yes | Every client gets the new rate at once: the per-IP limiters are discarded |
| `rate_limit` (other fields) | No | `enabled`, `trusted_proxies` and the cleanup settings need a restart |
| `backends[].quota_bytes` | Yes | Synced to database on reload |
| `backends[].api_request_limit` | Yes | |
| `backends[].egress_byte_limit` | Yes | |
| `backends[].read_cost` | No | Read at startup |
| `backends[].ingress_byte_limit` | Yes | |
| `backends[].request_limits`, `backends[].unmetered` | Yes | |
| `backends[].usage_reset_day`, `backends[].usage_reset_timezone` | Yes | |
| `server.log_level` | Yes | |
| `server.shutdown_delay` | Yes | Read when shutdown begins |
| `backends[].http` (pool sizes, `force_http2`) | No | The transport is built when the backend client is constructed; a reload reports the change and keeps the running one |
| `rebalance` | Yes | Strategy, threshold, concurrency, enabled/disabled; `interval` needs a restart |
| `replication` | Yes | Factor, batch size; `worker_interval` needs a restart |
| `usage_flush` | Yes | Interval, adaptive enabled/threshold/fast interval |
| `backend_pressure` | Yes | Enabled, slow factor, shares, minimum calls |
| `lifecycle` | Yes | Rules (prefix, expiration_days) |
| `integrity` | Yes | Enabled, verify_on_read, scrubber batch size; `scrubber_interval` needs a restart |
| `server.listen_addr` | No | Requires restart |
| `server.max_concurrent_requests` | No | Requires restart |
| `server.max_concurrent_reads` | No | Requires restart |
| `server.max_concurrent_writes` | No | Requires restart |
| `server.admission_wait` | No | Requires restart |
| `server.max_header_bytes` | No | Requires restart |
| `server.max_header_value_count` | No | Requires restart |
| `server` timeouts | No | `read_header_timeout`, `read_timeout`, `write_timeout`, `idle_timeout`, `backend_timeout` |
| `server.tls` | No | The certificate and key files are re-read on SIGHUP; changing the paths or other `tls` fields requires a restart |
| `server.max_object_size`, `spill_dir` | No | Requires restart |
| `backends[].credential_source` | No | Requires restart |
| `cleanup_queue`, `write_path`, `notifications`, `debug` | No | Requires restart |
| `database` | No | Requires restart |
| `telemetry` | No | Requires restart |
| `circuit_breaker` | No | Requires restart |
| `backend_circuit_breaker` | No | Requires restart |
| `ui` | No | Requires restart |
| `encryption` | No | Requires restart; a bucket's encrypted layer follows the encryptor the process started with |
| `compression.enabled` | Yes | Decides which buckets compress by default |
| `compression` (other fields) | No | Requires restart |
| `cache` | No | Requires restart |
| `redis` | No | Requires restart |
| `routing_strategy` | No | Requires restart |
| `reconcile` | No | Requires restart |
| `backends` (structural: endpoint, credentials, `max_object_size`, count) | No | Requires restart |

Every setting not marked reloadable is compared against the one the process started with, and a change is reported by its path, such as `server.read_header_timeout` or `backends[0].endpoint`, in the reload log and in `s3-orchestrator admin reload-status` until the next restart. A default derived from a changed setting is reported too: lowering `max_concurrent_writes` also reports `write_path.parallel_copies.max_in_flight`, which defaults to it. Values are never shown, so secrets stay out of both.

A reload logs its start and its outcome:

```
{"level":"INFO","msg":"SIGHUP received, reloading configuration","path":"config.yaml"}
{"level":"INFO","msg":"configuration reload complete"}
```

If a setting fails to apply, the rest still apply and the outcome is logged as `configuration reload partially applied`; `s3-orchestrator admin reload-status` names the parts that failed. If the new config file fails to load or validate, the orchestrator keeps the current configuration and logs `config reload aborted, keeping current config` or `configuration reload validation failed, keeping current config`:

```
{"level":"ERROR","msg":"configuration reload validation failed, keeping current config","error":"invalid config: ..."}
```

Changes to the server, database, telemetry, ui, circuit breaker, encryption, compression, routing_strategy and redis settings, and structural backend changes, are logged as warnings but do not prevent the reload of other settings. Changes to `cache`, `reconcile` and the fields the table marks "no warning is logged" take effect only after a restart without a warning:

```
{"level":"WARN","msg":"config field changed but requires restart to take effect","field":"server.listen_addr"}
```
