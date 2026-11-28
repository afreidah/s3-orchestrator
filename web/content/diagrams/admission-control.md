---
description: "Interactive diagram of the request lifecycle through the admission control pipeline, with upstream and downstream paths shown on hover."
title: "Admission Control Flow"
linkTitle: "Admission Control"
weight: 1
---

This interactive diagram shows the complete request lifecycle through the S3 Orchestrator's admission control pipeline. **Hover over any node** to highlight its upstream/downstream path and see implementation details.

{{< diagram >}}

<script>
window.s3oDiagram = {
  // Generic steps are grey here, so the teal write steps stand out.
  roles: { process: 'background', write: 'process' },

  source: [
    'flowchart TD',
    '    REQ([S3 Request]):::start --> AC{Admission<br>Controller}:::decision',
    '    AC -->|no pool configured| RL',
    '    AC -->|global pool| GPOOL[Global<br>Pool]:::pool',
    '    AC -->|split pools| SPLIT{Write?}:::decision',
    '    SPLIT -->|PUT/POST/DEL| WPOOL[Write Pool]:::pool',
    '    SPLIT -->|GET/HEAD| RPOOL[Read Pool]:::pool',
    '    GPOOL --> FLOW[Request Flow<br>by Virtual Bucket]:::process',
    '    WPOOL --> FLOW',
    '    RPOOL --> FLOW',
    '    FLOW --> TRY{Free Slot,<br>None Waiting?}:::decision',
    '    TRY -->|yes| RL',
    '    TRY -->|no| QFULL{Queue<br>Full?}:::decision',
    '    QFULL -->|own request flow longest| R503Q[503 SlowDown<br>Queue Full]:::reject',
    '    QFULL -->|room, or another pushed out| WAIT{Wait in<br>Queue}:::decision',
    '    WAIT -->|slot handed over| RL',
    '    WAIT -->|pushed out| R503Q',
    '    WAIT -->|admission_wait ran out| R503H[503 SlowDown<br>Wait Expired]:::reject',
    '    RL{Rate<br>Limiter}:::decision',
    '    RL -->|disabled or ok| AUTH',
    '    RL -->|exceeded| R429[429 SlowDown]:::reject',
    '    AUTH[SigV4 / Presigned<br>Auth]:::process --> AUTHOK{Valid?}:::decision',
    '    AUTHOK -->|no| R403[403 Denied]:::reject',
    '    AUTHOK -->|yes| ROUTE{Method<br>Routing}:::decision',
    '    ROUTE -->|PUT| SZ{Size<br>Check}:::decision',
    '    SZ -->|no Content-Length| R411[411]:::reject',
    '    SZ -->|too large| R413[413]:::reject',
    '    SZ -->|ok| CAP{Backend<br>Capacity?}:::decision',
    '    CAP -->|none eligible| R507[507 No Space]:::reject',
    '    CAP -->|ok, 100-Continue| WRITE[PutObject]:::write',
    '    ROUTE -->|GET/HEAD| READ[GetObject<br>HeadObject]:::read',
    '    ROUTE -->|DELETE| DEL[DeleteObject]:::write',
    '    WRITE --> CBW{Circuit<br>Breaker}:::cb',
    '    READ --> CBR{Circuit<br>Breaker}:::cb',
    '    DEL --> CBD{Circuit<br>Breaker}:::cb',
    '    WRITE -->|claim finds no room| R507',
    '    CBW -->|failover| CBW',
    '    CBW -->|every backend failed| R502W[502]:::reject',
    '    CBW -->|ok| OK_W[200 OK]:::success',
    '    CBR -->|failover| CBR',
    '    CBR -->|ok| OK_R[200 / 206]:::success',
    '    CBD -->|ok, or left queued for retry| OK_D[204]:::success',
  ].join('\n'),

  info: {
    REQ: {
      title: 'S3 Request',
      badge: 'process', badgeText: 'entry point',
      body: '<p>Incoming HTTP request to the S3-compatible API endpoint.</p><p>Carries an AWS SigV4 <code>Authorization</code> header or presigned URL query parameters, along with HTTP method and <code>/{bucket}/{key}</code> path.</p><p>A unique <code>X-Amz-Request-Id</code> is assigned (or honoured from an upstream <code>X-Request-Id</code> header) in <code>Server.ServeHTTP</code>, which runs inside the admission and rate-limit middleware. Admission and rate-limit rejections therefore carry no <code>X-Amz-Request-Id</code>.</p>'
    },
    AC: {
      title: 'Admission Controller',
      badge: 'decision', badgeText: 'middleware',
      body: '<p>Caps concurrent in-flight S3 requests and shares the cap between virtual buckets. Prevents backend overload under burst traffic.</p><p><b>Global pool</b>: one pool for all requests, sized by <code>server.max_concurrent_requests</code> (default 1000). Used when neither split limit is set.<br><b>Split pools</b>: separate read and write pools, used when <code>server.max_concurrent_reads</code> or <code>server.max_concurrent_writes</code> is set. The one left unset takes <code>max_concurrent_requests</code>, or 1000 when that is unset too.</p><p>There is no switch to turn admission off. When all three settings are 0, <code>max_concurrent_requests</code> defaults to 1000.</p><p>Background workers (cleanup, drainer, over_replication, pending_reaper, rebalancer, replicator) are admitted from the runtime pool as a request flow of their own and hold at most half of it. In global mode that is the one pool shared by everything. In split mode it is the write pool: HTTP writes share it with the workers, and the HTTP read pool is separate.</p>'
    },
    GPOOL: {
      title: 'Global Pool',
      badge: 'pool', badgeText: 'concurrency pool',
      body: '<p>One pool shared by all request types (GET, PUT, DELETE, HEAD, POST).</p><p>Capacity set by <code>server.max_concurrent_requests</code> (default 1000). Each in-flight request holds one slot, given back when the handler returns. Background workers draw from the same pool.</p>'
    },
    SPLIT: {
      title: 'Write Check',
      badge: 'decision', badgeText: 'router',
      body: '<p>Routes to the correct pool based on HTTP method.</p><p><b>Write</b>: PUT, POST, DELETE &rarr; write pool<br><b>Read</b>: GET, HEAD &rarr; read pool</p><p>Isolates write load so heavy uploads can\'t starve reads.</p>'
    },
    WPOOL: {
      title: 'Write Pool',
      badge: 'pool', badgeText: 'concurrency pool',
      body: '<p>Dedicated pool for write operations (PUT/POST/DELETE).</p><p>Capacity set by <code>server.max_concurrent_writes</code>. Background workers are admitted from it too, so size it for HTTP writes and worker traffic together.</p>'
    },
    RPOOL: {
      title: 'Read Pool',
      badge: 'pool', badgeText: 'concurrency pool',
      body: '<p>Dedicated pool for read operations (GET/HEAD).</p><p>Capacity set by <code>server.max_concurrent_reads</code>. Used only by HTTP reads, so reads remain responsive under heavy write or worker load.</p>'
    },
    FLOW: {
      title: 'Request Flow by Virtual Bucket',
      badge: 'process', badgeText: 'classification',
      body: '<p>Names the queue the request waits in if its pool is full: its virtual bucket when the bucket in the path is declared, in the config file or the store, and otherwise one request flow every other request shares, ListBuckets and names nobody declared included.</p><p>Admission runs before authentication, so a client sending made-up bucket names lands in that one shared queue instead of opening one per name. A virtual bucket provisioned at runtime gets its own request flow at once.</p>'
    },
    TRY: {
      title: 'Free Slot, None Waiting?',
      badge: 'decision', badgeText: 'fast path',
      body: '<p>A request takes a slot at once when one is free and nobody in its pool is waiting, and holds it until the handler returns.</p><p>Otherwise it joins its request flow\'s queue, so a request arriving just as a slot frees cannot take it ahead of the ones already waiting.</p>'
    },
    QFULL: {
      title: 'Queue Full?',
      badge: 'decision', badgeText: 'bounded queue',
      body: '<p>A pool queues at most as many requests as it has slots.</p><p>When the queue is full, the newest request of the request flow with the most waiting is refused to make room, so one virtual bucket cannot fill the queue. If the arriving request\'s own request flow has as many waiting as any, it is refused instead.</p>'
    },
    R503Q: {
      title: '503 SlowDown (Queue Full)',
      badge: 'reject', badgeText: 'rejection',
      body: '<p>The pool\'s queue was full and this request\'s virtual bucket had the most waiting: refused on arrival, or pushed out of the queue by a request from a virtual bucket with fewer waiting.</p><p>Response: <code>503 Service Unavailable</code> with <code>Retry-After: 1</code> and an S3 XML <code>SlowDown</code> body.</p><p class="ac-metric">Metric: s3o_admission_rejections_total{reason="queue_full"}</p>'
    },
    WAIT: {
      title: 'Wait in Queue',
      badge: 'decision', badgeText: 'fair queueing',
      body: '<p>Waits up to <code>server.admission_wait</code> (default 1s) in its request flow\'s queue.</p><p>Each slot that frees goes to the waiting request flow holding the fewest slots, and between request flows holding as many, to the request that has waited longest. A virtual bucket running a bulk import keeps what it holds, but the others are served before its next request. Background work takes its turn the same way while it holds under half the pool.</p><p class="ac-metric">Metrics: s3o_admission_queued, s3o_admission_wait_seconds</p>'
    },
    R503H: {
      title: '503 SlowDown (Wait Expired)',
      badge: 'reject', badgeText: 'rejection',
      body: '<p>No slot reached the request within <code>admission_wait</code>.</p><p>Response: <code>503 Service Unavailable</code> with <code>Retry-After: 1</code>.</p><p>If the client disconnects during the wait, nothing is written and <code>s3o_admission_client_canceled_total</code> is incremented instead.</p><p class="ac-metric">Metric: s3o_admission_rejections_total{reason="wait_expired"}</p>'
    },
    RL: {
      title: 'Rate Limiter',
      badge: 'decision', badgeText: 'middleware',
      body: '<p>Per-IP token bucket rate limiter using <code>golang.org/x/time/rate</code>.</p><p>Extracts client IP from <code>RemoteAddr</code> or <code>X-Forwarded-For</code> (rightmost untrusted IP when request arrives from a trusted proxy CIDR).</p><p>Enabled by <code>rate_limit.enabled: true</code> (default false). Config: <code>rate_limit.requests_per_sec</code> (default 100), <code>rate_limit.burst</code> (default 200), <code>rate_limit.trusted_proxies</code>.</p><p>Background goroutine evicts per-IP entries older than <code>cleanup_max_age</code> (default 5m) every <code>cleanup_interval</code> (default 1m).</p>'
    },
    R429: {
      title: '429 SlowDown',
      badge: 'reject', badgeText: 'rejection',
      body: '<p>Per-IP rate limit exceeded. The token bucket for this client IP is empty.</p><p>Response: <code>429 Too Many Requests</code> with <code>Retry-After: 1</code> and an S3 XML <code>SlowDown</code> body, audited as <code>s3.RateLimitRejected</code>.</p><p>The admin API shares the limiter and its per-IP buckets, and answers its own refusals as a JSON error, audited as <code>admin.RateLimitRejected</code>.</p><p class="ac-metric">Metric: s3o_rate_limit_rejections_total</p>'
    },
    AUTH: {
      title: 'SigV4 / Presigned Auth',
      badge: 'process', badgeText: 'authentication',
      body: '<p>Verifies AWS Signature Version 4 from either the <code>Authorization</code> header or presigned URL query parameters (<code>X-Amz-Algorithm</code>, <code>X-Amz-Credential</code>, <code>X-Amz-Signature</code>, etc.). Reconstructs the canonical request + string-to-sign and derives the signing key via the HMAC-SHA256 chain:</p><p><code>secret &rarr; dateKey &rarr; dateRegionKey &rarr; dateRegionServiceKey &rarr; signingKey</code></p><p>The signing key is derived per request rather than cached so the timing of known-vs-unknown access keys remains constant. Header auth: &plusmn;15 minute clock skew tolerance. Presigned URLs: expiry enforced via <code>X-Amz-Expires</code> (max 7 days).</p><p>The canonical URI is taken from the request\'s wire form (<code>r.URL.RawPath</code>, falling back to <code>r.URL.Path</code> when the URL parser preserved the encoding verbatim) so percent-encoded path segments are matched byte-for-byte. Object keys containing <code>%2F</code> (a literal <code>/</code> as part of the key, not a directory separator) round-trip correctly through the AWS SDK signers, and an upstream proxy that normalises one encoding to another after the client signed cannot have the substituted form silently accepted.</p><p>Streaming-payload PUTs (<code>STREAMING-AWS4-HMAC-SHA256-PAYLOAD</code>, <code>STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER</code>, <code>STREAMING-UNSIGNED-PAYLOAD-TRAILER</code>) are supported: the seed signature in the <code>Authorization</code> header authenticates the request envelope, and a chunk-validating reader takes over the request body to verify each chained per-chunk signature (or the trailer signature for the unsigned-trailer variant) before bytes reach storage.</p>'
    },
    AUTHOK: {
      title: 'Signature Valid?',
      badge: 'decision', badgeText: 'verification',
      body: '<p>Compares the computed signature against the request\'s signature using <code>hmac.Equal</code> (timing-safe).</p><p>On success, the access key resolves to a user. Authorization then checks that the user\'s grants reach the bucket and carry the permission the operation needs.</p>'
    },
    R403: {
      title: '403 Access Denied',
      badge: 'reject', badgeText: 'rejection',
      body: '<p>Every authentication failure (bad signature, unknown access key, missing credentials, expired request) returns <code>AccessDenied</code> with no further detail. The reason is logged and audited on the server.</p><p>Authorization also returns 403 <code>AccessDenied</code> when the user cannot reach the bucket, or when the grant lacks the permission the operation needs.</p>'
    },
    ROUTE: {
      title: 'Method Routing',
      badge: 'decision', badgeText: 'dispatcher',
      body: '<p>Dispatches to the appropriate handler based on HTTP method and path:</p><p><b>PUT</b> &rarr; PutObject (or CopyObject if <code>x-amz-copy-source</code> is set)<br><b>GET</b> &rarr; GetObject (supports Range, conditionals)<br><b>HEAD</b> &rarr; HeadObject<br><b>DELETE</b> &rarr; DeleteObject<br><b>POST ?delete</b> &rarr; DeleteObjects (batch, up to 1000 keys)<br><b>POST ?uploads</b> &rarr; Multipart operations</p>'
    },
    SZ: {
      title: 'Size Check',
      badge: 'decision', badgeText: 'validation',
      body: '<p>Validates the upload before body transmission:</p><p>1. <code>Content-Length</code> header must be present (411 if missing)<br>2. Value must not exceed <code>max_object_size</code> (413 if too large)</p><p>Also wraps the body with <code>http.MaxBytesReader</code> as a safety net against clients that lie about Content-Length.</p>'
    },
    R411: {
      title: '411 Length Required',
      badge: 'reject', badgeText: 'rejection',
      body: '<p>Missing <code>Content-Length</code> header on a PUT request. Required to enforce size policies and pre-allocate backend capacity.</p><p>Response: <code>411 Length Required</code> with <code>MissingContentLength</code> error code.</p>'
    },
    R413: {
      title: '413 Entity Too Large',
      badge: 'reject', badgeText: 'rejection',
      body: '<p>Object size exceeds the configured <code>max_object_size</code> limit.</p><p>Response: <code>413 Request Entity Too Large</code> with <code>EntityTooLarge</code> error code.</p>'
    },
    CAP: {
      title: 'Backend Capacity Check',
      badge: 'decision', badgeText: 'early rejection',
      body: '<p><code>PutObject</code> checks whether <b>any</b> backend is eligible for this upload before it reads the body. <code>EligibleForWrite</code> starts from <code>WriteTargets</code> - dropping cordoned or drain-flagged backends and backends not serving <code>PutObject</code> and <code>GetObject</code> - then drops backends over a monthly usage limit (the PutObject request pools, <code>ingress_byte_limit</code>) and backends whose per-backend <code>max_object_size</code> is smaller than what the upload will occupy, its ciphertext when encrypted.</p><p>A write its bucket compresses may store smaller than it arrives, so it is checked here only on what does not depend on its size, and on its size once the body is read and encoded.</p><p>It does not check storage byte quota. That is decided later, after the body is buffered, by the pending-intent insert that claims room on a backend.</p><p>Runs <b>before</b> reading the request body. With <code>Expect: 100-Continue</code>, Go\'s net/http delays the 100 Continue until the first <code>Body.Read()</code>, so the client never transmits bytes for a doomed upload.</p><p class="ac-metric">Metric: s3o_early_rejections_total</p>'
    },
    R507: {
      title: '507 Insufficient Storage',
      badge: 'reject', badgeText: 'rejection',
      body: '<p><b>Before the body</b>: no backend is eligible. Every backend is cordoned or carries a drain flag, is refusing PUT or GET behind an open circuit breaker, is over a monthly usage limit, or has a per-backend <code>max_object_size</code> below the upload size.</p><p><b>After the body</b>: a write its bucket compresses did not fit once encoded, or the pending-intent claim found no backend with enough free storage quota for the upload.</p><p>Response: <code>507 Insufficient Storage</code> with <code>InsufficientStorage</code> error code, its message listing each backend\'s used and limit bytes.</p>'
    },
    WRITE: {
      title: 'PutObject',
      badge: 'write', badgeText: 'write operation',
      body: '<p>Writes the request body to the selected backend. The order backends are tried in comes from <code>routing_strategy</code>: <code>pack</code> (default) or <code>spread</code>. A pending-intent insert claims room on the backend before the upload; if no backend has room, the client gets 507.</p><p>Records object metadata (key, size, ETag, backend, content-type, user metadata) in the metadata store (SQLite by default, or PostgreSQL).</p><p>On a backend error the pending intent is left for the pending reaper, which checks the backend and either commits or drops it. The write then fails over to the next eligible backend.</p>'
    },
    READ: {
      title: 'GetObject / HeadObject',
      badge: 'read', badgeText: 'read operation',
      body: '<p>Retrieves the object from the backend that holds it (looked up in the metadata store). A HEAD whose metadata row carries the object\'s complete identity is answered from that row with no backend call; otherwise it goes to the backend like a GET, and the answer is recorded so the next HEAD is local.</p><p>Supports <code>Range</code> requests (206 Partial Content with <code>Content-Range</code>), conditional requests (<code>If-None-Match</code> &rarr; 304, <code>If-Match</code> &rarr; 412). A failed precondition is answered from the object\'s HEAD metadata without opening a backend read.</p><p>Streams body directly to client via a shared buffer pool &mdash; no full-object buffering in memory. On read failure, automatically fails over to other backends that hold a replica.</p>'
    },
    DEL: {
      title: 'DeleteObject',
      badge: 'write', badgeText: 'write operation',
      body: '<p>Idempotent delete per S3 spec &mdash; deleting a non-existent key succeeds silently.</p><p>One transaction deletes the metadata rows, clears the key\'s in-flight intents and queues <b>every</b> copy\'s bytes in <code>cleanup_queue</code> with reason <code>object_deleted</code>. After the commit the copies are deleted: one delete per backend, batched when a backend holds several paths, the backends in parallel. DeleteObjects does the same for every key in the batch.</p><p>A copy whose backend delete fails, or whose backend circuit is open, stays queued for retry with exponential backoff (1m to 24h, max 10 attempts). The client still gets 204.</p>'
    },
    CBW: {
      title: 'Circuit Breaker (Write)',
      badge: 'cb', badgeText: 'circuit breaker',
      body: '<p>Per-backend circuit breakers, a backend breaker and one per call: <b>closed</b> (healthy) &rarr; <b>open</b> (after N consecutive failures) &rarr; <b>closed</b> once an out-of-band check passes (<code>HeadBucket</code> for the backend breaker, a repeat of the call for a call breaker). No breaker ever sends a client request as a probe.</p><p><code>WriteTargets</code> removes every backend not serving both <code>PutObject</code> and <code>GetObject</code> - backend breaker, PUT breaker or GET breaker open - before placement, since a copy nobody can read back is not worth writing; a backend refusing only other calls stays eligible. When none is left, the PUT is refused with 507 before the client sends the body.</p><p>A backend error during the upload fails over to the next eligible backend. 502 is the generic fallback when every attempted backend fails.</p><p>Config: <code>backend_circuit_breaker.enabled</code> (default false), <code>backend_circuit_breaker.failure_threshold</code>, <code>backend_circuit_breaker.open_timeout</code>. The <code>circuit_breaker.*</code> keys configure the database breaker.</p><p class="ac-metric">Metric: s3o_backend_call_refused{backend, call} (1 while that call is refused), s3o_circuit_breaker_state and s3o_circuit_breaker_transitions_total (one series per backend, open while any call is refused)</p><p><a href="../circuit-breaker/">Circuit breaker state machine diagram &rarr;</a></p>'
    },
    CBR: {
      title: 'Circuit Breaker (Read)',
      badge: 'cb', badgeText: 'circuit breaker',
      body: '<p>Same circuit breaker logic as writes, but reads have <b>automatic failover</b>: if the primary backend\'s circuit is open, the request is routed to another backend holding a replica.</p><p>The self-loop "failover" edge represents trying the next available backend until one succeeds or all are exhausted.</p><p><a href="../circuit-breaker/">Circuit breaker state machine diagram &rarr;</a></p>'
    },
    CBD: {
      title: 'Circuit Breaker (Delete)',
      badge: 'cb', badgeText: 'circuit breaker',
      body: '<p>Same circuit breaker as writes. A backend failure or open circuit does not fail the delete: the copy\'s row, queued in <code>cleanup_queue</code> before the delete was sent, is left for a later retry and the client gets 204.</p><p><a href="../circuit-breaker/">Circuit breaker state machine diagram &rarr;</a></p>'
    },
    R502W: {
      title: '502 Bad Gateway (Write)',
      badge: 'reject', badgeText: 'rejection',
      body: '<p>Generic fallback when every backend the write tried returned an error. Each failed attempt left its pending intent for the pending reaper.</p><p>Response: <code>502 Bad Gateway</code> with <code>InternalError</code>.</p>'
    },
    OK_W: {
      title: '200 OK (Write)',
      badge: 'success', badgeText: 'success',
      body: '<p>Object stored successfully. Response includes the <code>ETag</code> header (MD5 of the uploaded content).</p><p>Metadata recorded in the metadata store (SQLite by default, or PostgreSQL): key, size, ETag, backend name, content-type, user metadata, timestamps.</p>'
    },
    OK_R: {
      title: '200 / 206 (Read)',
      badge: 'success', badgeText: 'success',
      body: '<p><b>200</b> for full object retrieval. <b>206 Partial Content</b> for Range requests, with <code>Content-Range</code> header.</p><p>Includes <code>ETag</code>, <code>Last-Modified</code>, <code>Content-Type</code>, <code>Accept-Ranges: bytes</code>, and any <code>x-amz-meta-*</code> user metadata.</p>'
    },
    OK_D: {
      title: '204 No Content (Delete)',
      badge: 'success', badgeText: 'success',
      body: '<p>Object deleted successfully (or didn\'t exist &mdash; S3 idempotent delete). No response body.</p>'
    }
  }
};
</script>

## Legend

| Node | Meaning |
|------|---------|
| <span class="dg-swatch dg-entry"></span> | Entry point |
| <span class="dg-swatch dg-decision"></span> | Decision / routing |
| <span class="dg-swatch dg-storage"></span> | Concurrency pool |
| <span class="dg-swatch dg-background"></span> | Processing step |
| <span class="dg-swatch dg-reject"></span> | Rejection (4xx/5xx) |
| <span class="dg-swatch dg-success"></span> | Success / read operation |
| <span class="dg-swatch dg-process"></span> | Write operation |
| <span class="dg-swatch dg-filter"></span> | Circuit breaker |
