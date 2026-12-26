---
description: "Interactive diagram of a GetObject request through location lookup, failover, broadcast reads, decryption, decoding, and streaming."
title: "Read Path"
linkTitle: "Read Path"
weight: 3
---

Detailed flow of a GetObject request through location lookup, failover, broadcast reads, decryption, decoding, and streaming. **Hover over any component** for implementation details.

{{< diagram >}}

<script>
window.s3oDiagram = {
  source: [
    'flowchart TD',
    '    GET([GetObject<br>Request]):::entry --> DBLOOKUP[DB Lookup:<br>GetAllObjectLocations]:::storage',
    '',
    '    DBLOOKUP -->|not found| R404[404 Not<br>Found]:::reject',
    '    DBLOOKUP -->|DB unavailable| CACHE{Location<br>Cache?}:::decision',
    '    DBLOOKUP -->|ok| DCACHE{Object Data<br>Cache?}:::decision',
    '',
    '    DCACHE -->|hit on a copy\'s path| CACHESTREAM[Return Cached<br>Response]:::success',
    '    CACHESTREAM --> STREAM',
    '    DCACHE -->|miss or range req| COPIES[Iterate Copies<br>with Failover]:::process',
    '',
    '    CACHE -->|hit: cached backend| DLOC[Find Newest Copy,<br>Check Stored Form]:::process',
    '    CACHE -->|miss or fail| FANOUT[Broadcast to<br>All Backends]:::process',
    '    FANOUT -->|each backend tried| DLOC',
    '    FANOUT -->|all fail| BFAIL[Return Last<br>Error]:::reject',
    '    DLOC -->|encrypted| R503[503 Service<br>Unavailable]:::reject',
    '    DLOC -->|plain or compressed| ULIMIT',
    '',
    '    COPIES --> ULIMIT{Usage Limit<br>Check}:::filter',
    '    ULIMIT -->|over limit, more copies| COPIES',
    '    ULIMIT -->|all over limit| RLIMIT[429 Usage<br>Limit Exceeded]:::reject',
    '    ULIMIT -->|within limits| COMP{Compressed<br>Copy?}:::decision',
    '',
    '    COMP -->|no| FETCH[Backend<br>GetObject]:::process',
    '    COMP -->|yes| SEEK[Open Seekable<br>Reader]:::process',
    '    SEEK --> FRAME[Ranged GET<br>per Needed Frame]:::storage',
    '    FRAME --> FDEC{Frame<br>Encrypted?}:::decision',
    '    FDEC -->|yes| FDECRANGE[Decrypt Range:<br>Ciphertext Chunks]:::process',
    '    FDEC -->|no| DECODE',
    '    FDECRANGE --> DECODE[Decode Frames:<br>zstd]:::process',
    '    DECODE --> SLICE[Slice to<br>Client Range]:::process',
    '    SLICE --> INTEG',
    '',
    '    FETCH --> CB{Circuit<br>Breaker}:::decision',
    '    CB -->|open| FETCHFAIL',
    '    CB -->|closed| S3[S3 Backend<br>GetObject]:::storage',
    '    S3 -->|error| FETCHFAIL{Fetch<br>Failed?}:::decision',
    '    S3 -->|success| EGRESSCHK',
    '',
    '    FETCHFAIL -->|copies remain| COPIES',
    '    FETCHFAIL -->|all exhausted| RETERR[Return Last<br>Error]:::reject',
    '',
    '    EGRESSCHK{Egress Limit<br>Check}:::filter',
    '    EGRESSCHK -->|over limit| COPIES',
    '    EGRESSCHK -->|within limits| DECRYPT{Decrypt<br>Needed?}:::decision',
    '',
    '    DECRYPT -->|encrypted + range| DECRANGE[Decrypt Range:<br>Chunk Slice]:::process',
    '    DECRYPT -->|encrypted, full| DECFULL[Decrypt:<br>Full Stream]:::process',
    '    DECRYPT -->|plaintext| INTEG',
    '    DECRANGE --> INTEG',
    '    DECFULL --> INTEG',
    '',
    '    INTEG{Integrity<br>Verify?}:::decision',
    '    INTEG -->|enabled, full read, hash stored| VERIFY[Hash on<br>Complete Read]:::process',
    '    INTEG -->|disabled, ranged or no hash| METRICS',
    '    VERIFY --> METRICS',
    '',
    '    METRICS[Charge Egress,<br>Metrics & Audit]:::process --> CACHEFILL{Cache<br>Fill?}:::decision',
    '    CACHEFILL -->|admitted| CACHEPUT[Attach<br>Cache Tee]:::process',
    '    CACHEFILL -->|range, unknown size or too large| OK',
    '    CACHEPUT --> OK',
    '    OK[Return<br>GetObjectResult]:::process --> STREAM[Handler: Conditionals,<br>Stream to Client]:::success',
  ].join('\n'),

  info: {
    GET: {
      title: 'GetObject Request',
      badge: 'entry', badgeText: 'entry point',
      body: '<p>Incoming GET request after passing through admission control, rate limiting, and SigV4 authentication (header or presigned URL).</p><p>The HTTP handler extracts the object key and optional <code>Range</code> header. When the request carries <code>If-Match</code>, <code>If-Unmodified-Since</code>, <code>If-None-Match</code> or <code>If-Modified-Since</code>, it first checks them against the object\'s HEAD metadata, so a 304 or 412 is answered without opening a backend read. Otherwise it calls <code>GetObject</code>, and the same headers, plus <code>If-Range</code> for ranged requests, are evaluated again against the returned ETag and Last-Modified.</p>'
    },
    DCACHE: {
      title: 'Object Data Cache Lookup',
      badge: 'decision', badgeText: 'cache check',
      body: '<p>When the object data cache is enabled (<code>cache.enabled: true</code>), a full GET (non-range) checks the in-memory LRU cache for the storage path of each copy the lookup returned. Every write stores its bytes under a new path, so an entry under a path the rows name is always the current version, on every instance, with no invalidation.</p><p>On <b>cache hit</b>: returns the cached body, content type, ETag, and metadata without any backend I/O. No API call or egress is consumed.</p><p>On <b>cache miss</b> or <b>range request</b>: fails over across the copies. A degraded read has no rows and never checks the cache.</p><p class="ac-metric">Metrics: s3o_cache_hits_total, s3o_cache_misses_total</p>'
    },
    CACHESTREAM: {
      title: 'Return Cached Response',
      badge: 'success', badgeText: 'cache hit',
      body: '<p>Serves the object directly from the in-memory cache. The response includes the metadata (content type, ETag, user metadata) captured when the copy was cached, and the tag count from the location rows, which fills <code>x-amz-tagging-count</code>.</p><p>Avoids backend API calls, egress charges and decryption overhead. The <code>storage.GetObject</code> audit event is emitted with <code>backend=cache</code>. The handler then evaluates conditional headers and streams the body.</p>'
    },
    DBLOOKUP: {
      title: 'DB Lookup: GetAllObjectLocations',
      badge: 'storage', badgeText: 'metadata store',
      body: '<p><code>store.GetAllObjectLocations(ctx, key)</code> queries the metadata store (SQLite or PostgreSQL) for all copies of the object across backends, oldest first.</p><p>Returns a slice of <code>ObjectLocation</code> structs containing: backend name, storage path, size, encryption metadata (encrypted flag, wrapped DEK, key ID, plaintext size), compression fields, the stored ETag, content type and user metadata, timestamps, and the key\'s tag count. Unmanaged rows are dropped, and a key with only unmanaged rows is a 404.</p><p>The same query counts the key\'s <code>object_tags</code> rows, an index-only scan, which fills <code>x-amz-tagging-count</code> when the object carries at least one tag. A degraded read has no rows and leaves the header off.</p><p>The query goes through a circuit breaker. If the DB circuit breaker is open, it returns <code>ErrDBUnavailable</code>. With <code>circuit_breaker.degraded_reads_enabled</code> on (the default) that starts the broadcast read path; with it off the request fails with 503 and nothing is broadcast.</p>'
    },
    R404: {
      title: '404 Not Found',
      badge: 'reject', badgeText: 'not found',
      body: '<p>No record for this object key exists in the database. The HTTP handler translates <code>ErrObjectNotFound</code> to a standard S3 <code>NoSuchKey</code> XML error response with HTTP 404.</p>'
    },
    CACHE: {
      title: 'Location Cache Lookup',
      badge: 'decision', badgeText: 'degraded mode',
      body: '<p>When the DB is unavailable and <code>circuit_breaker.degraded_reads_enabled</code> is on, the system enters degraded mode and checks the in-memory location cache first. With the setting off, the request fails with 503 instead.</p><p>The cache maps object keys to backend names with a TTL (+/-20% random jitter to prevent expiry storms). Populated by previous successful broadcast reads.</p><p>On <b>cache hit</b>: tries the cached backend directly, unless it is under pressure. If that succeeds, the read completes without broadcasting. If the cached backend fails, falls through to broadcast.</p><p>On <b>cache miss</b>: proceeds directly to broadcast.</p><p class="ac-metric">Metrics: s3o_degraded_reads_total, s3o_degraded_cache_hits_total</p>'
    },
    FANOUT: {
      title: 'Broadcast to All Backends',
      badge: 'process', badgeText: 'broadcast',
      body: '<p>Tries every configured backend to find the object without DB guidance. Two strategies (configured via <code>parallel_broadcast</code>):</p><p><b>Sequential</b>: iterates backends in order, those under pressure last, stops at first success. Lower resource usage but higher latency.</p><p><b>Parallel</b>: launches a bounded window of goroutines (capped by <code>degraded_broadcast_parallelism</code>), returns the first success via a buffered channel, then cancels the losing probes\' contexts so their in-flight work stops promptly. Lower latency but more API calls.</p><p>After a winner is declared, or once the client goes away, a background goroutine drains and cleans up the remaining probe results. The drain is bounded by <code>backend_timeout</code> so a hung backend that never returns after cancellation cannot strand it.</p><p>Each backend tried first finds the object\'s newest copy and checks how it is stored, then reads it through the normal path.</p><p>On success, caches the backend mapping (<code>cache.Set(key, name)</code>) so future degraded reads skip the broadcast.</p><p class="ac-metric">Span attribute: s3o.parallel_broadcast=true | Metric: s3o_degraded_broadcast_drain_timeout_total</p>'
    },
    DLOC: {
      title: 'Find Newest Copy, Check Stored Form',
      badge: 'process', badgeText: 'degraded mode',
      body: '<p>With the database down there is no row to say which <code>&lt;key&gt;!&lt;id&gt;</code> path holds the object\'s bytes, or whether they are compressed or encrypted. This step works both out from the backend (<code>readLocation</code>).</p><p><b>Newest copy</b>: lists the backend starting at the object key. The bare key and its <code>!&lt;id&gt;</code> copies sort first, and the newest by modification time is read. The listing is one extra API call.</p><p><b>Stored form</b>: reads the copy\'s first bytes, and for a zstd frame also its tail, the same way import checks an object it finds on a backend. A seek table marks the copy as compressed, so it is decoded and served at its logical size. An encryption envelope returns 503. Anything else is served as stored.</p><p>The newest copy is not always the committed one: an upload whose commit failed, or a deleted object whose backend delete failed and is waiting for retry, can be served until the reaper or cleanup worker resolves it.</p>'
    },
    R503: {
      title: '503 Service Unavailable',
      badge: 'reject', badgeText: 'encrypted copy',
      body: '<p>The newest copy on this backend is encrypted. Decrypting it needs the wrapped data key and key ID, which only the database holds, so this backend\'s probe fails with 503 rather than serving ciphertext, and the broadcast tries the next backend. The client gets 503 only when every backend fails and this refusal is the last error recorded.</p>'
    },
    BFAIL: {
      title: 'Return Last Error (Broadcast)',
      badge: 'reject', badgeText: 'all backends failed',
      body: '<p>All backends failed during broadcast read. Returns the last backend error wrapped with "all backends failed during degraded read".</p><p>A backend 404 is not turned into <code>ErrObjectNotFound</code>, so the handler answers 502 <code>InternalError</code> even when every backend said 404. A 404 <code>NoSuchKey</code> is returned only when no backend could be attempted.</p><p class="ac-metric">Metric: s3o_degraded_broadcast_mixed_outcomes_total (a mix of 404 and other errors)</p>'
    },
    COPIES: {
      title: 'Iterate Copies with Failover',
      badge: 'process', badgeText: 'failover loop',
      body: '<p><code>readpath.Failover.Read</code> tries the eligible copies returned by the DB lookup. With at least one nonzero read cost, it skips draining backends. If all copies are draining, it returns <code>503 Service Unavailable</code>. Copies on backends under <a href="../../docs/configuration/#backend_pressure">pressure</a> are tried after the others. Within each group, lower <a href="../../docs/configuration/#backends"><code>read_cost</code></a> values are tried first. Unset costs default to zero, and ties keep lookup order (oldest first). A row naming a backend that is not configured is skipped.</p><p>On failure, logs a warning and moves to the next copy. If all copies fail, returns the last error. If all copies were skipped due to usage limits, returns <code>ErrUsageLimitExceeded</code> specifically.</p><p>On success the per-operation metric is recorded for the winning backend.</p><p class="ac-metric">Span attribute: s3o.failover=true (when the winner is not the first copy in the attempt order)</p>'
    },
    ULIMIT: {
      title: 'Usage Limit Check (Pre-fetch)',
      badge: 'filter', badgeText: 'quota check',
      body: '<p><code>usage.WithinLimits(backendName, []Operation{GetObject}, egress=0, ingress=0)</code></p><p>Checks if this backend can accept one more read without exceeding its monthly limits. The operation is named rather than counted, so only the request pools a <code>GetObject</code> belongs to are consulted &mdash; a backend out of upload budget still serves reads. This is a <b>pre-fetch</b> check &mdash; egress is checked again after the response size is known.</p><p>Skipping over-limit backends avoids wasting API calls on backends that can\'t serve the egress anyway. If copies remain on other backends, the loop continues. If all copies were on over-limit backends, returns <code>ErrUsageLimitExceeded</code>.</p><p class="ac-metric">Metric: s3o_usage_limit_rejections_total{operation="GetObject", limit_type="read"}, incremented once, only when every copy was skipped for limits</p>'
    },
    RLIMIT: {
      title: '429 Usage Limit Exceeded',
      badge: 'reject', badgeText: 'rate limited',
      body: '<p>All copies of this object are on backends that have exceeded their monthly usage limits (API calls or egress).</p><p>The HTTP handler translates <code>ErrUsageLimitExceeded</code> to a 429 Too Many Requests response with a <code>SlowDown</code> S3 error code.</p>'
    },
    COMP: {
      title: 'Compressed Copy?',
      badge: 'decision', badgeText: 'stored form check',
      body: '<p>Checks whether this copy\'s row carries a <code>compression_algorithm</code>. An empty algorithm is the ledger\'s own way of saying the bytes are stored verbatim, so nothing else has to agree with it.</p><p>A compressed copy is not served by a whole-object GET. The codec drives the read instead, pulling the frames it needs through a ranged fetcher, which is the entire reason the stored format is chunked.</p><p>Every copy of a key agrees on whether it is compressed, so whichever copy wins the failover takes the same branch.</p><p><a href="../compression/">Compression flow diagram &rarr;</a></p>'
    },
    SEEK: {
      title: 'Open Seekable Reader',
      badge: 'process', badgeText: 'seek table',
      body: '<p><code>codec.DecompressRanged(ctx, fetcher, compressedSize)</code> reads the seek table from the trailing skippable frame, which is what maps a logical offset to the frame holding it.</p><p>The size handed to the decoder is the compressed stream\'s size, not the stored size: for an encrypted copy the stored bytes are its ciphertext, so the figure comes from <code>plaintext_size</code> rather than <code>size_bytes</code>.</p><p>Reading the table is itself a ranged fetch, so the object metadata (content type, ETag, user metadata) is captured from that first response rather than paid for with a separate HEAD.</p>'
    },
    FRAME: {
      title: 'Ranged GET per Needed Frame',
      badge: 'storage', badgeText: 'S3 API call',
      body: '<p><code>storedRangeFetcher.FetchRange()</code> turns a request for part of the compressed stream into one ranged backend GET.</p><p>The seek table is read with one speculative 8 KiB fetch of the object\'s tail. Frames that fall inside that tail are served from it with no further GET; every other frame the read touches costs one ranged GET.</p><p>Each fetch is charged its own API call and its own egress, on the bytes that actually left the backend, so charging once per client request would under-report all but the first.</p><p>The usage limit is re-checked per fetch, before and after the response size is known, exactly as the uncompressed path checks it once.</p><p class="ac-metric">Metric: s3o_compression_fetched_bytes_total</p>'
    },
    FDEC: {
      title: 'Frame Encrypted?',
      badge: 'decision', badgeText: 'decryption check',
      body: '<p>Compression runs inside encryption, so a copy with both features on is ciphertext of compressed data.</p><p>That ordering is what lets the same offset arithmetic serve both layers: the compressed stream is exactly the encryptor\'s plaintext domain, so a compressed-domain range translates into a ciphertext range through <code>encryption.CiphertextRange()</code> with no new maths.</p>'
    },
    FDECRANGE: {
      title: 'Decrypt Range: Ciphertext Chunks',
      badge: 'process', badgeText: 'range decryption',
      body: '<p><code>encryptor.DecryptStored()</code> with the translated range unwraps the frame bytes the fetcher asked for.</p><p>Whole ciphertext chunks are fetched because each carries its own GCM auth tag, so the bytes crossing the backend link exceed the frame requested, and that is what the egress charge counts.</p><p class="ac-metric">Metric: s3o_encryption_operations_total{op="decrypt_range"}</p>'
    },
    DECODE: {
      title: 'Decode Frames: zstd',
      badge: 'process', badgeText: 'decompression',
      body: '<p>Frames are decoded as the client reads, not up front. Each is independently decodable, which is what makes an entry point every <code>chunk_size</code> possible instead of only at byte zero.</p><p><code>s3o_compression_errors_total{operation="decode"}</code> counts only failures to open the seek table or to seek to the range start, which fail over to the next copy. A frame that fails to decode later, while the body streams, ends the response but is not counted.</p><p class="ac-metric">Metrics: s3o_compression_errors_total{operation="decode"}, s3o_compression_served_bytes_total</p>'
    },
    SLICE: {
      title: 'Slice to Client Range',
      badge: 'process', badgeText: 'range slice',
      body: '<p>The client\'s <code>Range</code> is applied in logical coordinates, against the size the client originally wrote (<code>logical_size</code>), not against the stored size.</p><p>The decoded reader is seeked to the range start and limited to its length, and <code>Content-Range</code> is reported over the logical size. An unsatisfiable range is served as the whole object, which is what the uncompressed path does with one it cannot translate.</p>'
    },
    FETCH: {
      title: 'Backend GetObject',
      badge: 'process', badgeText: 'fetch',
      body: '<p>Calls the backend\'s <code>GetObject</code> through the circuit breaker wrapper, on the copy\'s own storage path.</p><p>For <b>encrypted objects with a Range header</b>, the plaintext range is first translated to ciphertext chunk offsets via <code>encryption.CiphertextRange()</code>. Whole ciphertext chunks are fetched (each has its own GCM auth tag), and only the requested plaintext bytes are returned after decryption.</p><p>The call is made through <code>o.core.Get(ctx, name, backend, core.StoragePath(key, loc.StorageKey), actualRange)</code>, which applies a per-backend deadline from <code>backend_timeout</code> config and charges the call to the backend if it fails; the egress of a response that is kept is charged from the bytes the read took.</p>'
    },
    CB: {
      title: 'Circuit Breaker',
      badge: 'decision', badgeText: 'circuit breaker',
      body: '<p><code>CircuitBreakerBackend.GetObject()</code> runs the real S3 call through the backend breaker and then the GET breaker. Backend breakers use external recovery.</p><p><b>Open</b>: the call is refused with <code>ErrBackendUnavailable</code>. Client requests never probe the backend.<br><b>On failure</b>: network errors and 401 count toward the backend breaker, which stops every call; 5xx, 429 and 403 count toward the GET breaker alone, so a backend refusing downloads keeps serving deletes and listings, though it takes no new writes. 404, 416 and context cancellation count toward neither. Reaching the threshold opens that breaker.<br><b>Recovery</b>: out of band only. The watchdog ticks every 5s and runs the breaker\'s check when one is due - <code>HeadBucket</code> for the backend breaker, a 1-byte GET of the last refused key for the GET breaker - doubling the wait after each failure. The breaker closes once a check passes.</p><p class="ac-metric">Metric: s3o_backend_call_refused{backend, call} (1 while that call is refused)</p><p><a href="../circuit-breaker/">Circuit breaker state machine diagram &rarr;</a></p>'
    },
    S3: {
      title: 'S3 Backend GetObject',
      badge: 'storage', badgeText: 'S3 API call',
      body: '<p>AWS SDK v2 <code>s3.GetObject()</code> call to the backend endpoint. Returns <code>GetObjectResult</code> with Body (io.ReadCloser), Size, ContentType, ETag, LastModified, and Metadata.</p><p>For range requests, the backend returns HTTP 206 Partial Content with only the requested byte range. A backend that ignores <code>Range</code> and answers 200 with the whole object has the range cut out of the body by the orchestrator; <code>WireSize</code> records the bytes it actually sent, which is what egress is charged on.</p><p>A backend that checks signatures against a path with <code>!\'()*</code> left unescaped refuses the escaped form SigV4 sends with a 403. The first refusal is resent once with them literal, and a backend that takes it is sent them that way until restart, shown as <code>escaped-path</code> under its unsupported features.</p><p class="ac-metric">Metrics: s3o_backend_requests_total, s3o_backend_duration_seconds, s3o_backend_range_ignored_total</p>'
    },
    FETCHFAIL: {
      title: 'Fetch Failed?',
      badge: 'decision', badgeText: 'failover',
      body: '<p>On backend error (network timeout, S3 error, circuit breaker rejection), the failed copy is skipped. Usage is still recorded for the API call attempt.</p><p>If copies remain, the failover loop continues with the next replica. If all copies are exhausted, returns the last error (502 Bad Gateway).</p>'
    },
    RETERR: {
      title: 'Return Last Error',
      badge: 'reject', badgeText: 'failure',
      body: '<p>All copies have been tried and failed. Returns the last error encountered, which propagates to the HTTP handler as a 502 Bad Gateway.</p><p>The span is marked with error status and the error is recorded for tracing.</p>'
    },
    EGRESSCHK: {
      title: 'Egress Limit Check (Post-fetch)',
      badge: 'filter', badgeText: 'egress check',
      body: '<p><code>usage.WithinLimits(backendName, []Operation{GetObject}, r.WireBytes(), 0)</code> in <code>meteredGet</code></p><p>Now that the bytes on the wire are known, checks if downloading them would exceed the backend\'s monthly egress limit. A backend that ignored <code>Range</code> is judged on the whole object it sent.</p><p>If over limit: closes the response body (releasing the HTTP connection), records the API call against usage, and loops back to try the next copy. If no copies remain within limits, returns <code>ErrUsageLimitExceeded</code>.</p>'
    },
    DECRYPT: {
      title: 'Decrypt Needed?',
      badge: 'decision', badgeText: 'decryption check',
      body: '<p>Before the fetch, <code>core.ValidateEncryptionMetadata</code> rejects a row whose encryption fields contradict each other. After the fetch, for a read that starts at byte 0, the leading bytes are compared with the row\'s encrypted flag (<code>verifyStoredEnvelope</code> via <code>PeekEnvelope</code>). Either disagreement increments the mismatch counter and fails over to the next copy.</p><p>Then checks if this copy\'s row has <code>Encrypted: true</code> and the encryptor is configured. Three paths:</p><p>1. <b>Encrypted + range request</b>: decrypt the fetched ciphertext chunks for the requested range<br>2. <b>Encrypted, full read</b>: decrypt the entire ciphertext stream<br>3. <b>Plaintext</b>: pass body through directly</p><p class="ac-metric">Metric: s3o_encryption_flag_mismatch_total (label "get")</p>'
    },
    DECRANGE: {
      title: 'Decrypt Range: Chunk Slice',
      badge: 'process', badgeText: 'range decryption',
      body: '<p>Envelope decryption for range requests: <code>decryptResponse</code> calls <code>encryptor.DecryptStored(ctx, body, loc.EncryptionKey, loc.KeyID, loc.PlaintextSize, rng)</code>, which unpacks the base nonce and wrapped DEK from the stored key blob itself.</p><p>Decrypts only the fetched ciphertext chunks, then slices to the exact requested plaintext bytes. Sets <code>Content-Range</code> header using the original plaintext offsets.</p><p>Response size is set to the plaintext range length. The body is wrapped with <code>ioutilx.ReadCloser</code> so Close reaches the original HTTP body.</p><p class="ac-metric">Metric: s3o_encryption_operations_total{op="decrypt_range"}</p>'
    },
    DECFULL: {
      title: 'Decrypt: Full Stream',
      badge: 'process', badgeText: 'full decryption',
      body: '<p>Envelope decryption for full reads: <code>decryptResponse</code> calls <code>encryptor.DecryptStored(ctx, body, loc.EncryptionKey, loc.KeyID, loc.PlaintextSize, nil)</code>, which unpacks the wrapped DEK from the stored key blob itself. The body is wrapped with <code>ioutilx.ReadCloser</code> so Close reaches the original HTTP body.</p><p>Streams AES-256-GCM decryption chunk by chunk. Each chunk\'s authentication tag is verified independently. Response size is set to <code>loc.PlaintextSize</code> from the DB record.</p><p class="ac-metric">Metric: s3o_encryption_operations_total{op="decrypt"}</p>'
    },
    INTEG: {
      title: 'Integrity Verify?',
      badge: 'decision', badgeText: 'integrity check',
      body: '<p>Checks if <code>integrity.verify_on_read</code> is true, the request is not ranged, and the copy has a stored content hash. <code>integrity.enabled</code> does not enter into it: it only decides whether a bucket hashes new objects by default, and a copy that carries a hash is verified whichever bucket it is in.</p><p>If all conditions are met, the body is hashed as it streams. If not, the body passes through directly. Ranged reads are never verified, because the stored hash covers the whole object; the scrubber covers them.</p>'
    },
    VERIFY: {
      title: 'Hash on Complete Read',
      badge: 'process', badgeText: 'integrity',
      body: '<p><code>ioutilx.TeeOnComplete</code> feeds the response body into SHA-256 as it streams through to the client, the same tee the object cache fills through.</p><p>Only when the read reaches EOF having delivered exactly the object\'s size does it compare the computed hash to the stored <code>content_hash</code>. A read cut short by <code>backend_timeout</code>, a client disconnect or a backend error compares nothing, because a prefix of the object can never match its hash. The comparison is <code>storedform.ContentMatches</code>, the one the scrubber, a new replica\'s check and the rewrite passes make, so it is counted and reported the same way: a mismatch is logged and published as <code>integrity.corruption_detected</code>. On mismatch, <code>dropCorruptedLocation</code> then drops the corrupted copy\'s location row and queues its bytes in <code>cleanup_queue</code> with reason <code>integrity_failed</code> in the same transaction, then deletes them once it commits, so the replicator rebuilds the missing copy. A copy a client overwrite or delete replaced during the read is left alone, since that write already queued the old bytes.</p><p>Verification is zero-copy and adds no buffering &mdash; it runs inline with the streaming read.</p><p class="ac-metric">Metrics: s3o_integrity_checks_total{operation="read"}, s3o_integrity_errors_total{operation="read"} &bull; Event: integrity.corruption_detected</p>'
    },
    STREAM: {
      title: 'Handler: Conditionals, Stream to Client',
      badge: 'success', badgeText: 'streaming',
      body: '<p>The HTTP handler sets the validator headers and evaluates the conditional headers against the returned ETag and Last-Modified. This check is the authority: it catches an object replaced after the HEAD check passed. A failed precondition answers 304 or 412 without a body. If <code>If-Range</code> does not match, the partial body is discarded and the object is fetched again in full.</p><p>Otherwise the (possibly decrypted) body streams to the client. The body is an <code>io.ReadCloser</code>; the handler closes it when done.</p><p>With parallel broadcast, the first successful result read from the scheduler\'s channel wins. Losing probes are cancelled and their bodies closed in the background.</p>'
    },
    CACHEFILL: {
      title: 'Cache Fill Decision',
      badge: 'decision', badgeText: 'cache fill',
      body: '<p>After a successful backend fetch, <code>populateObjectCache</code> decides whether to tee the response into the object data cache.</p><p>The tee is attached when the data cache is enabled, the request is a full read (not a range request), the size is known and positive, and <code>Admit(size)</code> accepts it (the size does not exceed <code>cache.max_object_size</code>). Otherwise the body streams through with no proxy-side buffering.</p>'
    },
    CACHEPUT: {
      title: 'Attach Cache Tee',
      badge: 'process', badgeText: 'cache store',
      body: '<p>The body is wrapped in <code>ioutilx.TeeOnComplete</code>, which copies bytes into a pre-sized buffer as they stream to the client. Only a clean read of exactly the expected size calls <code>objectCache.PutBytes()</code>, storing the data, content type, ETag and user metadata under the serving copy\'s storage path. A client disconnect, a mid-stream error or a short read caches nothing.</p><p>If the cache is at capacity, the least recently used entry is evicted to make room. The entry expires after the configured <code>cache.ttl</code> (default: 5 minutes).</p><p class="ac-metric">Metrics: s3o_cache_size_bytes, s3o_cache_entries, s3o_cache_evictions_total</p>'
    },
    METRICS: {
      title: 'Charge Egress, Metrics & Audit',
      badge: 'process', badgeText: 'telemetry',
      body: '<p>Runs once <code>failover.Read</code> returns a winner. <code>o.core.Acct().Egress(s3op.GetObject, backendName, wireBytes)</code> increments the monthly usage counters in the counter backend, charging the backend&#39;s request total and every budget pool containing <code>GetObject</code>.</p><p>The egress charged is what crossed the backend link, which is not the size the client is served. Decryption happens on this side of that link, so an encrypted object is served as a smaller plaintext than the ciphertext fetched, and a ranged read of one crosses whole chunks to serve a slice.</p><p>A compressed read is not charged here at all: it meters itself per frame inside the fetcher, and adding the logical size on top would double-count the larger of the two figures.</p><p>The per-operation metric was already recorded inside the failover loop through <code>Acct().Operation</code>. If the winner was not the first row, the span includes <code>s3o.failover=true</code>.</p><p>Audit event: <code>storage.GetObject</code> with key, backend name, and size.</p>'
    },
    OK: {
      title: 'Return GetObjectResult',
      badge: 'process', badgeText: 'result',
      body: '<p>Returns <code>GetObjectResult</code> containing: Body (io.ReadCloser), Size (plaintext size for encrypted objects), ContentType, ETag, LastModified, Metadata, ContentRange (for range requests), and the tag count.</p><p>No body bytes have been read yet. For encrypted objects, the size and ETag reflect plaintext values for S3 client compatibility.</p>'
    }
  }
};
</script>

## Legend

| Node | Meaning |
|------|---------|
| <span class="dg-swatch dg-entry"></span> | Entry point |
| <span class="dg-swatch dg-filter"></span> | Usage limit filtering |
| <span class="dg-swatch dg-decision"></span> | Decision / branch |
| <span class="dg-swatch dg-process"></span> | Processing step |
| <span class="dg-swatch dg-storage"></span> | Storage / DB / S3 |
| <span class="dg-swatch dg-success"></span> | Success |
| <span class="dg-swatch dg-reject"></span> | Rejection / failure |
