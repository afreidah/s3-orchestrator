---
description: "Upgrading between versions: how database migrations run, which configuration changes are required, and where breaking changes land."
---

This document covers upgrading between versions of the S3 Orchestrator, including database migrations, configuration changes, and breaking changes.

## How Upgrades Work

### Database Migrations

Database schema changes are handled automatically. The orchestrator embeds [goose](https://github.com/pressly/goose) migrations in the binary and applies any pending migrations on startup. No manual migration step is required.

```
{"level":"INFO","msg":"Database migrations applied"}
```

If a migration fails, the orchestrator logs the error and exits without starting. Fix the underlying issue and restart.

### Configuration

Configuration changes are **not** applied automatically. When a new version adds or changes config fields:

- New optional fields use sensible defaults, so existing configs continue to work.
- Removed or renamed fields cause a validation error on startup with a clear message.
- The `validate` subcommand lets you check a config file against a new binary before deploying:

  ```bash
  s3-orchestrator validate -config config.yaml
  ```

### Checking Your Version

```bash
s3-orchestrator version
# s3-orchestrator v0.57.1 go1.26.3 linux/amd64
```

## Compatibility Matrix

| Component | Tested Versions | Compatible | Notes |
|-----------|----------------|------------|-------|
| PostgreSQL | 16, 18 | 10+ (pgx driver) | Required. Connection pooling via pgxpool. |
| Redis | 7, 8 | 6+ (go-redis driver) | Optional. Shared usage counters for multi-instance deployments. |
| Go | 1.27 | 1.27+ | For building from source. Version set in `go.mod`. |
| S3 backends | MinIO, OCI, R2 | Any S3-compatible API | GCS requires `disable_checksum`, `unsigned_payload`, `strip_sdk_headers`. |
| Container runtime | Docker | Docker, containerd, Podman | Multi-arch images (amd64, arm64) published to ghcr.io. |
| Orchestrators | Nomad, Kubernetes | Nomad, Kubernetes, systemd | Deploy manifests and demo scripts provided. |

## Upgrade Checklist

Before upgrading to a new version:

- [ ] Back up the PostgreSQL database (`pg_dump`)
- [ ] Review breaking changes for the target version below
- [ ] Validate config against the new binary: `s3-orchestrator validate -config config.yaml`
- [ ] Update Grafana dashboards if metric names changed (check version notes)
- [ ] Deploy to staging and verify `/health/ready` returns `{"status":"ready"}`
- [ ] Test a PUT + GET round-trip in staging
- [ ] Deploy to production with rolling update (readiness probe gates traffic)

To roll back: restore the database backup and deploy the previous binary version. Schema migrations are forward-only - downgrade requires a database restore.

## Version History

### Unreleased

**Optional backend read cost ([#1427](https://github.com/afreidah/s3-orchestrator/issues/1427))**

Set [`backends[].read_cost`](configuration.md#backends) to prefer cheaper copies during normal read failover. At least one nonzero cost also enables skipping draining backends. A read whose copies are all draining then returns `503 Service Unavailable`. The default is `0` and existing configurations keep their read behavior. Changes to the setting require a restart.

### v0.192.x (current)

**A compressible write is not refused on its logical size ([#1284](https://github.com/afreidah/s3-orchestrator/issues/1284), v0.192.0)**

A PUT was checked against usage limits and `max_object_size` on its `Content-Length` before its body was read, so a write to a bucket that compresses was refused when its logical size did not fit, though its encoding would have. That check is gone. The write's own check, which already judged a compressed write on its encoded size, is now the one that refuses before the body is read: an uncompressed write on the size it will occupy, its ciphertext when encrypted, and a compressed write only on what does not depend on its size.

**Operator action items after upgrade:**

- **A compressible write that does not fit even encoded is refused after its body arrives,** where it used to be refused before. Only writes that would have been refused anyway pay the transfer.
- **An encrypted write is checked on its ciphertext size before its body is read,** so one whose plaintext just fits a limit is now refused up front instead of after the body arrives.
- **Every `507` lists each backend's used and limit bytes,** including those from copies, multipart uploads and quota claims. The message starts `no backend has sufficient quota` rather than `No backend can accept a N byte upload`.
- **`s3o_early_rejections_total` also counts uploads through the admin API and the web dashboard,** and each one now also counts in `s3o_usage_limit_rejections_total{operation="PutObject"}`.

**A claim reads orphan bytes without summing the cleanup backlog ([#1892](https://github.com/afreidah/s3-orchestrator/issues/1892), v0.192.0)**

A claim on a backend with a byte ceiling summed every queued and dead-lettered cleanup row for the backend while it held that backend's claim lock, so claims slowed as the backlog grew: at 32 writers, two-copy claims fell from about 800 to 50 a second at 50,000 rows per backend. Triggers on `cleanup_queue` and `cleanup_dlq` now keep each backend's orphan bytes in `backend_orphan_stripes` as the rows change, and a claim reads those rows instead, at the same rate whatever the backlog. One migration (Postgres `00053`, SQLite `0039`) adds the table and the triggers and fills the table from the rows already queued.

**Operator action items after upgrade:**

- **The migration blocks cleanup writes while it runs,** which is one pass over `cleanup_queue` and `cleanup_dlq`.
- **Usage reconciliation also brings orphan bytes back to the cleanup rows,** for a change the triggers did not see, such as a data-only restore.

### v0.191.x

**The Nomad job and pack match what the server and the Helm chart need ([#1961](https://github.com/afreidah/s3-orchestrator/issues/1961), v0.191.0)**

A config with `server.tls` failed every health check, since the checks spoke plain HTTP; `tls_mode` now makes them HTTPS, or TCP under mTLS. The pack wrote every `templates` file with a trailing newline, which a 32-byte key file cannot take. Two instances with `distinct_hosts` and a dynamic port started each rollout with a canary that had nowhere to go, and a first boot that spent more than about two minutes in migrations was restarted by the liveness check. The plain job's `mode` variable could not split a fleet, since its job ID is fixed; `worker_count` now adds a group of worker instances beside an api group.

**Operator action items after upgrade:**

- **Raise the clients' `max_kill_timeout` to at least 90 seconds.** It defaults to 30 and caps the job's `kill_timeout`, which cuts the shutdown drain short.
- **The plain job's `mode` variable is gone.** Drop `-var=mode=...`, and set `worker_count` to split the fleet.
- **The container runs on a read-only root filesystem with every capability dropped.** `/tmp`, where uploads over 32 MiB spill, is the task's tmp directory, so a `server.spill_dir` elsewhere on the image's filesystem has to move under `/tmp`, `/local` or `/alloc`.
- **The pack refuses a config that selects SQLite.**
- **Move the TLS certificate and key from `templates` to `cert_templates`** and set `tls_mode`, so a renewal reloads them on SIGHUP instead of restarting the task.
- **`healthy_deadline` is 8 minutes and the liveness check's restart grace 5,** so a failed rollout takes longer to revert.
- **`env`, `ephemeral_disk`, `constraints`, `config_wait` and `register_metrics_service`** are new variables on the plain job; `env`, `ephemeral_disk`, `tls_mode` and `cert_templates` are new on the pack.

### v0.189.x

**A virtual bucket chooses the layers its objects are stored with ([#1480](https://github.com/afreidah/s3-orchestrator/issues/1480), v0.189.0)**

Compression, encryption and content hashing applied to every object alike, so a bucket of client-encrypted backups was compressed and encrypted a second time, and a bucket of expendable traces was hashed and scrubbed like the rest. A bucket's `stored_form` now names the layers its new objects are stored with, from `compressed`, `encrypted` and `hashed`, in the config file, over the admin API and on the Terraform `s3orchestrator_bucket` resource. A bucket that leaves it out takes the deployment's, so existing configs behave as before. See [Stored form](configuration.md#stored-form).

**A virtual bucket chooses how many copies its objects are kept at ([#1956](https://github.com/afreidah/s3-orchestrator/issues/1956), v0.189.0)**

`replication.factor` applied to every object alike, so expendable data was copied as often as backups. A bucket's `replication_factor` now sets the copies each of its objects is kept at, from 1 to the number of backends, in the config file, over the admin API and on the Terraform `s3orchestrator_bucket` resource. A bucket that leaves it at 0 takes the deployment's. A change brings the bucket's existing objects to the new count. See [Replication factor](configuration.md#replication-factor).

**Operator action items after upgrade:**

- **The migration adds `buckets.stored_form` and `buckets.replication_factor`,** NULL and 0 for every existing bucket.
- **The replication service runs while any bucket sets a `replication_factor` of its own,** even at `replication.factor: 1`, so a bucket at 1 is trimmed of surplus copies too.
- **`write_path.parallel_copies.count` may exceed `replication.factor`.** A write places `count` copies or its bucket's factor, whichever is fewer.
- **`integrity.enabled` only decides whether a bucket hashes by default.** Verification no longer waits on it: `verify_on_read`, `verify_on_replicate` and a non-zero `scrubber_interval` act on every copy that carries a hash, and `admin scrub`, `scrub -key` and `backfill-checksums` run rather than answering `integrity verification is not enabled`. A deployment with integrity off but those set starts verifying the hashed copies it already holds; unset them to keep it from doing so.
- **The `integrity` block is validated whether or not it is enabled.** A disabled block with an out-of-range field now refuses to load.
- **`compression.enabled` is reloadable,** since it only decides which buckets compress by default.
- **`compress-existing`, `encrypt-existing` and `backfill-checksums` skip buckets whose stored form leaves their layer out.**
- **`s3-orchestrator admin bucket list` and the TUI's buckets pane gain stored form and factor columns.**

### v0.188.x

**Admission shares a full pool between virtual buckets ([#1434](https://github.com/afreidah/s3-orchestrator/issues/1434), v0.188.0)**

A request that found its admission pool full was refused at once, or after a brief `admission_wait`, so a virtual bucket running a bulk import that held the pool had every other virtual bucket's requests refused. A request that finds its pool full now waits in its virtual bucket's queue, and each slot that frees goes to the waiting virtual bucket holding the fewest. Requests naming a virtual bucket nobody declared share one queue. Background workers wait in a queue of their own beside the virtual buckets' and hold at most half the pool, instead of taking a free slot only below half full and waiting on a full pool one at a time.

**Operator action items after upgrade:**

- **`server.load_shed_threshold` is removed.** A config that still sets it, even to `0`, refuses to load. Delete the line.
- **`server.admission_wait` defaults to `1s`,** and `0` takes the default, so a full pool always queues. A full pool used to refuse at once by default. Set a shorter wait to refuse sooner.
- **A pool queues at most as many requests as it has slots.** Past that, the newest request of the virtual bucket with the most waiting is answered `503 SlowDown`.
- **Workers get a turn beside each busy virtual bucket.** While clients keep the pool full, background work used to hold one slot. It now takes its turn at freed slots like any one virtual bucket, up to half the pool, so replication, drain and cleanup keep pace with a busy instance.
- **`s3o_admission_rejections_total` gains `pool` and `reason` labels** (`queue_full`, `wait_expired`). Queries that `sum` it are unchanged.
- **New metrics:** `s3o_admission_queued{pool}` and `s3o_admission_wait_seconds{pool}`.
- **`s3o_load_shed_total` is removed.** The bundled dashboard's Load Shedding panel is now Admission Queue; update copies of the dashboard.

### v0.187.x

**A backend that signs `!` unescaped is learned and sent it literal ([#1945](https://github.com/afreidah/s3-orchestrator/issues/1945), v0.187.1)**

Some providers check a request's signature against a path that leaves `!'()*` unescaped, where SigV4 escapes them, and refuse every such request with `403 AccessDenied: signature mismatch`. Every stored copy's path carries a `!`, so such a backend could store nothing: its writes failed, its pending intents were probed with a `403` every reaper tick, and its cleanups exhausted to the DLQ. The first refused request is now sent once more with those characters literal, and a backend that takes it is sent them that way until restart.

**Operator action items after upgrade:**

- **The backend shows `escaped-path` under `unsupported`** in `/admin/api/status`, the TUI backend detail and the Unsupported Features panel, with `s3o_backend_unsupported{feature="escaped-path"}` set to 1.
- **Requeue its dead-lettered cleanups** with `s3-orchestrator admin cleanup-dlq requeue -backend NAME`. Its pending intents resolve on the reaper's next ticks.

**A conversion reads each object once ([#1469](https://github.com/afreidah/s3-orchestrator/issues/1469), v0.187.0)**

`encrypt-existing`, `decrypt-existing`, `compress-existing` and `decompress-existing` downloaded and converted every copy on its own, so a fleet at replication factor N cost N reads of each object. The copies of one object that hold the same bytes, by their stored layers and content hash, are now converted from one read, checked against the content hash, and written to each copy's own backend. A copy without a content hash, and an unmanaged one, is still read on its own.

**Operator action items after upgrade:**

- **`-max` and the `max` parameter count objects.** A capped pass stopped after that many copies; it now stops after that many objects have a copy converted.
- **The result gains `objects`,** the objects the pass converted a copy of. The other counts are still copies. The summary line reads `rewrote N copies of M objects, ...`.
- **A pass streams one step per object.** Its status is the worst of the object's copies, so an object with one copy that failed shows as `failed`.
- **A conversion buffers what it writes.** Each converted object is held in memory up to 32 MiB and in `spill_dir` above that, as a PUT is, since every copy is sent the same bytes.
- **A conversion checks its bytes against the content hash before writing.** A mismatch writes nothing, fails the object's copies, and counts under `s3o_integrity_checks_total` and `s3o_integrity_errors_total` with `operation="rewrite"`.
- **A read that finds a corrupt copy publishes `integrity.corruption_detected`,** as the scrubber does, and counts its checks under `s3o_integrity_checks_total{operation="read"}`.

### v0.186.x

**A prefix delete streams and runs to the end ([#1942](https://github.com/afreidah/s3-orchestrator/issues/1942), v0.186.0)**

A prefix delete answered only once every object was gone, so a large prefix outlasted the CLI and TUI request timeout and stopped partway, leaving the prefix partly removed. It is now a pass like `lifecycle`: it streams a line per object, `admin object-delete -prefix` previews the count before `-confirm`, and the TUI and the dashboard run it to the end.

**Operator action items after upgrade:**

- **Objects a prefix delete could not remove no longer fail the request.** `DELETE /admin/api/objects?prefix=` answers `200` with `status: "ok"` and them counted in `failed`, instead of `500`. Only a listing failure answers `500`.
- **`admin object-delete -prefix` without `-confirm` previews** the count from one listing page and exits `0`, instead of refusing with exit `1`.
- **The dashboard's prefix delete runs in the background.** `POST /ui/api/delete-prefix` answers `202` and `GET /ui/api/delete-prefix/status` reports the result. A second one while it runs answers `409`.
- **`lifecycle` streams one line per object.** Every object in a page sent a `step_start` before any of them finished. Each object now sends a single labeled `step_end` once its page settles.

### v0.184.x

**A slow backend is tried after the others ([#1431](https://github.com/afreidah/s3-orchestrator/issues/1431), v0.184.0)**

A backend that was up but slow never tripped its breaker, since nothing failed, and kept taking its share of reads and writes at full timeout cost. Each instance now times the calls whose length does not depend on object size and puts a backend under [pressure](configuration.md#backend_pressure) once too many of them run over three times its own baseline or hit the backend timeout. A backend under pressure is tried last for reads and writes and is still served.

**Operator action items after upgrade:**

- **On by default.** A backend under pressure takes writes only when the others have no room, and reads try its copy last. Set `backend_pressure.enabled: false` to keep the order unchanged.
- **New status field:** each backend in `/admin/api/status` carries `pressure` with its `reasons`, the last minute's `slow_share` and `timeout_share`, and `baseline_seconds`. The TUI backend detail shows it while a backend is under pressure.
- **New metrics and events:** `s3o_backend_pressure`, `s3o_backend_pressured` and `s3o_backend_latency_baseline_seconds`, and the `backend.pressure.demoted` and `backend.pressure.restored` notifications.
- **New service:** `backend_pressure` appears in `/admin/api/workers` and the worker metrics, ticking every 2 seconds on every instance.

**Queue depth gauges are counted on every instance ([#1591](https://github.com/afreidah/s3-orchestrator/issues/1591), v0.184.1)**

`s3o_pending_intents_depth`, `s3o_cleanup_queue_depth`, `s3o_cleanup_dlq_depth`, `s3o_notification_queue_depth`, `s3o_replication_pending` and `s3o_over_replication_pending` were published by the instance holding each worker's lock at the end of its tick, so between ticks, and after the shared value expired, every instance reported a stale figure. Every instance now counts them on each usage flush, and sets `s3o_drain_active` from the backend states it reloads on the same flush. No action is needed.

### v0.183.x

**Manual passes take their advisory lock ([#1795](https://github.com/afreidah/s3-orchestrator/issues/1795), v0.183.3)**

A manual rebalance or reconcile ran without the lock its scheduled service holds, so an overlap moved the same objects twice or listed every backend twice. Both now take that lock. The conversion passes, key rotation and backfill-checksums, which have no scheduled service, take locks of their own, so two manual runs cannot overlap. On SQLite, one worker's lock no longer blocks every other worker.

**Operator action items after upgrade:**

- **A rebalance, reconcile or backfill that finds its lock held answers `skipped`** with the reason `a <name> pass is already running`, as scrub and replicate already did. The scrub reason changes from `another instance is already scrubbing` to `a scrub pass is already running`.
- **A conversion pass or key rotation answers `409` while another one runs.** The four conversion passes and rotation share lock `1015`; backfill holds `1016`.
- **`POST /admin/api/reconcile` on an instance with no reconciler answers `200` skipped**, with the reason `reconciler not available`, instead of `503`.

**A server-side copy answered with no result falls back instead of recording an empty object ([#1824](https://github.com/afreidah/s3-orchestrator/issues/1824), v0.183.2)**

A backend that handles `CopyObject` as a plain PUT stores the empty request body and answers `200` with no `CopyObjectResult`. That was taken as a completed copy, so the destination was recorded with the source's size while the backend held 0 bytes, and every read of it failed. It is now a refusal: the copy falls back to reading the source and writing the destination, and the backend lists `native-copy` as unsupported from then on.

**Operator action items after upgrade:**

- **A backend that answered this way shows `native-copy` under `unsupported`** in `/admin/api/status`, the TUI backend detail and the Unsupported Features panel, with `s3o_backend_unsupported{feature="native-copy"}` at 1. Copies to it go through the orchestrator from then on.
- **Objects already recorded this way stay broken until they are written again.** Their rows claim bytes the backend does not hold.

**Unhashed copies are listed, and counted apart from the unmanaged ones ([#1684](https://github.com/afreidah/s3-orchestrator/issues/1684), v0.183.0)**

The unhashed count used to include unmanaged copies, which `backfill-checksums` never hashes, so it could stay above zero after a backfill finished. It now counts only the managed copies, and the unmanaged ones are reported beside it. `GET /admin/api/unhashed`, `admin unhashed` and the TUI's Integrity pane list the copies themselves, narrowed by backend and by whether the orchestrator manages them.

**Operator action items after upgrade:**

- **`unhashed_copies` in `GET /admin/api/status` counts managed copies only.** The unmanaged ones are in the new `unmanaged_unhashed_copies` field, and the dashboard's **No Hash** column follows the managed count.
- **`GET /admin/api/unreadable` returns more per copy.** Each entry keeps `key`, `backend`, `size_bytes` and `created_at` and gains the fields `GET /admin/api/object-locations` reports, including `managed` and `encrypted`. `admin unreadable` now prints a table.
- **`GET /admin/api/object-locations` reports `managed` for each copy.**

### v0.182.x

**The object browser pages folders as well as files ([#1921](https://github.com/afreidah/s3-orchestrator/issues/1921), v0.182.0)**

The dashboard's object browser used to page only a folder's files, so a folder holding many subfolders came back in one response however many it held, and a folder holding more than one page of files listed its subfolders again on every "Load more". A page now holds at most 200 entries, folders and files together behind one cursor, and only the folders on the page are totalled. The root of the tree loads through `/ui/api/tree` like every other folder, so the dashboard page no longer totals every bucket before it renders.

**Operator action items after upgrade:**

- **`/ui/api/dashboard` no longer carries `TopLevelEntries`.** `GET /ui/api/tree` with an empty prefix returns the same root, one page at a time.
- **The browser lists only what clients can list.** Copies recorded as unmanaged, such as an imported envelope no key can open, no longer appear in it. A folder's totals still count every copy's bytes.
- **A file in the browser shows the size the client wrote** rather than one copy's stored size, which differed for compressed and encrypted objects.
- **Each page lists its folders ahead of its files**, as the TUI does. `startAfter` may now name a folder, and `maxKeys=0` returns an empty page.

### v0.181.x

**Fleet figures are counters the writes keep ([#1883](https://github.com/afreidah/s3-orchestrator/issues/1883), v0.181.0)**

The fleet-wide gauges, the dashboard and `/admin/api/status` used to read their per-backend figures from a grouped pass over the whole ledger, which one instance ran every `telemetry.metrics.fleet_interval` and shared with the others. The transaction that changes a copy now charges the counters it counts in, so every instance reads the figures from a few rows on each usage flush, and the fleet snapshot service is gone. One migration (Postgres `00051`, SQLite `0037`) splits `backend_quota_stripes` by stored form and managed flag and rebuilds it from one grouped pass over `object_locations`.

**Operator action items before upgrade:**

- **Stop every instance on an older version before the first new one starts.** The migration changes the stripe table's primary key, so an older instance's writes fail once it has run.

**Operator action items after upgrade:**

- **`telemetry.metrics.fleet_interval` is removed.** The fleet gauges refresh on every `usage_flush.interval` (default 30s), and the dashboard and `/admin/api/status` read the counters on each request. A config that still sets it is accepted and the setting ignored.
- **The `fleet_snapshot` service is gone** from `/admin/api/workers`, the TUI Workers pane and the worker metrics. Advisory lock `1013` is now held briefly by the instance raising capacity warnings.
- **Capacity warnings are raised once an hour per backend across the fleet** with Redis, instead of once per hour by each instance that computed the snapshot.
- **`s3o_replication_pending` and `s3o_over_replication_pending` are published after each replication tick** rather than every `fleet_interval`, and only while replication runs.
- **The verification coverage gauges are published only while the scrubber runs** (`integrity.scrubber_interval` above zero).
- **`/admin/api/replication` counts the replication queue on each request.** It no longer answers `503` before a first snapshot, and `computed_at` is the time of the read. The TUI Replication pane shows that time as `read at`.
- **`ReconcileUsage` corrects every counter**, so a reconcile can now report a backend whose copy counts drifted with a byte correction of zero.

### v0.180.x

**Replication drains a queue instead of scanning the ledger ([#1903](https://github.com/afreidah/s3-orchestrator/issues/1903), v0.180.0)**

The replicator and the over-replication cleaner used to find their work by scanning the whole ledger on every pass, and the replication gauges did the same, so the cost grew with the ledger and competed with client writes. A write that leaves a key off the factor now queues the key in its own transaction, and the workers drain that queue. The queue is rebuilt from the ledger on the first pass after a start, and whenever the factor, the backends refusing reads or the configured backends change. One migration (Postgres `00050`, SQLite `0036`).

**Operator action items after upgrade:**

- **The first pass after every start rebuilds the queue** with one grouped query over the ledger.
- **The over-replication cleaner runs inside the `replication` service.** `/admin/api/workers`, the TUI Workers pane and `s3o_worker_ticks_total` report its ticks under `replication`. Its log component, usage workload and `s3o_worker_cycles_total` label stay `over_replication`.
- **A manual replicate or over-replication cleanup answers `skipped` while a replication pass is running**, instead of running beside it.
- **New endpoint `POST /admin/api/replication/rebuild`** rebuilds the queue on demand, also as `s3-orchestrator admin replication-rebuild` and in the TUI Ops menu.

### v0.179.x

**Parts of one upload record together, and completion reads parts ahead ([#1882](https://github.com/afreidah/s3-orchestrator/issues/1882), v0.179.21)**

Recording a part used to lock its upload row exclusively, so parallel part uploads to one upload recorded one at a time. Part records now share the row, while an abort and a completion still wait for them. `CompleteMultipartUpload` used to wait for each part's first byte only after the part before it had been copied. It now keeps the GETs of the next four parts open while it copies, and reads the upload row once instead of twice. A PUT and the commit of a second copy now charge the quota stripes as their last statement, so the stripe row is held for less time.

**Operator action items after upgrade:**

- **A completion sends up to five part GETs to the upload's backend at once.** `backend_timeout` covers each GET's wait for a response, and then its body from when the part is copied, so a part waiting its turn is not timed.

**Client deletes settle after the response, and workers wait on a full pool one at a time ([#1881](https://github.com/afreidah/s3-orchestrator/issues/1881), v0.179.20)**

Client deletes, overwrites and multipart cleanup used to wait for the slowest backend delete, holding their admission slot. They are now answered once the transaction commits, and the deletes run after the response. Background workers used to queue on a full admission pool, which handed each freed slot to a worker before any client.

**Operator action items after upgrade:**

- **A successful response no longer means the bytes are gone.** The object is already unreachable, and its bytes stay counted as orphan bytes until the delete finishes.
- **New gauge `s3o_detached_settles_depth`** counts requests whose deletes are running after the response. Past 256 per instance a request settles before it answers.
- **Workers slow down while the admission pool is at least half full.** Replication, drain and cleanup run one item at a time until it drops below half, and clients get the rest.

**Bulk deletes run in groups of 100 keys ([#1877](https://github.com/afreidah/s3-orchestrator/issues/1877), v0.179.18)**

`DeleteObjects`, prefix deletes and lifecycle expiry used to remove a whole batch in one transaction, holding a lock on every key until it ended. Concurrent large batches could exhaust the Postgres lock table and fail with `out of shared memory`, including unrelated writes. Each group of 100 keys is now its own transaction. Queueing cleanup rows, clearing intents and charging quota stripes are one statement per transaction instead of one per row, which also applies to multipart abort and completion cleanup. No migration.

**Operator action items after upgrade:**

- **A bulk delete can now partly succeed.** If a group fails, its keys report errors and stay in place while the other groups' keys are deleted. It used to be all or nothing. Retrying the failed keys is safe.

**Webhooks from api instances, bounded method labels, digests enforced ([#1884](https://github.com/afreidah/s3-orchestrator/issues/1884), v0.179.17)**

Instances in `api` mode never installed the event emitter, so client write events raised there were dropped. They now reach the outbox from every mode, and delivery stays on workers. An unknown HTTP method is counted under `OTHER`, because an unauthenticated client could otherwise create metric series without limit.

Declared body digests are now enforced, as AWS does: `Content-MD5`, `x-amz-checksum-*` headers and a hex `X-Amz-Content-Sha256`.

**Operator action items after upgrade:**

- **A client sending a wrong digest now gets a 400.** It used to succeed. Requests that were signing a hash they never computed correctly will start failing.
- **Webhook volume from `api` instances starts.** Endpoints subscribed to object events will see the events those instances were dropping.
- **A rejection reason is renamed.** `s3o_auth_streaming_rejections_total{reason="trailer_checksum_mismatch"}` is now `reason="checksum_mismatch"`, and it also counts header digests.

**Compressed reads and writes use every core and stop paying per frame ([#1880](https://github.com/afreidah/s3-orchestrator/issues/1880), v0.179.16)**

The shared codec gave the whole process one encoder and one decoder, so every request compressing or decompressing queued for them. Each now has a slot per core. A whole read of a compressed object over 1 MiB reads its seek table, then streams the stored bytes in one GET instead of one GET per frame. A read of an encrypted compressed object unwraps its key once instead of once per frame, which with Vault was one network call per frame.

No migration or config change. Backend API calls and key provider calls for whole compressed reads fall sharply. Peak memory rises with the number of requests encoding or decoding at once, up to one slot per core.

**Claims leave connections free ([#1879](https://github.com/afreidah/s3-orchestrator/issues/1879), v0.179.15)**

Claims waiting on a backend's lock each held a database connection, so a queue on the lock could take the whole pool and stall queries unrelated to the claim. Claims now hold at most half of `database.max_conns` per instance, and the rest wait without a connection. A claim takes its backend locks in one statement, and a batch delete its key locks in one statement. A claim on a backend with no ceiling, and a new multipart upload on any backend, no longer reads the capacity sums, whose cost grows with the cleanup backlog.

No migration or config change.

**Listings scan a key range ([#1878](https://github.com/afreidah/s3-orchestrator/issues/1878), v0.179.13)**

Prefix queries state a byte range instead of a `LIKE` pattern, and a delimited listing stops at its page. A listing used to scan to the end of the index once a pooled connection moved it to a generic plan, and a delimited one read every entry after its cursor.

- A delimited listing returns a key equal to the bound just past a group, such as `logs0` beside `logs/`. It used to drop that key.
- A delimited page that ends on a group carries the group's name as its continuation token, and a cursor equal to a group name resumes past that group. `start-after=logs/` with delimiter `/` no longer returns `logs/`.
- On Postgres, the dashboard's directory view sorts in byte order, as it does on SQLite. It also shows one-character file names under a prefix holding `_` or `%`, and whole child names under a non-ASCII prefix. Both used to be cut or dropped.
- On Postgres, `ListMultipartUploads` sorts keys in byte order, as it does on SQLite.

**Operator action items after upgrade:**

- No config change required. Migration 00049 builds `idx_object_locations_listing` and `idx_multipart_uploads_key_collate_c` with `CREATE INDEX CONCURRENTLY`, then drops `idx_object_locations_key_collate_c_covering` and both `text_pattern_ops` indexes concurrently, so it does not block writes.
- **Disk peaks during the migration**, because the new listing index and the one it replaces both exist until the drop. Afterwards the two indexes that remain on `object_locations` take less space than the two they replace: at 1.7 M rows the listing index is 190 MB and the dropped pattern index was 66 MB.
- Migration 00049 cannot run inside a transaction. A failed `CREATE INDEX CONCURRENTLY` leaves an invalid index behind that needs dropping before the migration is retried.

**One S3 dispatch, error mapping and XML writer ([#1858](https://github.com/afreidah/s3-orchestrator/issues/1858), v0.179.8)**

Log queries and alerts that read S3 refusals need updating.

- A missing key answers `NoSuchKey` with AWS's message, `The specified key does not exist.`, on every route. GET and HEAD used to say `object not found`.
- An S3 failure no S3 error describes answers `502 InternalError` with AWS's generic message. It used to carry a per-operation one such as `Failed to store object`.
- `s3.BucketDenied` and `s3.ActionDenied` audit entries carry the same attributes as `admin.ActionDenied`: `method`, `path`, `client_addr`, `operation`, `resource`, `required`, `held` and `reason`. `requested_bucket` and `bucket` are now `resource` (as `bucket:<name>`), and the entries no longer carry `duration`. Both warnings read `request not permitted by grant`.
- `s3.RateLimitRejected` and `admin.RateLimitRejected` name the client as `client_addr`. It used to be `client_ip`. `s3.LoadShed`, `s3.AdmissionRejected` and `http.PanicRecovered` gain `client_addr`.
- `PutObjectTagging` and `DeleteObjectTagging` write one audit entry each. They used to write a second one under the same event name.
- A `CompleteMultipartUpload` carrying `If-None-Match: *` is refused with `412` when the key already holds an object. The check used to look up the wrong key and never refuse.
- A panic in a dashboard route answers a JSON `500` with a request ID and counts under `s3o_http_panic_recovered_total{route="ui"}`. It used to reset the connection.
- Every S3 XML response carries `Content-Length`.

**One copy loop, charged probe reads ([#1857](https://github.com/afreidah/s3-orchestrator/issues/1857), [#1825](https://github.com/afreidah/s3-orchestrator/issues/1825), v0.179.7)**

- A backend-to-backend copy refuses a source whose bytes are not the size its row records. Replication and CopyObject move on to the next copy; a rebalance or drain move and a stored-form rewrite stop for that object instead of placing damaged bytes.
- CopyObject's fallback streams the source copy to the destination as replication does. It used to buffer the whole object in memory or a temp file first.
- The reads reconcile makes to classify a key it found on a backend are charged to that backend's API and egress usage. During a database outage, the reads a GET or HEAD makes to learn how the newest copy is stored run under `server.backend_timeout` and are charged as well.

**One pass definition for the admin API and the dashboard ([#1855](https://github.com/afreidah/s3-orchestrator/issues/1855), v0.179.6)**

Scripts that read admin API or dashboard responses need updating.

- The four bulk rewrites and key rotation report `"status": "ok"` like every other pass. They used to report `"complete"`. A bulk rewrite that skips carries its `reason`.
- A confirmed backend purge answers `{"status": "ok", "backend": ..., "purged": N}` in JSON mode too, as the stream's result does. It used to answer `{"status": "backend purged", "backend": ...}`.
- A `/admin/api/cache/*` request with caching off answers 503 with the standard `{"error": ...}` body. It used to answer `{"status": "disabled", "reason": ...}`.
- A request naming a missing object, user, bucket or backend answers 404 with its own message, such as `object not found`, where some routes used to say `not found`. A tag set of the wrong shape on the tag routes is a 400 as before.
- Dashboard status polls report `running`, `idle`, `ok`, `skipped` or `failed`, with the admin API's response for the same pass under `result`. They used to report `done` or `error` with the counts at the top level under dashboard-only names: the over-replication count is now `copies_removed`. A bulk rewrite with its encryptor or codec missing reports `failed` with the reason, as the admin API answers 400.
- The dashboard's delete, prefix delete and upload answer with the admin API's object responses: `{"deleted": N}`, `{"deleted", "failed", "total"}` with a 500 on a partial prefix delete, and `{"etag": ...}`.
- Every dashboard API route refuses methods other than its own with 405. GET routes used to accept any method.
- `admin.ActionDenied`, `admin.ControlPlaneDenied` and `ui.ActionDenied` audit entries carry the same attributes: `method`, `path`, `client_addr`, `operation`, `resource`, `required`, `held` and `reason`. The object-route entry's `bucket` attribute is now `resource` (as `bucket:<name>`), and the dashboard entry gains `required`, `held` and `method`.
- The backend name a pass is limited to is checked against the configured backends, as grants and dashboard syncs check it.

**Shared helpers for backends, counters, encryption, compression and logging ([#1861](https://github.com/afreidah/s3-orchestrator/issues/1861), v0.179.5)**

- `/admin/api/logs` shows a group-valued attribute as dotted keys with plain values. It used to show `[{"Key":..,"Value":{}}]`. A logger's own attribute keeps the group it was added under, and an empty attribute no longer appears under an empty key.
- A Vault key provider stops renewing its token when startup fails after building it, on a bad previous key or an invalid encryption chunk size. A renewal in flight stops at shutdown.
- While the Redis breaker is open, every Redis call is refused straight away with `redis unavailable`, shared state included.
- Backend errors read `<operation> failed: <cause>` for every call.
- Work that panicked inside a traced call is recorded as an error on its span and its operation metric. It used to be recorded as a success.
- Circuit breaker transition logs drop the duplicate `name` attribute; `breaker_name` carries it.
- The pending reaper's failed delete and promote logs no longer carry `outcome`.

**One report per worker pass, one periodic loop, shared verification ([#1854](https://github.com/afreidah/s3-orchestrator/issues/1854), v0.179.4)**

Logs, metrics and alerts that read a worker's completion lines need updating.

- Every background pass reports once, through the `<worker>.complete` audit entry. These log lines are gone:
  - `<name> cycle complete`, `pass completed`, `queue processed`, `pending queue processed` and `outbox drained`
  - `scrub completed`, `expiration completed`, `reconcile complete` and `backfill batch starting`
  - the admin-run `replication cycle completed`, `surplus cleanup completed` and `rebalance completed`
- A pass now writes its entry when it failed, set out to process anything, or deferred work. A pass whose every item was skipped used to write none.
- `s3o_lifecycle_runs_total` is removed. Use `s3o_worker_cycles_total{service="lifecycle"}`; the bundled Grafana dashboard is updated.
- `s3o_worker_cycles_total` gains the `lifecycle`, `multipart_cleanup`, `notifier`, `backfill` and `purge` services, and counts admin-run reconciles.
- The `storage.MultipartCleanup` audit event is now `multipart_cleanup.complete`.
- `reconcile.complete` has one shape for both passes. The scheduled pass's `skipped` is now `not_imported`, and a backend whose scan failed counts as failed.
- `POST /admin/api/reconcile` reports `backends_failed`. A pass where every backend failed used to look like a clean one.
- A tick the database was down for counts as `skipped` in `s3o_worker_ticks_total` and leaves the worker's last success where it was, so staleness alerts fire during an outage. It used to count as a success.
- A worker whose batch listing fails now fails its tick: the cleanup queue, the pending reaper, the notifier and the scrubber used to log the error and count the tick as a success. A scheduled reconcile with no buckets declared also fails.
- The usage flush appears in `/admin/api/workers` and the worker tick metrics as `usage_flush`, and a tick where any step failed counts as failed. With adaptive flushing on, a backend already near its limit at startup is flushed at the fast interval from the first tick.
- Every interval is counted from the end of the previous tick. A pass that ran past its interval used to be followed straight away by another.
- A pass run from the admin API carries that request's `request_id` in its audit entries instead of minting a new one, and a backfill run gets one ID and one span instead of one per page.
- A backfill or purge whose listing fails is answered `500`. A backfill used to answer `200` with `done: false`.
- Verifying one key from the admin API counts in `s3o_integrity_checks_total{operation="scrub"}`. A replica that fails verification publishes `integrity.corruption_detected`, as a corrupt scrubbed copy does.
- The rebalancer counts a destination's orphaned and in-flight bytes against its room, as the claim on it does, so it no longer plans moves the destination would refuse.
- A pending intent dropped because its backend was removed writes a `pending_reaper.dropped` audit entry with `reason`, as a 404 drop does.
- On the progress stream, a replication or over-replication object with nothing to do and an item refused an admission slot report `skipped` rather than `ok` or nothing.
- The scrubber registers no service at all while `integrity.scrubber_interval` is 0, rather than counting a skipped tick every interval.

**Config validation, defaults, restart reporting and admission pools ([#1859](https://github.com/afreidah/s3-orchestrator/issues/1859), v0.179.3)**

A config that loaded before may now be refused at startup: check it with `s3-orchestrator validate` before upgrading.

- A negative count, size, interval or timeout is refused at load wherever one used to be silently rewritten to its default or passed through. This covers:
  - `rate_limit.cleanup_interval`, where a negative value used to panic at startup, and `rate_limit.cleanup_max_age`
  - the database and backend circuit breakers
  - the server's timeouts, `max_object_size` and `shutdown_delay`
  - `database` pool settings
  - `replication`, `cleanup_queue`, `reconcile` and `lifecycle.batch_size`
  - `cache.ttl` and notification endpoint timeouts and retries
  - `debug.flight_recorder.min_age`, `encryption.vault.renew_interval` and `write_path.pending_pattern`
- Validation messages name the field's path, such as `backends[0].endpoint is required` or `rebalance.interval must be positive (got -1h0m0s)`. The provisioning API's bucket validation messages are unchanged.
- Setting only `server.max_concurrent_writes` or only `max_concurrent_reads` splits the admission pools, and the other pool takes `max_concurrent_requests`, or 1000 when that is unset too. Setting one used to install no admission control at all, so the bounded-upload example in the performance guide did not bound anything.
- A manual rebalance or replication run with these settings unset uses the config defaults the scheduled workers use: the `pack` strategy and a replication batch of 50. A manual run used to default to `spread` and 100.
- Restart reporting lists each changed setting by its path and covers every setting a reload cannot apply:
  - Settings that were never reported now are, among them `cleanup_queue`, `reconcile`, `write_path`, `cache`, `notifications`, `rate_limit.trusted_proxies`, `backends[].credential_source`, `server.backend_timeout` and `encryption.vault`.
  - `telemetry` is no longer reported after every reload once `require_listener` is in the file.
  - `server.shutdown_delay`, which is read live, is no longer reported.
  - A change to `unsigned_payload` on an `http` backend is now reported.
- A reload whose usage limits do not compile is refused as `validation_failed` before anything changes. It used to swap the config in and report `partial_applied`.
- A worker instance's admin API authenticates against the credential registry a provisioning change or reload rebuilds, as an API instance does. It used to keep the registry it started with, so a revoked credential kept working there until a restart.
- A pending reaper that fails to build fails startup, like every other worker. An optional feature that fails to build, such as the object cache, the flight recorder or the notifier, is logged as a warning instead of being skipped silently.
- A worker cycle with nothing to do no longer logs `cycle complete`. The notifier used to log every 2 seconds while idle.

**Store engines read whole rows, SQLite prefixes match case ([#1856](https://github.com/afreidah/s3-orchestrator/issues/1856), v0.179.2)**

- On SQLite, a prefix now matches keys byte for byte, as S3 and PostgreSQL match them. A listing, count or dashboard directory under `bucket/photos/` used to include `bucket/Photos/`, and so did a delete by prefix, lifecycle expiration and multipart upload listings scoped by prefix.
- On SQLite, a stored timestamp that does not parse is reported as an error wherever it is read. A cleanup row's claim and dead-letter times, a drain's finish time, a credential's last use and a multipart completion mark used to read back as the zero time or as unset.

**Grant permissions, dashboard buckets, admin throttling and provisioning checks ([#1850](https://github.com/afreidah/s3-orchestrator/issues/1850), v0.179.1)**

- `PUT /admin/api/provisioning/grants/{id}/{name}` naming no permissions answers `400`. On a bucket it used to write a grant carrying every permission. `POST /admin/api/provisioning/grants` naming none on a backend or the instance now writes `admin-all`, as the request documents; it used to be refused. A bucket grant created that way still carries every data-plane permission.
- `/ui/api/dashboard` lists only the buckets the signed-in user may list, as the page and the tree already did. The page's bucket pickers and configuration summary are cut to the same set.
- A throttled admin API call answers `429` with a JSON error and is audited as `admin.RateLimitRejected`. It used to get an S3 XML `SlowDown` body and an `s3.RateLimitRejected` entry. S3 refusals are unchanged.
- `POST /admin/api/reconcile?backend=` naming a backend this instance does not serve answers `400`, as scrub and the conversion passes do. It used to fail inside the pass with `500`.
- The provisioning API refuses a bucket name containing `/` and a `max_multipart_uploads` below 0 or above 2147483647 with `400`, as the config file does. The config file now refuses the same upper bound. An invalid CORS rule's message now reads `bucket is not valid` rather than `bucket cors rules are not valid`.

**Write-path statuses, promoted tags, usage charges and cycle events ([#1851](https://github.com/afreidah/s3-orchestrator/issues/1851), v0.179.0)**

Both engines apply a migration on startup that adds a nullable `tagging` column to `pending_objects` (PostgreSQL 48, SQLite 35). A write the pending reaper finishes now carries the tags it was sent with; it used to keep the tags of the object it replaced.

- CompleteMultipartUpload answers `507 InsufficientStorage` when its backend has no room and `503 ServiceUnavailable` during a database outage, and CopyObject's commit answers 503 during an outage; both used to answer `502 InternalError`. Both now count in `s3o_degraded_write_rejections_total`.
- Every backend call is charged where it is sent. A PUT is charged its ingress once the bytes land, whether or not the write is recorded afterwards; a failed commit used to be charged as a call without bytes. Native CopyObject, copy-source and probe HEADs, failed copy and assembly PUTs, and failed part reads are now charged; they used to go uncharged. Usage limits can therefore be reached slightly sooner than before.
- `replication.completed`, `rebalance.completed` and `lifecycle.completed` are published from scheduled cycles as well as operator runs, and only when the cycle copied, moved, deleted or failed something. Scheduled replication and rebalance cycles used to publish nothing, and an operator run that did nothing used to publish anyway.
- Invalidating a key through `DELETE /admin/api/cache/keys/{key}` no longer drops a different object whose key starts with it and an exclamation mark, such as `photo.jpg!backup` beside `photo.jpg`.

### v0.178.x

**Helm chart and Nomad pack published with each release, memory limit from the container ([#1440](https://github.com/afreidah/s3-orchestrator/issues/1440), v0.178.0)**

The Helm chart is published to `oci://ghcr.io/afreidah/charts/s3-orchestrator` at the release version and signed with cosign, and a Nomad pack, `s3_orchestrator`, is attached to the GitHub Release. Upgrading a release of the chart from the repository:

- `env` is removed. Drop `GOMEMLIMIT` and `GOMAXPROCS`; anything else moves to `extraEnv` as a list of `name`/`value` entries.
- The default resources no longer set a CPU limit, and request 1Gi of memory to match the limit. The default `ephemeral-storage` limit rises to 11Gi to cover the new 10Gi spill directory at `/tmp`, which uploads over 32 MiB need; size it with `spill.sizeLimit`.
- `ingress.className` defaults to empty, the cluster's default IngressClass, and `ingress.annotations` to none. Set both to keep ingress-nginx.
- `secrets` gains `UI_SESSION_SECRET`, which the default `config.ui` reads. Set it, or turn the UI off.
- The chart refuses `database.driver: sqlite`, and more than one replica or autoscaling without `redis` in the config.
- A chart installed from a checkout has no `appVersion` and needs `image.tag`.
- `values.schema.json` rejects unknown keys, so a misspelled value fails the install instead of being ignored.

The Nomad job in `deploy/nomad` now takes variables, with production values in `s3-orchestrator.vars.hcl`. It reads its config from a file, takes secrets as environment variables, uses Vault through workload identity, deregisters 5 seconds before SIGTERM, and allows 90 seconds for the drains.

The process now sets its Go memory limit to 90% of the cgroup v2 memory limit it runs under, unless `GOMEMLIMIT` is set. A deployment that sets `GOMEMLIMIT` or `GOMAXPROCS` only to follow the container's limits can drop them. No migration and no config change.

**Every usage dimension reported, limited or not ([#1805](https://github.com/afreidah/s3-orchestrator/issues/1805), v0.178.5)**

`usage_limits` in `/admin/api/status` lists every dimension of each backend's usage, not only the limited ones: egress, ingress, then each request budget, or a `requests` entry with no `budget` holding the backend's total calls when it has no budgets. A dimension with no limit has `limit: 0`. A client that took every entry as an enforced limit should skip those. The TUI dashboard lists every backend's dimensions, one group per backend, under the capacity bars and the summary, with both blocks sharing their columns. The TUI backend detail and `admin status` list every dimension the same way, with `no limit` where there is none. No migration and no config change.

**Encrypted objects readable after a chunk size change ([#1826](https://github.com/afreidah/s3-orchestrator/issues/1826), v0.178.7)**

Reads now use the chunk size each encrypted object was written with instead of the configured `encryption.chunk_size`, so changing the setting no longer makes existing objects unreadable. Objects that became unreadable after an earlier change can be read again with no other action. No migration and no config change.

**Operator operations report what they did ([#1820](https://github.com/afreidah/s3-orchestrator/issues/1820), v0.178.16)**

The dashboard's Sync imports only the chosen bucket's keys; it used to list and import the whole backend. A streamed admin pass that fails ends with the endpoint's failure message, as the JSON response does, rather than the internal error, and a bulk rewrite the JSON mode refuses with 400 now ends its stream failed with the reason instead of skipped. `POST /admin/api/object-scrub` admits each read against the backend's whole egress limit, without the scrub sweep's reserve, and reports a copy the limit refuses as `declined` rather than `unreadable`. No migration and no config change.

**Admin and dashboard requests refuse malformed input ([#1822](https://github.com/afreidah/s3-orchestrator/issues/1822), v0.178.17)**

A malformed count parameter (`max`, `batch_size`, `delay_ms`, `limit`, `maxKeys`) on the admin API or the dashboard now answers 400 instead of being read as absent, which for `max` meant the whole fleet. An unknown `level` or a `since` or `before` that is not RFC3339 on the logs endpoints answers 400 instead of being ignored, and `PUT /admin/api/log-level` with an unknown level answers 400 instead of setting `info`. A JSON request body with anything after its first value is refused. `PUT /admin/api/objects/{key}` stores a zero-byte object instead of answering 411, and `PUT /admin/api/objects/tags/{key}` answers with the set ordered by key, as a read returns it. Bulk rewrite responses and the dashboard's encrypt, compress and decompress status now include `changed`. `server.log_level` accepts any case. In `docs/openapi.yaml`, `budget` and `operations` in `usage_limits` are no longer marked required, matching responses that omit them. No migration and no config change.

**One running configuration ([#1843](https://github.com/afreidah/s3-orchestrator/issues/1843), v0.178.15)**

Every component now reads its reloadable settings from one copy of the running config, which a reload replaces once validation passes, before the hooks run. The `worker_configs`, `runtime_config`, `ops` and `ui_handler` entries in the reload status are gone; the quota gauge refresh `runtime_config` performed reports as `quota_metrics`. No migration and no config change.

**A refused reload leaves the bucket set as it was ([#1827](https://github.com/afreidah/s3-orchestrator/issues/1827), v0.178.14)**

A reload's validation no longer publishes the new bucket set, so a reload another hook refuses leaves the admin endpoints, CORS and the reconciler on the buckets S3 authentication still serves. The `bucket_credentials` and `bucket_cors` entries in the reload status are one `provisioning` entry, and its validation now also checks stored CORS rules. A bucket or credential change through the provisioning API after a reload now rebuilds from the reloaded config file instead of the one the process started with. No migration and no config change.

**Redis recovers on the breaker watchdog's schedule ([#1838](https://github.com/afreidah/s3-orchestrator/issues/1838), v0.178.13)**

A Redis counter backend in fallback is now probed by the circuit breaker watchdog, like the database and the backends: the first PING comes once `redis.open_timeout` (default: 15s) has passed and then every `open_timeout`, instead of every 5 seconds. Lower `open_timeout` to recover faster. `s3o_circuit_breaker_internal_errors_total` is removed: it counted every ordinary Redis failure rather than a breaker fault, and nothing else reported to it. Drop alerts and panels that query it. No migration and no other config change.

### v0.177.x

**Admin state shared across instances ([#1572](https://github.com/afreidah/s3-orchestrator/issues/1572), v0.177.0)**

With Redis configured, an admin cache flush or invalidation now reaches every instance's cache, not only the one that answered, and each instance empties its cache when its Redis subscription connects or reconnects. Every instance publishes a report of its id, mode, version, log level, last config reload and worker health every 15 seconds, listed by the new `GET /admin/api/instances` and `admin instances`. `GET /admin/api/workers` now shows each worker's latest tick across the running instances, with a new `instance` field naming the instance that ran it. Every admin response carries an `X-S3o-Instance` header naming the instance that answered. Provisioning change announcements now carry a JSON payload; an instance still on an older version treats one as a change, and a newer instance treats an older one's message as a resync, so a rolling upgrade needs no ordering. No migration and no config change.

### v0.176.x

**Backends remember the optional features they refuse ([#1793](https://github.com/afreidah/s3-orchestrator/issues/1793), v0.176.0)**

Range, multi-object delete and server-side copy are now learned the same way: the first refusal of each logs one warning, sets the new `s3o_backend_unsupported{backend, feature}` gauge to 1, and the backend takes the fallback without asking again until the instance restarts. A server-side copy refused with `NotImplemented` or `MethodNotAllowed` used to be retried natively on every copy, with a HEAD and a warning each time, and counted toward the `CopyObject` circuit breaker; it is now refused once and never counts. The `backend declined batch delete` info log is replaced by the shared warning. `/admin/api/status` lists each backend's refused features as `unsupported` (`range`, `batch-delete`, `native-copy`), and the TUI shows them in the backend detail. The bundled Grafana dashboard gains an Unsupported Features table. No migration and no config change.

### v0.175.x

**The limit nearest full on the TUI dashboard and in `admin status` ([#1596](https://github.com/afreidah/s3-orchestrator/issues/1596), v0.175.0)**

The TUI Dashboard's summary opens with a `nearest limit` line naming the backend and the limit that is closest to full across every storage quota and usage limit, how full it is, its used and limit figures and, for a usage limit, how long until that backend's cycle resets. A storage quota never resets, so it shows no reset. `admin status` prints the same as a `Nearest limit:` line above `DB healthy:`. A fleet with no limits reads `no limits set`. The TUI Backends table's `USE%` column now sorts by the exact share used, so the fuller of two backends at the same whole percentage sorts after the other. No migration and no config change.

### v0.174.x

**The database circuit breaker counts only availability failures and recovers by ping ([#1559](https://github.com/afreidah/s3-orchestrator/issues/1559), v0.174.0)**

The database breaker now counts only failures that say the database cannot serve: a broken or refused connection, and the PostgreSQL SQLSTATEs or SQLite result codes for a server that is unreachable, refuses the credentials, has run out of resources, is shutting down, or cannot read or write its files. A duplicate key, a serialization conflict, a constraint violation, a cancelled statement, a busy SQLite database or a client hanging up mid-request no longer counts toward `circuit_breaker.failure_threshold`, so a healthy database answering those can no longer take an instance into degraded mode.

While open, the breaker refuses every query; no client request is let through as a probe any more. The breaker watchdog pings the database every `circuit_breaker.open_timeout` and closes the circuit as soon as a ping succeeds, so recovery no longer waits for client traffic. Every circuit breaker now has two states, so `s3o_circuit_breaker_state` is 0 (closed) or 1 (open) and never 2, and no transition to or from `half-open` is counted or logged. An alert on `s3o_circuit_breaker_state == 2` will no longer fire; use `> 0`. No migration and no config change.

### v0.173.x

**One name per worker, shared cycle metrics, and batched lifecycle deletes ([#1428](https://github.com/afreidah/s3-orchestrator/issues/1428), v0.173.0)**

Each background worker now goes by its workload's name everywhere: its service in `/admin/api/workers` and the TUI Workers pane, the `service` label on the `s3o_worker_*` metrics, the `worker` label on `s3o_worker_admission_rejections_total`, its log `component`, and the `component` label on `s3o_encryption_flag_mismatch_total`, where a hash pass now reports `scrub`, `backfill` or `replication` instead of `scrubber` or `replicator`. The renamed services are `over_replication_cleanup` to `over_replication`, `cleanup_queue` to `cleanup` and `scrubber` to `scrub`; the renamed log components are `replicator` to `replication`, `rebalancer` to `rebalance`, `drainer` to `drain`, `cleanup_worker` to `cleanup`, `scrubber` to `scrub`, `reconciler` to `reconcile` and `flight-recorder` to `flight_recorder`; the admission labels `replicator`, `rebalancer` and `drainer` become `replication`, `rebalance` and `drain`. The supervisor's `service` attribute on start, stop and restart log lines uses the same names, with underscores: `usage_flush`, `fleet_snapshot`, `cb_watchdog`, `flight_recorder`, `provisioning_watch`, `multipart_cleanup` and `notifier` among them. Update alerts, dashboards and log queries that match the old names.

`s3o_replication_runs_total`, `s3o_replication_duration_seconds`, `s3o_over_replication_runs_total`, `s3o_over_replication_duration_seconds`, `s3o_rebalance_runs_total` and `s3o_rebalance_duration_seconds` are removed. Every worker pass is now counted on `s3o_worker_cycles_total{service, outcome}` and timed on `s3o_worker_cycle_duration_seconds{service}`, which also cover drain, scrub, cleanup, the pending reaper and reconcile. `s3o_replication_runs_total{status="error"}` becomes `s3o_worker_cycles_total{service="replication", outcome="error"}`; the rebalance metrics lose their `strategy` label. The bundled Grafana dashboard is updated.

A pass that did something writes one `<name>.complete` audit entry carrying `planned`, `succeeded`, `failed`, `skipped`, `deferred`, `outcome`, `duration`, `usage` and the worker's own count. `replication.complete`, `over_replication.complete` and `rebalance.complete` keep their names with this shape (`objects_checked` and `objects_failed` become `planned` and `failed`; `objects_moved` becomes `succeeded`), drain, scrub, cleanup and the pending reaper gain one, and the reconcile entry `storage.ReconcileComplete` becomes `reconcile.complete`. A manual reconcile now runs under the `reconcile` workload, so its backend requests are no longer charged as `unknown`.

Lifecycle expiry deletes each page of expired objects with one multi-object delete, so the backends receive one batch request per page instead of one DELETE per copy. No migration and no config change.

### v0.172.x

**Backend detail in the TUI and a fuller status response ([#1419](https://github.com/afreidah/s3-orchestrator/issues/1419), [#1414](https://github.com/afreidah/s3-orchestrator/issues/1414), v0.172.0)**

`/admin/api/status` gives each backend a `profile` (`endpoint`, `region`, `bucket`, `max_object_size`), `unhashed_copies` and `active_multipart_uploads`, and each request budget in `usage_limits` lists the `operations` it charges. A top-level `instance` names the instance that answered: `id`, `version`, `mode` and `started_at`. All of it is additive. `/ui/api/dashboard` gains `Profiles`. The TUI Backends table drops its REFUSED, API, INGRESS, EGRESS and SAVED columns; those figures, with every usage limit against its ceiling, move to a detail block under the table that follows the cursor. `admin status` prints an `Instance:` line under `DB healthy:`. A reload that changes a backend's `max_object_size` now logs that the change needs a restart, as it always did, instead of skipping it silently. No migration and no config change.

### v0.170.x

**Each backend's usage cycle on every surface ([#1772](https://github.com/afreidah/s3-orchestrator/issues/1772), v0.170.0)**

`/admin/api/status` gives each backend a `usage_cycle` with its `start`, `next_reset` and `timezone`. The top-level `usage_period` stays for older clients but is only the calendar month in UTC; read each backend's `usage_cycle` instead. The TUI marks each usage-limit bar with its backend's cycle and drops the fleet-wide period from the dashboard and the Backends title, `admin status` adds a Cycle column to the usage-limits table in place of the `Usage period:` line, and the web dashboard's Monthly Usage section becomes Usage with a Cycle column. In `/ui/api/dashboard`, `UsageLimits[*].Period` now encodes as `{"reset_day", "timezone"}` instead of an empty zone, and `UsageCycles` carries each backend's cycle. A new gauge, `s3o_usage_cycle_reset_timestamp_seconds{backend}`, publishes each backend's next reset. No migration and no config change.

### v0.169.x

**Usage counted per backend cycle ([#1771](https://github.com/afreidah/s3-orchestrator/issues/1771), v0.169.0)**

Usage is now recorded in hourly UTC buckets, and each backend's usage is read from the start of its own cycle, set by `usage_reset_day` and `usage_reset_timezone`. Limits and every usage figure count the current cycle; the labels that name it follow in v0.170.0. `usage_reset_timezone` must now be a whole number of hours from UTC all year. Buckets older than 100 days are pruned. Migration `00047_usage_buckets` (SQLite `0034_usage_buckets`) rekeys `backend_usage` and `backend_request_usage` by `bucket_start` and keeps each existing monthly row as one bucket at the start of its month.

**Operator action items after upgrade:**

- **Stop old instances promptly during a rolling upgrade.** The usage tables and Redis counter keys change shape, so an old instance cannot flush usage once the migration has run. Usage it has not flushed is lost.
- **A mid-month reset day set right after upgrading counts the whole pre-upgrade month in the first cycle.** Usage recorded before the upgrade is kept per month, not per hour, so it all falls at the start of its month.

### v0.168.x

**Usage cycle settings ([#1770](https://github.com/afreidah/s3-orchestrator/issues/1770), v0.168.0)**

Backends accept `usage_reset_day` (1 to 28, default 1) and `usage_reset_timezone` (IANA zone name, default UTC), the day and zone a provider's monthly usage cycle starts in. They are validated at startup and on reload, but are not yet used: every backend still counts usage over the calendar month in UTC until a following release switches counting over. The time zone database is now built into the binary, so zone names load in the Alpine image. No migration.

### v0.167.x

**Usage limits in the status API, TUI and admin status ([#1756](https://github.com/afreidah/s3-orchestrator/issues/1756), v0.167.0)**

`/admin/api/status` gives each backend a `usage_limits` list: one entry per limit it enforces (`egress`, `ingress`, and `requests` for each request budget), with what the current period has used of it. A backend with no limits lists none. The TUI dashboard draws a bar for each, marked red and full once a limit is used up, and `admin status` prints them as a second table. The new field is additive. New gauges `s3o_usage_egress_limit_bytes{backend}` and `s3o_usage_ingress_limit_bytes{backend}` publish the byte limits, and the Grafana "Request Pool Usage" panel becomes "Usage Limits (% used)", covering egress and ingress as well as each request budget. No migration and no config change.

### v0.166.x

**Every backend request audited ([#1753](https://github.com/afreidah/s3-orchestrator/issues/1753), [#1754](https://github.com/afreidah/s3-orchestrator/issues/1754), v0.166.0)**

Every request sent to a backend now writes a `backend.<Op>` audit entry with the backend, key, bytes moved, workload and any error, whether a client or a worker made it, so scrub, backfill, multipart assembly, rewrites and drain reads can be traced in the audit log. Backend spans carry `s3o.workload` and `s3o.bytes_moved`. Batch cycle summaries and the `replication.complete`, `rebalance.complete` and `over_replication.complete` entries gain a `usage` group with the requests and bytes charged per backend. No migration and no config change.

**Operator action items after upgrade:**

- **Expect more audit volume.** Each backend request adds one audit line, so a client GET now writes three entries (`s3.GetObject`, `storage.GetObject`, `backend.GetObject`), and every worker read and write adds one. Size log retention accordingly, or drop `event=~"backend\..*"` in the log pipeline if per-request backend entries are not wanted.

### v0.165.x

**Scrub egress reserve ([#1749](https://github.com/afreidah/s3-orchestrator/issues/1749), v0.165.0)**

The scrubber read any backend still under its usage limits, so on a fleet where most backends were near their limits, one backend took the whole scrub load until its monthly egress ran out and client reads of it failed. New `integrity.scrubber_egress_reserve` (default 0.8) is the share of each backend's `egress_byte_limit` the scrubber leaves for other reads: it stops once only that share is left, and the copies it holds are deferred until the month resets. Client reads are still admitted against the whole limit. The default `integrity.scrubber_min_age` goes from 24h to 7 days. No migration.

**Operator action items after upgrade:**

- **Expect deferred copies on metered backends late in the month.** `s3o_integrity_deferred_copies` now counts copies held back by the reserve as well as by usage limits. Set `scrubber_egress_reserve: 0` to restore the previous behaviour.
- **A config that set no `scrubber_min_age` now re-verifies a copy weekly instead of daily.** Set `scrubber_min_age: "24h"` to keep the old floor.

### v0.164.x

**Usage split by workload ([#1752](https://github.com/afreidah/s3-orchestrator/issues/1752), v0.164.0)**

Every usage charge now records the workload that made it: `client` for S3 requests, `admin` for admin API and web UI requests, and `scrub`, `backfill`, `replication`, `over_replication`, `rebalance`, `drain`, `rewrite`, `reconcile`, `lifecycle`, `multipart_cleanup`, `pending_reaper`, `cleanup`, `purge` and `probe` for the workers. `backend_usage` and `backend_request_usage` add `workload` to their primary keys, and a backend's totals are the sum of its workloads, so limits behave as before. New gauges `s3o_usage_workload_api_requests{backend,workload}` and `s3o_usage_workload_bytes{backend,workload,direction}` carry the split, and audit log lines gain a `workload` attribute. Redis counter fields move under `w:{workload}:`. One migration (Postgres `00046`, SQLite `0033`).

**Operator action items after upgrade:**

- **This month's usage before the upgrade is recorded as `unknown`.** So is anything an instance on the previous version charges to Redis during a rolling upgrade. Totals and limits are unaffected.
- **With Redis, finish the rollout quickly.** An instance on the previous version does not read the `w:` fields, so while both versions run its limit checks miss what new instances charged, and a flush it runs drops those charges.

### v0.163.x

**Admin CLI escapes backend names ([#1759](https://github.com/afreidah/s3-orchestrator/issues/1759), v0.163.2)**

`admin reconcile -backend`, `drain`, `cordon`, `uncordon` and `remove-backend` put the backend name into the URL unescaped, so a name containing `&`, `+`, `#` or `?` reached the server as a different name. Every admin CLI query and backend path is now escaped. No migration.

**Backends that ignore Range ([#1748](https://github.com/afreidah/s3-orchestrator/issues/1748), v0.163.1)**

A backend that answers a ranged GET with `200` and the whole object made the read fail. The orchestrator now cuts the requested range out of the body. The backend still sends the object from its first byte to the end of the range, and egress is charged on every byte it sent, not the size of the range. `s3o_backend_range_ignored_total{backend}` counts these responses. No migration.

**Operator action items after upgrade:**

- **Check `s3o_backend_range_ignored_total`.** A backend that shows up there spends egress on every ranged read in proportion to how far into the object the range reaches; a tight `egress_byte_limit` on it fills faster than the client traffic suggests.

**Encryption keys are named by fingerprint ([#1704](https://github.com/afreidah/s3-orchestrator/issues/1704), v0.163.0)**

Inline and file master keys were recorded under positional IDs: `config-0` for `master_key`, `file-0` for `master_key_file`, and `config-1`, `config-2`, ... for `previous_keys` in order. The documented rotation moved the old key into `previous_keys`, which renamed it, so every object written before the rotation was unwrapped with the new key and could not be read. Each key is now recorded under its fingerprint (`k-` and 16 hex digits), the same wherever it sits in the config. A row still carrying a positional ID is unwrapped by trying each configured key. `previous_key_files` lists old keys held in files, and `rotate-encryption-key --all-stale` (`all_stale` in the API) re-wraps every DEK not under the current key. No migration.

**Operator action items after upgrade:**

- **Finish the upgrade on every instance before rotating.** An instance on an older release that has `previous_keys` configured cannot resolve a fingerprint ID and fails to read objects a newer instance wrote.
- **Optionally run `rotate-encryption-key --all-stale` once** to move rows from the positional IDs to the fingerprint. Reads work either way; the fingerprint is what lets a later rotation tell which rows still use an old key.
- **If a rotation broke reads on an earlier release**, upgrading restores them with the old key still in `previous_keys`; then run `--all-stale`.
- **A change to `previous_keys` now counts as a restart-only change** on reload, like the other encryption settings.

### v0.162.x

**Webhook retries honor any max_retries ([#1731](https://github.com/afreidah/s3-orchestrator/issues/1731), v0.162.21)**

The notification outbox queries skipped rows at 10 or more attempts, so an endpoint configured with `max_retries` above 10 left its failed events in `notification_outbox` forever, uncounted by `s3o_notification_queue_depth`. The queries no longer filter on attempts; the notifier already drops a row at its endpoint's `max_retries`. One migration (Postgres `00045`, SQLite `0032`) rebuilds `idx_notification_outbox_pending` without the filter.

**Operator action items after upgrade:**

- **Rows stuck before the upgrade are picked up again.** Each is retried once more and then delivered or dropped under its endpoint's current `max_retries`. Expect a burst of deliveries or `s3o_notification_dropped_total` increments on the first ticks.
- **The notification drainer has its own advisory lock, `1014`.** It previously took `1011`, the pending reaper's lock, so the two skipped each other's ticks.
- **`s3o_notification_dropped_total` now also counts rows dropped at `max_retries`**, as the documentation already described.
- **The drainer reports per-tick health** with the other lock-gated workers, under the name `notifier`.

**A replicated PUT claims its copies in one transaction ([#1732](https://github.com/afreidah/s3-orchestrator/issues/1732), v0.162.20)**

A write placing more than one copy claimed each backend in a transaction of its own, one commit per copy before the upload started. The claims now run in one transaction with one commit. A database error while claiming a later copy now fails the write instead of continuing with the copies already claimed, since the transaction rolls every claim back. No migration.

**Parts and aborts wait out a running multipart completion ([#1734](https://github.com/afreidah/s3-orchestrator/issues/1734), v0.162.19)**

A part re-uploaded while `CompleteMultipartUpload` was assembling queued the replaced part for deletion at once, and an abort or the stale-upload sweep deleted every part, so the completion could lose bytes it was still reading and fail partway. A completion now marks its upload when it starts and renews the mark every 15 seconds while it runs. `UploadPart`, `AbortMultipartUpload`, the stale-upload sweep and a second completion are refused with `409 OperationAborted` while the mark is fresh, and a failed completion clears it so the client can retry. A mark not renewed for a minute belongs to a completion that died and no longer blocks the upload. The per-upload advisory lock completions used before is gone. One migration (Postgres `00044`, SQLite `0031`) adds `multipart_uploads.completion_heartbeat_at`.

**Removing a backend clears every table that references it ([#1738](https://github.com/afreidah/s3-orchestrator/issues/1738), v0.162.18)**

`admin remove-backend` failed on a foreign key when the backend had request-pool usage, pending write intents or dead-lettered cleanups, because those rows were left behind when its `backend_quotas` row was deleted. Any backend that ever charged a request pool hit this. The removal now deletes those rows in the same transaction. No migration.

**verify_on_read compares only complete downloads ([#1740](https://github.com/afreidah/s3-orchestrator/issues/1740), v0.162.17)**

With `integrity.verify_on_read` enabled, a GET compared the hash of whatever it had streamed whenever the body was closed, including a download cut short by `backend_timeout` or by a client disconnecting. The prefix never matched, so a healthy copy was dropped and its bytes queued for deletion; with a replication factor of 1 the object was lost. The hash is now compared only after the whole object has been delivered. No migration.

**Operator action items after upgrade:**

- **Check `s3o_integrity_errors_total{operation="read"}` from before the upgrade.** Each increment dropped a copy. Where the replication factor is above 1 the replicator rebuilt it from a sibling; with a factor of 1 the object may be gone. The error log line `integrity check failed on read` names each key.

**Usage counters in one hash with a staged flush ([#1719](https://github.com/afreidah/s3-orchestrator/issues/1719), v0.162.15)**

Each backend's Redis usage counters now live in one hash per month, `{prefix}:usage:{YYYY-MM}:{backend}`, holding the request and byte totals and a `pool:{name}` field per request pool. A flush renames the hash to `{prefix}:usage-staged:{YYYY-MM}:{backend}:{flushID}`, writes it to the database in one transaction that also records the flush id in the new `usage_flushes` table, and deletes the staged key after the commit. A staged key left behind is flushed again and applied once, so a lost reply no longer zeroes or double-counts a counter. The previous month is flushed as well, so charges made just before a rollover are no longer stranded. Local counters, used without Redis and during a Redis outage, are kept per month and flushed by the instance that holds them; nothing is replayed into Redis on recovery. The usage flush runs on every instance without an advisory lock. One migration (Postgres `00043`, SQLite `0030`) adds `usage_flushes`.

**Operator action items after upgrade:**

- **Counts in the old keys are not carried over.** Whatever sits in the old `{prefix}:usage:{YYYY-MM}:{backend}:{field}` keys and `:pools` hash at upgrade time, at most one flush interval per backend, is never flushed; the keys expire on their 35-day TTL. During a rolling upgrade, charges made by instances still on the old version are lost the same way.
- **Advisory lock 1007 is no longer taken.**
- **New `s3o_redis_operations_total` operation labels**: `charge`, `load`, `stage`, `scan_staged`, `read_staged`, `unstage`, replacing `incrby`, `get` (for counters), `getset`, `pipeline_add`, `pipeline_load`, `pipeline_pool_add`, `hget` and `pool_swap`.

**Object cache keyed by storage path ([#1720](https://github.com/afreidah/s3-orchestrator/issues/1720), v0.162.14)**

The object data cache now keys entries by the storage path of the copy they hold rather than by object key, and a GET looks the key up in the database before checking it. Every write stores its bytes under a new path, so an overwrite, delete or copy on any instance makes the old entry unreachable without invalidating anything. A slow read of an old version can no longer leave its bytes cached under the key. A HEAD that falls through to a backend now does one location lookup instead of two. No migration.

**Operator action items after upgrade:**

- **A cache hit costs one location lookup.** It still skips the backend call and egress.
- **The cache is not consulted while the database is unavailable.** Degraded reads go to the backends as uncached reads do.
- **`cache.ttl` no longer bounds staleness.** It bounds how long entries for overwritten objects hold memory; a lower value is no longer needed for read-after-write consistency across instances.
- **Admin `cache-invalidate -key` drops every cached copy of the key.**

**Serialized admission and single-snapshot usage reconcile ([#1718](https://github.com/afreidah/s3-orchestrator/issues/1718), v0.162.13)**

A write's claim on a backend with a byte ceiling now takes a transaction-scoped lock on that backend before its room check, so claims made at once from any instance are judged against each other's bytes. Without it, two claims could each see the room the other was about to take and together overrun the ceiling. A backend with no ceiling takes no lock. Usage reconcile now reads the stripe totals and the ledger sums from one snapshot and adds each backend's difference to its stripes rather than writing over the total, so a write committing while it runs is no longer lost or counted twice. No migration.

**Operator action items after upgrade:**

- **Claims on a backend with a ceiling serialize.** Each holds the backend's lock until its commit, which bounds that backend's claim rate by commit latency and adds a round trip or two to each claim. Backends without a ceiling are unaffected.

**Covering indexes for the capacity sums ([#1717](https://github.com/afreidah/s3-orchestrator/issues/1717), v0.162.12)**

`backend_capacity` sums `size_bytes` per backend over `cleanup_queue`, `cleanup_dlq` and `pending_objects` on every admission check and quota read. The `(backend_name, storage_key)` index on each table now carries `size_bytes` too, so those sums can run from the index instead of reading the table.

Migrations:

- **00042 (SQLite 0029)** rebuilds the three indexes. Postgres builds each new index `CONCURRENTLY` before dropping the old one, so writes are not blocked, and renames it to the old name.

**Cleanup rows settle only under their claim ([#1716](https://github.com/afreidah/s3-orchestrator/issues/1716), v0.162.11)**

Retiring, retrying and dead-lettering a `cleanup_queue` row now match the claim the row was read under, so an instance whose claim aged out and was taken over by another can no longer settle the row a second time, count an attempt against it, or dead-letter it early. The rows a settle retires are retired in one statement, so a request that displaced several copies commits once for all of them rather than once per row. No migration.

**Operator action items after upgrade:**

- **New status `claim_lost` on `s3o_cleanup_queue_processed_total`.** It counts rows another instance took over before this one settled them; the new holder settles them. A sustained rate means settles are taking longer than `cleanup_queue.claim_grace_period`.

**Cleanup queued in the transaction that removes a copy ([#1715](https://github.com/afreidah/s3-orchestrator/issues/1715), v0.162.10)**

Every transaction that stops recording bytes now inserts their `cleanup_queue` rows before it commits, claimed by the instance that ran it. That covers deletes, overwrites, moves, integrity failures, over-replication removal, multipart abort and completion, and discarded intents. After the commit the same instance deletes the bytes and settles each row: retired on success or a 404, retried with backoff on failure, dead-lettered after 10 attempts. Deletes used to run first and queue a row only when they failed, so a database error at that point left bytes on a backend with no row. A process that dies before settling leaves its rows claimed, and the cleanup worker reclaims them after `cleanup_queue.claim_grace_period`. Every write, not only a PUT, now claims its target with a pending intent before its bytes land.

Migrations:

- **00040 (SQLite 0027)** drops `backend_quotas.orphan_bytes` and recreates the `backend_capacity` view, which now sums `size_bytes` over the backend's `cleanup_queue` and `cleanup_dlq` rows.
- **00041 (SQLite 0028)** adds a nullable `storage_key` column to `multipart_parts`.

**Operator action items after upgrade:**

- **Orphan bytes are derived from the queue.** Admission, the quota stats, `s3o_quota_orphan_bytes`, the dashboard and the admin API all report the sum of the backend's queued and dead-lettered rows, so the figure may step at upgrade where the old counter had drifted. Writing off a DLQ row frees its bytes; there is no counter to adjust.
- **`s3o_cleanup_enqueue_failures_total` and the `storage.OrphanEnqueueFailed` audit event are removed.** Drop alerts on them.
- **`s3o_cleanup_queue_enqueued_total` counts every row queued for deletion**, not only failed deletes, so its rate rises to track deletes and overwrites. `s3o_cleanup_queue_processed_total` counts rows settled on the request path as well as by the worker, and `s3o_cleanup_queue_depth` briefly includes rows being settled.
- **Cleanup reasons changed.** `delete_failed` and `batch_delete_failed` are replaced by `object_deleted`. `rebalance_stale_orphan`, `drain_stale_orphan`, `rewrite_stale_orphan` and `replication_stale_orphan` are gone; a refused placement queues under the matching `*_orphan` reason. `orphan_record_failed` is gone: a PUT or CopyObject whose commit fails leaves its intent for the pending reaper. `part_replaced` is new.
- **A rewrite needs room for a full new copy** beside the old one until the old one is deleted. In-place rewrites used to be admitted on their growth only, so a nearly full backend may now skip copies a pass used to convert.
- **Replicas, moves, rewrites and multipart parts claim their target with an intent.** A replica or move is refused by a backend without room for it, and the replicator's claim covers each copy, so concurrent copies cannot overfill a target. Parts are admitted against the upload backend's room, and a part refused for room fails with 507. A cordoned backend still takes rewrites of its own copies and parts of uploads started before the cordon; a draining backend takes neither.
- **Multipart parts get their own paths.** Each part upload writes `__multipart/<upload_id>/<part>!<id>`, and recording it queues the bytes of any part of the same number it replaced (reason `part_replaced`). Parts recorded before the upgrade stay at `__multipart/<upload_id>/<part>` and are read and cleaned up from there.
- **The pending reaper deletes the bytes of an intent a newer committed copy superseded**, which used to be left on the backend. Companion intents (extra PUT copies, replicas, moves, rewrites, parts) are discarded unless a recorded copy sits at their path, so a copy that died mid-transfer is cleaned up rather than kept.
- **DeleteObjects clears in-flight intents** for the keys it removes, as DeleteObject does.

**Rewrite passes go through the placement step ([#1714](https://github.com/afreidah/s3-orchestrator/issues/1714), v0.162.9)**

The compress, decompress, encrypt and decrypt passes no longer overwrite a copy in place. Each rewritten copy is written to a new path on the same backend and recorded only while the copy the pass read is still the one recorded; the old bytes are deleted after. A reader no longer sees bytes in a form the row does not describe, and a client overwrite during a pass is never marked as converted.

**Operator action items after upgrade:**

- **New cleanup-queue reasons** `rewrite_orphan`, `rewrite_stale_orphan` and `rewrite_source_delete` label the bytes a pass leaves behind, and `replication_stale_orphan` labels a replica whose source changed or whose target refused it, which used to share `replication_orphan`.
- **A rewrite needs room for its growth only while it runs.** The old and new copy coexist until the commit, and a backend without room for the difference skips the copy. A cordoned backend still has its copies rewritten; a draining one skips them.
- **Backend-to-backend copies are charged as they move**, read at the bytes the source served and write at the bytes the destination received, and a failed leg now charges its API call.
- **The scrubber reports an encrypted copy as unreadable when no encryptor is configured.** It used to hash the ciphertext and report the copy as corrupt.
- **Completing a multipart upload fails when an encrypted part cannot be decrypted** because no encryptor is configured. It used to assemble the ciphertext as the object.

**Stored form columns ([#1726](https://github.com/afreidah/s3-orchestrator/issues/1726), v0.162.8)**

`object_locations` gains two generated columns. `form` records which layers a copy's bytes carry (compressed, encrypted, hashed, keyed), and `object_size` records the size the client wrote. The rewrite passes, hash backfill, the unreadable purge and the ledger figures now select on them instead of each re-deriving the same answer from the underlying columns.

**Operator action items after upgrade:**

- **Migration 00039 rewrites `object_locations` under an exclusive lock** while Postgres computes the stored generated columns. Reads and writes to the table wait for it. Plan the upgrade for a quiet window on a large ledger. SQLite adds the columns as virtual and does not rewrite the table.
- **An empty encrypted object lists with size 0.** A listing used to report the envelope's size for one, since its plaintext size is stored as NULL.

**Moves and replicas commit against the copy they copied ([#1713](https://github.com/afreidah/s3-orchestrator/issues/1713), v0.162.7)**

A rebalance or drain move, and a new replica, now record their copy only while the source is still the copy that was streamed. A client overwrite that lands mid-copy used to have its new metadata written over the old bytes at the destination.

**Operator action items after upgrade:**

- **A move keeps the object's Last-Modified.** It used to reset it to the time of the move.
- **A move is admitted against its destination at commit**, the same way a PUT or a replica is. A destination that filled up or was cordoned while the bytes were in flight refuses the move; the copied bytes are cleaned up as `rebalance_stale_orphan` or `drain_stale_orphan` and the object is tried again on a later pass.

**Writes need a backend that serves reads ([#1701](https://github.com/afreidah/s3-orchestrator/issues/1701), v0.162.1)**

A backend refusing GetObject no longer takes new objects, replicas, rebalance moves or drain destinations. A copy written there could not be read back, and when it was an object's only copy the replicator had no source to copy it from.

**Operator action items after upgrade:**

- **A backend over a provider's download quota stops receiving writes** until its GET breaker closes. Writes shift to the remaining backends meanwhile.
- **Objects already stranded on such a backend** stay under their replication factor until it serves GETs again; the replicator then copies them out.

**Per-call breaker metrics and events ([#1690](https://github.com/afreidah/s3-orchestrator/issues/1690), v0.162.0)**

A new gauge names the calls each backend refuses, and circuit events name the call that opened or closed.

**Operator action items after upgrade:**

- **New gauge `s3o_backend_call_refused{backend, call}`**, 1 while a call is refused and 0 while it is served. `s3o_circuit_breaker_state` is unchanged: a backend still reads open while any call is refused. The bundled Grafana dashboard adds a Backend Call State timeline (served, degraded or down per backend) and a Refused Calls Now table.
- **`backend.circuit.opened` and `backend.circuit.closed` fire per breaker and carry `call`**: the call name, or `all` when the whole backend is unreachable. A backend refusing two calls now sends two events where it used to send one, and the closed event follows each breaker's own recovery. Webhook rules that count these events per backend need updating.

### v0.161.x

**Refused calls in backend status ([#1691](https://github.com/afreidah/s3-orchestrator/issues/1691), v0.161.0)**

`GET /admin/api/status` names the calls each backend's circuit breakers are refusing, and `admin status` shows them.

**Operator action items after upgrade:**

- **New field `refused_calls`** on each backend in `/admin/api/status`, listing call names such as `GetObject`, empty while every call is served. `healthy` is unchanged and is false exactly when the list is non-empty.
- **`admin status`'s Health column reads `healthy`, `degraded` or `down`** instead of `healthy` or `unhealthy`: degraded while some calls are refused, down while all are. A new Refused column lists the calls. Scripts matching `unhealthy` in the text output need updating, or can read `refused_calls` from `admin -json status`.

### v0.160.x

**Routing by the calls a backend serves ([#1689](https://github.com/afreidah/s3-orchestrator/issues/1689), v0.160.0)**

Each background worker and the write path now ask whether a backend serves the calls they make, rather than whether every call is served. A backend refusing only downloads keeps taking writes, deletes and listings.

**Operator action items after upgrade:**

- **Placement skips a backend only while it refuses uploads.** A backend refusing other calls stays eligible for new objects and replicas.
- **`replication.unhealthy_threshold` counts time refusing reads.** Copies stop counting toward the factor once their backend has refused GET past the threshold, whether it is unreachable or over a download quota, and the replicator makes replacements elsewhere.
- **The pending reaper waits only while HEAD is refused**, and over-replication removes copies on backends refusing reads before copies on backends serving them.

### v0.159.x

**Per-call backend circuit breakers ([#1688](https://github.com/afreidah/s3-orchestrator/issues/1688), v0.159.0)**

A backend had one circuit breaker, so a provider refusing one call - downloads over a monthly quota - took every call out with it. Each backend now has a backend breaker, opened by network failures and 401s, and a breaker per call, opened by that call's 403s, 429s and 5xx. Each recovers through its own check. See [backend_circuit_breaker](configuration.md#backend_circuit_breaker).

**Operator action items after upgrade:**

- **A reserved object `.s3o-probe` can appear at the root of a backend's bucket** once that backend's write or copy breaker has opened: the recovery checks write, list and delete it. The orchestrator never imports it or charges it to quota, and it is safe to delete.
- **Recovery checks are charged as the call they make** (`GetObject`, `PutObject` and so on) rather than always as `HeadBucket`.
- **`s3o_circuit_breaker_state{name="<backend>"}` is open while any call is refused**, not only while the whole backend is down. Breaker log lines name the call (`breaker_name` `<backend>/<call>`).
- **Callers still routed by overall health.** Placement, replication and the dashboard treat a backend with any call refused as unhealthy until a later release lets each ask only for the calls it makes.

### v0.157.x

**Cordon over the admin API and CLI ([#1667](https://github.com/afreidah/s3-orchestrator/issues/1667), v0.157.0)**

`POST /admin/api/backends/{name}/cordon` stops new copies landing on a backend, and `DELETE` on the same path lets them land again; `admin cordon` and `admin uncordon` call them. A cordoned backend keeps serving reads, and deletes and cleanup still reach it.

**Operator action items after upgrade:**

- **`/admin/api/status` replaces `drain_state` with `flags`**, the list of state flags a backend carries (`cordoned`, `draining`, `drained`, `drain-failed`), empty for a backend in normal service. Scripts reading `drain_state` need the new field. `draining` is unchanged.
- **New permission `admin-cordon`** guards cordon and uncordon. Grant it alongside `admin-drain` to operators who should be able to take a backend out of the write path.
- **`admin status`'s Drain column is now State**, showing the same flag names.

### v0.156.x

**Backend state flags ([#1666](https://github.com/afreidah/s3-orchestrator/issues/1666), v0.156.0)**

A backend's state was one value, so a cordon and a drain could not be held at once. It is now a set of flags: cordoned, draining, drained and drain failed. A cordon keeps new copies off a backend while it keeps serving reads, and it is independent of a drain: cancelling a drain leaves a cordon in place. Cordon and uncordon reach the admin API and CLI in a later release.

**Operator action items after upgrade:**

- **One migration applies automatically** (Postgres `00037`, SQLite `0024`). `backend_states.state` is replaced by an integer `flags` column, and `backend_capacity` exposes `flags` in place of `accepting_writes`. Queries or dashboards that read either column directly need updating.
- **`s3o_drain_race_aborted_total` is renamed `s3o_write_target_refused_total`**, since a cordon set mid-write aborts the same way a drain does. The bundled Grafana panel is updated; alerts on the old name need the new one. The cleanup reason `drain_race_aborted` is renamed `write_target_refused`.
- **New gauge `s3o_backend_state{backend, state}`**, 1 for each flag a backend carries.
- **New events `backend.cordoned` and `backend.uncordoned`** for webhook subscribers.

### v0.155.x

**Drain records renamed to backend states ([#1665](https://github.com/afreidah/s3-orchestrator/issues/1665), v0.155.2)**

The table that records a backend's drain is renamed from `backend_drains` to `backend_states`, so states other than a drain can live in it. Columns, values and behavior are unchanged.

**Operator action items after upgrade:**

- **One migration applies automatically** (Postgres `00036`, SQLite `0023`), renaming the table. Queries or dashboards that read `backend_drains` directly need the new name.

### v0.154.x

**Fleet figures on their own cadence ([#1638](https://github.com/afreidah/s3-orchestrator/issues/1638), v0.154.0)**

The fleet-wide gauges were recomputed on every usage-flush tick, and the dashboard and `/admin/api/status` ran the same ledger scans again on every request. A new fleet-snapshot service now computes them once per `telemetry.metrics.fleet_interval`, from one grouped pass over the object ledger, and every instance and endpoint reads that result.

**Operator action items after upgrade:**

- **One migration applies automatically** (Postgres `00035`, SQLite `0022`). It adds indexes the drain, cleanup and reconcile scans use and drops three that nothing reads any more. On Postgres the indexes are built `CONCURRENTLY`, so writes continue while they build; the first start takes longer on a large database.
- **New optional setting `telemetry.metrics.fleet_interval`** (default `60s`, minimum `10s`). Quota, object, multipart, plaintext, unreadable and replication figures on the gauges, the dashboard and `/admin/api/status` can now be up to one interval old.
- **`s3o_replication_pending` is now exact.** It was capped by a 10,000-row scan, so a larger backlog read as a lower number than it was. Expect the gauge to jump on a fleet with a large backlog; nothing changed in the backlog itself.
- **A new advisory lock, `1013`**, appears in `pg_locks` while the fleet snapshot computes.

### v0.151.x

**Unreadable imports are unmanaged ([#1578](https://github.com/afreidah/s3-orchestrator/issues/1578), v0.151.6)**

Reconcile recorded an encrypted object with no surviving key as an ordinary row. A key a client had deleted could come back into listings as an object every read refused, and the replicator copied it to more backends. Such a row is now unmanaged: it counts toward quota, S3 listings leave it out, reads answer `NoSuchKey`, and no worker acts on it. A replica copy that fails now also deletes whatever it left on the target.

**Operator action items after upgrade:**

- **One migration applies automatically** (Postgres `00034`, SQLite `0021`), marking existing rows that are encrypted with no key as unmanaged. Keys that only had such rows disappear from S3 listings.

### v0.150.x

**Each write stores its bytes under a path of its own ([#1554](https://github.com/afreidah/s3-orchestrator/issues/1554), v0.150.0)**

Every write of a key stored its bytes at the key, so two writes to one key on one backend shared a path. Cleaning up one write's copy could delete the bytes of another write that had just committed, leaving a row that described nothing until the scrubber reached it.

A write now stores its bytes at `<object key>!<id>`, and the row records that path in `storage_key`. This covers PUTs, parallel copies, replicas, rebalance and drain moves, multipart completions, and CopyObject. A cleanup deletes exactly the path its row names, so no write can remove another write's bytes.

**Operator action items before and after upgrade:**

- **Multi-instance deployments must stop every instance before starting the new version.** An older instance cannot insert rows once the new schema is applied, and it reads and deletes objects at their keys rather than their paths. Do not run old and new versions side by side. A single instance upgrades normally.
- **Two migrations apply automatically on Postgres** (`00032` and `00033`) and one on SQLite (`0020`). They add `storage_key` to `object_locations`, `pending_objects`, `cleanup_queue` and `cleanup_dlq`, and fill it with each row's object key, which is where existing bytes already are. Nothing on any backend moves. The fill rewrites every row of those tables, so the first start takes longer on a large database.
- **Rollback is not supported once the new version has written objects.** The down migration refuses to run while any row is stored under a per-write path, because dropping the column would lose those paths. Restoring a pre-upgrade database backup loses every object written since the upgrade, and leaves their bytes on the backends as orphans for reconcile.
- **An overwrite on a backend that already holds the object costs one extra DELETE**, because the new copy no longer replaces the old one in place. The old copy is removed right after the commit, or queued in `cleanup_queue` if that delete fails.
- **Raw backend listings show keys with a `!` suffix.** Objects written before the upgrade stay at their keys until they are overwritten. Reconcile and sync compare by path, so they do not import these as new objects.

### v0.149.x

**A drain is a record in the database ([#1571](https://github.com/afreidah/s3-orchestrator/issues/1571), v0.149.14)**

A drain used to live in the memory of the instance that started it. A restart forgot it - a drain in progress stopped and its backend took writes again, and a finished drain's backend came back into placement once quota sync recreated its row - and no other instance ever saw it. Finishing a drain also deleted every row on the backend, including the row of a write that was still uploading when the drain started.

A drain is now a row in `backend_drains`. Admission refuses a backend that has one on every instance, a new drain worker moves the objects off under an advisory lock and resumes after a restart, and the drain finishes only once nothing it moves is left on the backend. A drain that hits an error it cannot retry is recorded as `failed` with the reason, and its backend stays out of placement.

**Operator action items after upgrade:**

- **One migration applies automatically** (Postgres `00031`, SQLite `0019`), adding `backend_drains` and the `backend_capacity` view every admission test now reads. No existing data changes.
- **A drain in progress at upgrade time is lost**, exactly as a restart lost it before. Start it again after the upgrade.
- **A finished drain no longer deletes the backend's records.** Its usage and quota rows, and its cleanup queue, stay until you run `remove-backend`, which now also clears the drain record. Run it once the drain reports `drained`.
- **`drain-cancel` clears a drain in any state**, including `drained` and `failed`, and returns the backend to service.
- **A failed drain keeps its backend out of placement** until you run `drain` again to restart it or `drain-cancel` to clear it. Previously a failed drain reopened the backend immediately.
- **`drain-status` reports a `state` field** (`draining`, `drained`, or `failed`), and `GET /admin/api/status` adds `drain_state` per backend. `draining` in the status response is now true only while a drain is in progress; it used to stay true after one finished.
- **`s3o_drain_active` is set from the drain records** each drain worker tick. It still counts drains in progress, but only the instance running the drain worker reports it.
- **Reconcile skips a backend with a drain record**, and `sync` refuses one, so objects found on it are not imported back while it drains or after it has drained.

### v0.131.x

**A write can place its own copies ([#1406](https://github.com/afreidah/s3-orchestrator/issues/1406), v0.130.0)**

A copy after the first has always been the replicator's: it reads the object back off a backend that holds it and writes it elsewhere, which costs a full GET plus that backend's egress for every copy it makes. The bytes are in hand at PUT time, so a write can place the copy itself for one more upload and no read at all.

Off unless asked for, under `write_path.parallel_copies`. Turned on, a write claims the top N eligible backends with an intent each, uploads to all of them at once from one materialized payload, and answers the client as soon as the first copy commits. The rest finish behind the response and commit themselves. `count` defaults to `replication.factor` and may not exceed it; a factor of 1 leaves the setting inert.

The trade is shape rather than total. Total work drops, but the further copies' bytes are sent at write time instead of spread across replicator cycles, so a deployment whose uplink is the bottleneck can see PUT throughput fall even as its backend bill does. Measure before leaving it on.

**Operator action items after upgrade:**

- **Nothing changes unless you opt in.** A config that does not set `write_path.parallel_copies.enabled: true` writes exactly as before.
- **Turning it on changes what your backends see.** Concurrent PUT traffic at write time rises by roughly the copy count; replicator reads and their egress fall by about as much. Watch `s3o_replication_copies_created_total` drop and per-backend PUT concurrency rise.
- **`max_in_flight` bounds the copies still uploading after their response**, defaulting to `server.max_concurrent_writes`. A write that finds it full places one copy and leaves the rest to the replicator, so a non-zero `s3o_replication_write_fanout_skipped_total` means either the ceiling is low for your write rate or a backend is falling behind - `s3o_detached_uploads_depth` says which.
- **Graceful shutdown may take up to 30 seconds longer**, waiting for copies still uploading after their response. Anything unfinished at that point is left to the pending reaper, exactly as a kill would leave it.
- **Multipart uploads are unaffected** and stay on write-one-then-replicate.
- **One migration applies automatically** (Postgres `00026`, SQLite `0014`), adding `pending_objects.role`. Existing intents read as `primary`, which is what every intent written before this meant.

### v0.129.x

**Quota admission moved into the database ([#1388](https://github.com/afreidah/s3-orchestrator/issues/1388), v0.129.0)**

Whether a write fits is decided by the statement that claims the space. A PUT's pending intent is inserted only if the target backend's live rows still have headroom, and a replica row likewise. A backend that declines is skipped and the next candidate tried; a write no candidate accepts fails with 507. Because the test reads rows rather than a per-process figure, every instance in a fleet is judged against the same totals, and the intents of writes in progress occupy their backend for all of them.

The byte total lives in `backend_quota_stripes`, 16 rows per backend rather than one, so concurrent writes charging a backend take different row locks. It is charged inside the transaction that writes the `object_locations` rows it summarizes, so it cannot drift from them.

Routing keeps a periodically reloaded snapshot and decides only the order candidates are tried. A stale ranking costs an uneven spread that the next reload corrects.

**Operator action items after upgrade:**

- **Two migrations apply automatically** (Postgres `00025`, SQLite `0013`). They create the stripe table, carry each backend's existing total onto stripe zero, and drop `backend_quotas.bytes_used`. Anything reading that column directly - a dashboard query, an operational script - must move to `SUM(bytes_used)` over `backend_quota_stripes`, or to `GET /admin/api/status`, which is unchanged.
- **`write_path.pending_pattern.enabled` has been removed, and a config still setting it is ignored rather than rejected** - the loader does not reject unknown keys. Delete the line so the file does not imply a control that no longer exists. If you had set it to `false`, note that intents and the reaper are now always on: every write claims its bytes with an intent, so a deployment without the pattern would have nothing to judge writes against, and one without the reaper would strand rows holding a backend's headroom against writes that are never coming. The remaining `reaper_tick`, `min_age` and `batch_size` keys are unchanged.
- **`s3o_quota_reconcile_corrections_total` becomes an alert rather than a statistic.** It is expected to stay at zero; any increase means a mutation path is storing bytes without charging them.
- **New metric `s3o_quota_claims_declined_total{backend}`** counts writes a backend refused for want of room. Sustained non-zero on one backend means it needs capacity or a drain.
- **Watch `s3o_pending_intents_depth` after upgrade.** An intent holds its bytes against its backend's headroom for as long as it lives, so a stuck one is space no write can use. Steady state is zero.

### v0.121.x

**Integrity coverage counted copies the scrubber could not reach ([#1367](https://github.com/afreidah/s3-orchestrator/issues/1367), v0.121.0)**

The scrub queue draws only from backends within their usage budget, so a copy on a backend over its limit is never selected and never stamped. The coverage query had no such filter, so it counted those copies anyway. They pinned the minimum the age is measured from, and `s3o_integrity_oldest_unverified_seconds` then climbed by a day every day regardless of how much the sweep verified - on one fleet, 3,542 verifications in 24 hours moved it by nothing at all.

Coverage is now scoped to the same backends the queue draws from, and the copies it excludes are published separately as `s3o_integrity_deferred_copies` rather than dropped. Dropping them would have been the opposite failure: a fleet holding most of its copies on an over-limit backend would have read as fully verified.

The backfill pass was a second source of the same confusion. It reads an object end to end to compute its hash, then wrote only `content_hash` - leaving `last_scrubbed_at` NULL, so a copy it had just verified counted as never verified and sorted to the head of the queue on its original `created_at`. The next sweep re-downloaded and re-hashed the same bytes. Backfill now stamps the copy in the same statement.

**Operator action items after upgrade:**

- **No config change required, and no migration.** The fix is in the query, not the schema.
- **Both coverage figures will drop on the first sweep after upgrade**, by however many copies sit on over-limit backends. That is the correction, not a regression: watch `s3o_integrity_deferred_copies` for where they went. A sustained non-zero value there means coverage describes only part of the fleet, and the scrubber will not close the gap on its own - raise the backend's limit or wait for the usage period to roll over.
- **`s3o_integrity_oldest_unverified_seconds` becomes alertable.** It could not fall before, so any threshold on it fired permanently once crossed. It now falls when the sweep verifies the copy at the head of the queue.
- The admin status endpoint gains `integrity.deferred_copies`, and the dashboard an "Unreachable" row alongside the two existing ones.

### v0.120.x

**Per-operation request budgets ([#235](https://github.com/afreidah/s3-orchestrator/issues/235), v0.120.0)**

`api_request_limit` charged every backend call against one allowance. Providers do not bill that way: GCS meters uploads and listings from a small Class A allowance, reads from a much larger Class B one, and does not bill deletes at all. Collapsing those into one number means either wasting the loose classes or exhausting the strict one and taking the whole backend out of service - reads included, since the read path checks the same counter.

Backends can now declare `request_limits`, a list of named pools each covering a set of operations, plus `unmetered` for the operations the provider gives away. Pools are additive: an operation charges every pool containing it and is admitted only when all of them have headroom. Migration `00024` adds `backend_request_usage(backend_name, period, pool, requests)`; byte counters stay in `backend_usage`.

**Operator action items after upgrade:**

- **No config change required.** `api_request_limit` remains valid and desugars to a single pool named `all` covering every operation, which is exactly what it meant before. Setting both it and `request_limits` on one backend is rejected at startup.
- **Pool counts start at zero for the month in progress.** The existing `api_requests` total cannot be split by pool retroactively - nothing recorded which calls were uploads and which were reads - so seeding a pool from it would charge reads and free deletes against a write budget. A backend that is currently over its limit will accept work again until the new counts accumulate, once, for the remainder of the current period.
- **`s3o_usage_api_requests` still counts every call**, including operations no budget charges. Watch `s3o_usage_pool_requests{backend,pool}` against `s3o_usage_pool_limit{backend,pool}` to see which budget is close to refusing work; the bundled Grafana dashboard adds a "Request Pool Usage" panel for this.
- Operators on GCS, B2 or IBM COS should re-check the provider's current pricing page and split their allowances accordingly. The free-tier guide has a worked GCS example.

### v0.118.x

**Prefix listings are served index-only ([#1341](https://github.com/afreidah/s3-orchestrator/issues/1341), v0.118.0)**

`ListObjectsByPrefix` dedups replicas with `DISTINCT ON`, so it walks every copy row per key and emits one. The index backing it held only the key, which cost a heap fetch per row walked plus a sort per key group to pick the winner. Migration `00023` replaces it with `idx_object_locations_key_collate_c_covering` on `(object_key COLLATE "C", created_at)` including `backend_name`, `size_bytes` and `etag`, which removes both. On 360 K rows a 1000-key page reads 51 buffers instead of 3017.

`created_at` is a key column rather than `INCLUDE` payload deliberately: `INCLUDE` columns are unordered and satisfy the projection but not the `ORDER BY`, so keeping it there would have left the per-group sort in place.

**Operator action items after upgrade:**

- No config change required. The index is built with `CREATE INDEX CONCURRENTLY` and the old one dropped concurrently, so the migration does not lock the table for writes.
- **The new index is wider** - roughly 45 MB against 10 MB at 360 K rows - and every write to `object_locations` pays that. It replaces the previous index rather than joining it, so the number of indexes on the table is unchanged.
- Index-only scans depend on the visibility map, and `object_locations` is a write-heavy table. If listings are slower than expected, check `pg_stat_user_tables.n_dead_tup` and consider a more aggressive `autovacuum_vacuum_scale_factor` for the table before assuming the index is not being used.

### v0.117.x

**`Last-Modified` is now the object's write time, not the serving copy's ([#1356](https://github.com/afreidah/s3-orchestrator/issues/1356), v0.117.0)**

An object's `Last-Modified` used to depend on which copy answered the request. A GET reported the serving backend's own modification time, so failing over to a replica changed it; a listing reported `MIN(created_at)` across copies, which was a third value again. Nothing about the object had changed in either case. Conditional requests are built on this header, so `If-Modified-Since` and `If-Range` were comparing against a value that moved on its own.

Three things changed. Replication now carries the source row's `created_at` to the new copy instead of stamping the moment the copy was made. Reconcile and `sync` record the modification time the backend reported for a discovered object, falling back to the moment of discovery when the backend reports none. Reads now prefer the stored timestamp over the backend's, which is the same precedence [#1340](https://github.com/afreidah/s3-orchestrator/issues/1340) established for ETag.

This also removes the failure mode that the fallback was originally added for ([#1182](https://github.com/afreidah/s3-orchestrator/issues/1182)): a backend that omits a modification time on GET can no longer produce an empty `Last-Modified`, because the stored value is always present and is now consulted first.

Fixing the write paths alone would not have repaired anything already stored, because a read answers from whichever copy served it: an object replicated under an older version would keep reporting a different time per copy, just sourced from the ledger instead of the backend. Migration `00022` therefore aligns existing rows, setting every copy of a key to `MIN(created_at)` across its copies. That is the correct target rather than an arbitrary pick - the copy the client's own write created is the one stamped at the write, and every later value belongs to a replica.

**Operator action items after upgrade:**

- No config change required. The backfill runs automatically as part of the usual startup migration and needs no operator step.
- **The backfill only moves timestamps backwards.** Lifecycle expiry reads the same column, so an object whose replicas were carrying a later stamp now ages from its real write time. That is the intended behaviour, but it can put an object closer to expiry than its pre-migration value suggested. If you run lifecycle rules with short windows, review `expiration_days` against the objects in your fleet before upgrading.
- The migration is not reversible. The per-copy stamps it replaces are not recoverable, and its `Down` is a no-op.
- Objects discovered by reconcile before this version were stamped at discovery time rather than their backend modification time. The backfill aligns their copies with each other but cannot recover the original write time; re-running reconcile will not correct them either, since the rows already exist and import leaves existing rows alone.
- `created_at` is now the object's write time on every copy, so it is no longer a per-copy age. The scrub queue was already using `last_scrubbed_at` for that and is unaffected.

### v0.101.x

**`integrity.verify_on_replicate` now does something ([#1292](https://github.com/afreidah/s3-orchestrator/issues/1292), v0.101.0)**

The field has been parsed and documented since v0.41.x, but no code read it, so replicas were never hash-checked whatever it was set to. It is now wired into the replicator: when enabled, each new copy is read back from its target, decoded to plaintext, and compared against the source's `content_hash` before the ledger row that makes it count toward the replication factor is written. A copy whose hash disagrees is deleted and another target is tried.

**Default changed from `true` to `false`.** The documented default was never in force, so no deployment's behaviour changes on upgrade. It is off because it is the one integrity check that is not close to free: reading each new copy back means a replica costs its size in egress twice. Every other check in this section is opt-in for the same reason, and hashing on write stays on because it rides a buffering pass the write path already performs.

**Operator action items after upgrade:**

- No config change required. A config that already sets `verify_on_replicate: true` starts verifying replicas on upgrade - expect replication egress on the receiving backends to roughly double. Remove the field or set it to `false` to keep the previous behaviour.
- If you enable it, run `admin backfill-checksums` first. A source with no `content_hash` has nothing to compare against, and its replicas are recorded unverified.
- `s3o_integrity_checks_total{operation="replicate"}` and `s3o_integrity_errors_total{operation="replicate"}` report the new check. A non-zero error rate does not say which end is damaged: the copy is byte-identical to its source, so a source that has already rotted makes every target disagree. Both backend names are logged; `admin scrub -key <key>` settles it.

### v0.76.x

**Reconcile imports objects at their literal key ([#1161](https://github.com/afreidah/s3-orchestrator/pull/1161), v0.76.0)**

Reconcile previously rewrote every backend key that matched no configured virtual bucket prefix, prepending the pass's bucket prefix before comparing it against the ledger. Backends list in byte order, so rewriting only some keys made the stream non-monotonic and broke the sorted-merge: on each pass the merge deleted a block of `object_locations` rows and then re-imported them, reporting a large import and removal count every 24 hours against a backend that had not changed. Because `ImportObject` writes no `content_hash`, the integrity backfill also never stayed done.

Objects are now imported at their literal backend key. Keys outside every configured virtual bucket prefix are still imported - they are real bytes against the backend's quota, and omitting them makes space accounting wrong - but their `object_locations` row is marked unmanaged via the new `managed` column (migration `00014_object_managed_flag`, default true). Quota sums every row; replication, rebalance, integrity and drain consider only managed ones.

The reconcile stream now also rejects a non-ascending backend listing or ledger cursor outright rather than silently mis-merging.

**Operator action items after upgrade:**

- Expect one larger-than-usual reconcile pass on backends that hold objects outside the configured virtual bucket prefixes: those objects are imported once, and `backend_quotas.bytes_used` rises to include them. That new total is the correct one - the earlier figure undercounted real consumption.
- Repeating import/remove counts on an otherwise idle backend should stop. A backend still reporting them after this upgrade is a genuine drift signal.
- No config change.

### v0.64.x

**Terminal object browser (`tui`) + object-locations response reshape ([#1085](https://github.com/afreidah/s3-orchestrator/pull/1085), v0.64.0)**

A new read-only `s3-orchestrator tui` subcommand launches a full-screen terminal object browser with an inspector pane that shows every backend copy of an object. See [CLI subcommands](cli.md#tui).

As part of the same change, the `GET /admin/api/object-locations` response was retyped. Each `locations[]` entry now uses snake_case fields (`backend`, `size_bytes`, `created_at`, `encrypted`, `key_id`, `plaintext_size`, `content_hash`) instead of the previous PascalCase shape (`BackendName`, `SizeBytes`, `CreatedAt`), and the per-copy `ObjectKey` field was dropped - the key is already the top-level `key`.

**Security fix:** the response previously included each copy's wrapped envelope encryption key, serialized on every object-locations request and printed by `admin object-locations`. That field has been removed - the endpoint now exposes encryption metadata only (`encrypted`, `key_id`).

**Operator action items after upgrade:**

- Any tooling that parses `admin object-locations` output (or the raw endpoint) must read the new snake_case field names; `BackendName`/`SizeBytes`/`CreatedAt` and the per-copy `ObjectKey` are gone.
- If object-locations responses were exposed to untrusted parties on a prior version, treat the affected copies' wrapped data-encryption keys as disclosed. They are only usable by someone who also holds the master key, but re-wrapping them via `admin rotate-encryption-key` restores confidentiality where that assumption may not hold.
- No config change.

### v0.57.x

**Cleanup DELETE 404 treated as idempotent success ([#877](https://github.com/afreidah/s3-orchestrator/pull/877), v0.57.1)**

A backend cleanup `DeleteObject` that returns HTTP 404 / `NoSuchKey` is now treated as idempotent success: the `cleanup_queue` row drops immediately instead of retrying nine more times and graduating to `cleanup_dlq`. The motivating incident: 63 phantom rows accumulated in `cleanup_dlq` against one MinIO backend over two days - all `StatusCode: 404`, none of them real un-cleanable orphans (the upstream PUTs had silently failed during a network outage, so the cleanup correctly identified objects to remove and got confused when the backend already agreed they didn't exist). The DLQ noise masked real un-cleanable orphans.

The same 404 -> drop logic was also added to `DeleteOrEnqueue` in the write coordinator, so a 404 never seeds the cleanup queue in the first place.

New surfaces:

- `s3o_cleanup_queue_processed_total{status="success_absent"}` - counter label for idempotent drops. Add this to dashboards alongside `success` / `retry` / `exhausted`.
- `cleanup_queue.already_absent` audit event - emitted when the 404 path fires.

`backend.IsNotFound` was promoted from a private worker helper to an exported function in `internal/backend/`. Existing call sites in `worker/replicator.go`, `worker/pending.go`, and `backend/circuitbreaker.go` were consolidated onto it.

**Operator action items after upgrade:**

- Update any dashboard panels that filter on `s3o_cleanup_queue_processed_total{status=~"success|retry|exhausted"}` to include `success_absent`.
- No config change.

**Close drain-race + fix `s3o_drain_active` semantics + bound purge loop ([#876](https://github.com/afreidah/s3-orchestrator/pull/876), v0.57.0)**

Three related fixes around backend drain:

1. **Drain race closed.** A drain that began while a backend `PutObject` was in flight could land bytes on the now-draining backend. The write path now re-checks `IsDraining(backend)` after the backend PUT succeeds, before the metadata commit. On a positive re-check the bytes are cleaned up via `RecoverFromRecordFailure` and the attempt fails over to the next eligible backend.
2. **`s3o_drain_active` is now Inc/Dec instead of Set(1)/Set(0).** Concurrent drains across multiple backends now compose correctly - the gauge reports the count of in-flight drains, not just "is any drain running?".
3. **`PurgeBackendObjects` bails on zero DB progress.** A pathological list-and-fail loop (e.g., the page-list works but every per-row `DeleteObjectLocation` fails) could spin indefinitely. The worker now exits the page when it finishes a list with zero rows actually deleted, preventing the infinite-list-and-fail spin.

New surfaces:

- `s3o_drain_race_aborted_total` (counter) - increments each time the post-PUT re-check fires.

**Operator action items after upgrade:**

- Dashboards / alerts that read `s3o_drain_active == 1` should switch to `s3o_drain_active > 0` to keep working when multiple drains overlap.
- Add an alert on any non-zero rate of `s3o_drain_race_aborted_total`. A persistent rate suggests a longer-than-expected gap between `EligibleForWrite` and the backend PUT (e.g., very large objects against a fast-draining backend).

### v0.55.x - v0.56.x

**UsageTracker swapped to atomic.Pointer snapshots ([#874](https://github.com/afreidah/s3-orchestrator/pull/874), v0.56.0)**

The internal `UsageTracker` (the per-backend rolling-window counter feeding `BackendsWithinLimits` and the eligibility filter) replaced its `sync.RWMutex` pair with `atomic.Pointer[T]` snapshots and copy-on-write writes. The hot read path no longer touches a mutex.

No behavior change. Measured improvement on parallel `WithinLimits` benchmarks: 65.93 ns/op -> 29.80 ns/op (~2.2x under contention). The change only matters at high request rates where `BackendsWithinLimits` is dispatched per request; below ~500 RPS it is in the noise.

**Operator action items:** none.

### v0.53.x - v0.54.x

**Optimize PutObject buffering + integrity pipeline ([#869](https://github.com/afreidah/s3-orchestrator/pull/869), v0.54.0)**

The `PutObject` body materialization layer (the buffer that lets the write path retry against a different backend on PUT failure) now spills to a tempfile above a configurable in-memory ceiling instead of always materializing to a `bytes.Buffer`. Combined with a heap-profile-friendly pipeline restructuring, container memory under sustained PUT load is significantly lower for workloads dominated by medium / large objects.

**Operator action items after upgrade:**

- Container memory limits sized off pre-v0.54 baselines can be tightened; equivalently, the previous limits absorb more concurrent in-flight PUTs.
- Tempfiles are written under the orchestrator's `TMPDIR` (defaults to `/tmp`). Operators running with a tmpfs `/tmp` should size it to accommodate `max_concurrent_writes x p99_object_size`, or set `TMPDIR` to a disk-backed location.

**Same-backend server-side copy fast path ([#868](https://github.com/afreidah/s3-orchestrator/pull/868), v0.53.0)**

`CopyObject` requests whose source and destination resolve to the same backend now dispatch through the backend's native `CopyObject` API (S3 `UploadPartCopy` / equivalent) instead of materializing through the orchestrator. This avoids one full GET + one full PUT per copy when the routing target matches the source backend.

New surfaces:

- Span attribute `s3o.native_copy=true` on the `CopyObject` span when the fast path is taken. Useful for trace filtering and for confirming the fast path actually fires in production.
- Per-backend accounting: the fast path records 1 API call against the backend and no egress/ingress (the bytes never traverse the orchestrator). Dashboards that derived "bytes copied" from `egress + ingress` will see a discontinuity if their workload is copy-heavy on the same backend.

**Operator action items after upgrade:**

- If you compute "data transferred" from `s3o_usage_egress_bytes` + `s3o_usage_ingress_bytes`, native-copy traffic is now invisible to that metric (which is correct - no bytes left the backend). Add a panel querying for spans with `s3o.native_copy=true` if you need a copy-volume signal.

### v0.51.x - v0.52.x

**Per-operation completion observability centralized ([#866](https://github.com/afreidah/s3-orchestrator/pull/866), v0.52.0)**

The audit / metric / span completion logic for `PutObject`, `GetObject`, `DeleteObject`, `HeadObject`, and the multipart operations was consolidated into a single `observe.Complete*` helper per operation. The behavior is unchanged for the existing audit events, but `storage.UploadPart` is now emitted on every successful part upload (previously only `CompleteMultipartUpload` emitted an event). This makes per-part backend distribution visible in audit logs.

**Operator action items after upgrade:**

- Audit log sinks that filter on `event=storage.UploadPart` will start seeing one entry per part. For a multipart of N parts, expect roughly N new entries per upload.

**Cancel losing degraded-read probes ([#867](https://github.com/afreidah/s3-orchestrator/pull/867), v0.52.1)**

When the read path is in degraded mode (one source unhealthy) it fires probe reads against multiple backends and serves the first one back. The losing probes were previously left to run to completion, wasting backend API calls and egress against quotas. They are now cancelled the moment a winner is declared. The visible effect is a drop in `s3o_usage_api_requests{backend=...}` during degraded operation, with no change to correctness or latency.

**Operator action items:** none.

### v0.49.x - v0.50.x

**Consumer-declared interfaces for proxy subpackages ([#847](https://github.com/afreidah/s3-orchestrator/pull/847), v0.49.0)**

The proxy package was split into subpackages (`object`, `multipart`, `readpath`, `writepath`, `accounting`, etc.), each declaring its own narrow consumer interface against `*infra.BackendRuntime` and the metadata store rather than importing the root `proxy` package. Internally-significant refactor.

Operator-visible: structured-log entries that used `component=backend_manager` now use `component=object`, `component=multipart`, or `component=writepath` depending on the subsystem doing the logging.

**Operator action items after upgrade:**

- Log-search saved queries that filter on `component=backend_manager` should add the new component names (`object`, `multipart`, `writepath`, `readpath`).
- Grafana log panels keyed on `component` will gain new series; old series will go quiet but not break.

### v0.48.x

Internal refactor only (proxy package decomposed into focused subpackages, [#845](https://github.com/afreidah/s3-orchestrator/pull/845)). No operator-visible behavior change. No action required.

### v0.47.x

**Surface orphan-enqueue failures during DB outages ([#824](https://github.com/afreidah/s3-orchestrator/pull/824), v0.47.5)**

When the write path enqueues a cleanup row after a partial write failure and the enqueue itself fails (e.g., the DB is unreachable), the orphan bytes were previously silent - the backend held data the orchestrator could not see. The failure path now emits a metric and an audit event so operators can pivot to the exact backend / key / size and reconcile manually once DB connectivity returns.

New surfaces:

- `s3o_cleanup_enqueue_failures_total{backend, reason, stage}` counter. `stage="enqueue"` means the cleanup_queue row itself did not persist (worst case - the cleanup worker will never see this orphan). `stage="orphan_bytes"` means the row persisted but the `orphan_bytes` counter did not increment (quota accounting drifts but cleanup still runs).
- `storage.OrphanEnqueueFailed` audit event carrying backend, key, size, stage, error.

**Operator action items after upgrade:**

- Alert on any non-zero rate of `s3o_cleanup_enqueue_failures_total{stage="enqueue"}` and run `POST /admin/api/reconcile` once DB connectivity returns to recover untracked orphans. See the admin guide cleanup runbook for the full procedure.

**Background worker health surfaced through admin API and Prometheus (v0.47.0)**

Every locked-ticker background service (replicator, cleanup queue,
rebalancer, lifecycle, pending reaper, over-replication cleaner,
scrubber, reconciler, multipart cleanup) now records per-tick
success/failure state. Operators can identify stalled or repeatedly
failing workers without scraping logs.

New surfaces:

- `GET /admin/api/workers` returns a JSON snapshot of every registered
  service's last success, last failure, last error, and consecutive
  failure count. Returns 503 in proxy-only deployments.
- Prometheus metrics: `s3o_worker_ticks_total{service,result}`,
  `s3o_worker_last_success_timestamp_seconds{service}`,
  `s3o_worker_consecutive_failures{service}`. The first labels every
  tick outcome (`success` / `error` / `skipped`); the second feeds
  staleness alerts; the third surfaces "running but failing".

**Operator action items after upgrade:**

- No configuration change. The endpoint and metrics are emitted
  automatically by every locked-ticker service.
- Consider adding Prometheus alerts on
  `time() - s3o_worker_last_success_timestamp_seconds{service="..."}`
  per critical worker. The existing supervisor still restarts crashed
  services; these alerts catch the harder case of "running but every
  tick fails".

### v0.46.x

**Postgres encrypt/decrypt admin keeps bytes_used consistent (v0.46.9)**

The Postgres `MarkObjectEncrypted` and `MarkObjectDecrypted` paths
updated `object_locations.size_bytes` but skipped the matching
`backend_quotas.bytes_used` adjustment. The bulk `encrypt-existing` and
`decrypt-existing` admin endpoints rewrite every object at a different
on-disk size (encryption adds per-chunk overhead, decryption removes
it), so after a bulk run on a Postgres deployment `bytes_used` drifted
permanently from `SUM(object_locations.size_bytes)`. The drift was
silent: write-routing trusted an under-counted `bytes_used` and the
backend silently overcommitted. The SQLite engine was correct.

The fix wraps both methods in a transaction that updates
`object_locations` and applies the size delta to
`backend_quotas.bytes_used` via a new `AdjustBackendBytesUsed` SQL.
`MarkObjectDecrypted` reads the current row inside the same
transaction so the delta is computed against the ciphertext size
about to be overwritten.

**Operator action items after upgrade:**

- If a Postgres deployment previously ran `encrypt-existing` or
  `decrypt-existing` and `backend_quotas.bytes_used` no longer matches
  `SUM(object_locations.size_bytes)`, run a one-time reconciliation:

  ```sql
  UPDATE backend_quotas bq
  SET bytes_used = COALESCE((
      SELECT SUM(size_bytes) FROM object_locations
      WHERE backend_name = bq.backend_name
  ), 0),
  updated_at = NOW();
  ```

  Run during a maintenance window: write-routing reads `bytes_used`
  and a stale value can briefly under-report or over-report capacity
  while this UPDATE is in flight.

- After the upgrade, future `encrypt-existing` / `decrypt-existing`
  runs do not need any manual reconciliation.

**Redis counter circuit breaker recovers cleanly without process restart (v0.46.8)**

The Redis counter recovery probe (`tryRecover`) used `cb.PostCheck(nil)`
to close the circuit breaker after a successful liveness probe. That
helper only handles the `HalfOpen -> Closed` transition; from `Open` it
just zeroed the failure counter and left the state at `Open`. The
breaker was therefore stuck `Open` after the first recovery, with two
consequences: `cb.IsHealthy()` returned false until process restart,
and the very next transient Redis error tripped the system back to
local-counter fallback (the breaker's "tolerate N failures" semantic
was silently disabled).

The fix adds an explicit `(cb *CircuitBreaker) Recover()` method that
clears probe state, zeroes the failure counter, and transitions the
breaker straight to `Closed`. `tryRecover` calls it instead of
`PostCheck(nil)`. After a Redis outage the breaker now recovers
cleanly: `IsHealthy()` returns true, the failure counter starts fresh,
and a subsequent transient error is tolerated up to the configured
`failure_threshold` before the breaker re-opens.

**Operator action items after upgrade:**

- No configuration change. The fix is purely a state-machine
  correctness improvement on the existing recovery probe.
- If a deployment was carrying a permanently-stuck breaker after a
  prior Redis blip, the upgrade clears the condition on first
  successful health probe (no manual restart needed).

**SigV4 verifier honours wire-form path encoding (v0.46.7)**

The SigV4 canonical-request builder previously fed `r.URL.Path` (Go's
*decoded* URL path) into the path canonicaliser, then re-percent-encoded
each segment. AWS SDKs sign against the wire form (`EscapedPath()` /
`RawPath`). For any key whose URL-encoded shape was not byte-identical
to the decoded form  -  most importantly keys containing `%2F`  -  the
verifier's canonical request diverged from the client's, the signature
mismatched, and the request was rejected with 403 even when signed
correctly.

The fix switches both the header-based and presigned canonical-request
paths to use the wire form (`RawPath` when set, `Path` as fallback) and
rewrites the path encoder as a passthrough that preserves `%XX`
sequences verbatim and only encodes raw bytes the wire form did not
already encode.

**Operator action items after upgrade:**

- Clients that previously hit 403 SignatureDoesNotMatch on keys
  containing `%2F`, raw `%`, `+`, or other characters that Go's URL
  parser normalises will start succeeding. Watch for a one-time uptick
  in successful PUT/GET/DELETE on keys that the orchestrator was
  previously rejecting.
- No configuration change. The fix is purely a verifier correctness
  improvement.

**Multipart upload bucket isolation (v0.46.6)**

`UploadPart`, `CompleteMultipartUpload`, `AbortMultipartUpload`, and
`ListParts` previously accepted a bare `uploadId` from the query string
without checking that the upload belonged to the bucket on the request
URL. An authenticated caller for any bucket could manipulate in-flight
multipart uploads owned by another bucket: write parts into them, abort
them, or complete them under their own bucket's URL - silent cross-tenant
data corruption with no detection signal.

The fix adds bucket and key parameters to the manager-layer methods that
take `uploadID`. Each call fetches the upload's stored `ObjectKey` and
rejects with `404 NoSuchUpload` when the URL's bucket/key pair does not
match. Internal background paths (stale-upload cleanup, drain abort)
operate on resolved upload rows directly and do not need this guard.

**Operator action items after upgrade:**

- No configuration change. The fix is purely additive validation; clients
  that were already using their own buckets see no behaviour change.
- Audit logs continue to emit the same `storage.UploadPart`,
  `storage.CompleteMultipartUpload`, and `storage.AbortMultipartUpload`
  events. A new 404 NoSuchUpload response from any of these endpoints in
  production traffic that was previously succeeding indicates a client
  was relying on the broken cross-bucket behaviour and should be
  investigated.

**Cleanup queue per-row claim pattern eliminates double-processing (v0.46.5)**

`cleanup_queue` rows could be picked up by two worker goroutines (across
instances or across reconnects within an instance) because the original
`SELECT ... LIMIT N` had no row-level reservation. A connection death that
released the cleanup queue advisory lock mid-tick let a second instance
refetch rows the first instance was still processing; the duplicate run
double-decremented `orphan_bytes`, double-billed the backend `DELETE`,
and made backend routing trust an under-counted orphan total.

The fix adds two columns to `cleanup_queue` (`claimed_at TIMESTAMPTZ`,
`claimed_by TEXT`) and replaces the worker's `GetPendingCleanups` call
with `ClaimPendingCleanups`, which uses `UPDATE ... WHERE id IN (SELECT
... FOR UPDATE SKIP LOCKED)` so two concurrent claim transactions return
disjoint row sets. `CompleteCleanupItem` is now a single CTE that deletes
the row and decrements `orphan_bytes` atomically, so a worker crash
between the two operations cannot leave the counter inconsistent. A claim
older than the configured grace period is reclaimable so a worker that
died mid-process does not leave the row stuck.

**Database migration:** `00011_cleanup_queue_claim` runs automatically on
startup. The migration uses `+goose NO TRANSACTION` plus
`CREATE INDEX CONCURRENTLY` so applying it against a populated table does
not require a write outage. `ExpectedSchemaVersion` is bumped 10 -> 11.

**New configuration field:**

```yaml
cleanup_queue:
  claim_grace_period: 5m   # reclaim stale per-row claims older than this
```

The default is 5 minutes; existing configs continue to work without the
field. Hot-reloadable.

**Operator action items after upgrade:**

- Add an alert on `rate(s3o_cleanup_queue_stale_claims_recovered_total[5m]) > 0`
  -- a non-zero rate means a worker died mid-process or the grace period
  is shorter than realistic worst-case row processing time.
- Watch `cleanup_queue.claim_recovered` audit events for the same signal
  with per-row context (cleanup_id, backend, key, reclaimed_by).

**Encryption stream readers no longer silently truncate on transport errors (v0.46.4)**

Both `encryptReader.Read` and `decryptReader.Read` previously translated any
non-nil error from `io.ReadFull` into a clean `io.EOF` when the source
returned zero bytes. The branch fired indistinguishably for real
end-of-stream and for transient transport failures (network reset, context
cancellation, backend timeout). Consumers -- the replicator, the scrubber,
and the GET proxy path -- saw a clean truncated stream and treated it as
the whole object.

The readers now distinguish `errors.Is(err, io.EOF)` from arbitrary errors
and propagate non-EOF failures wrapped with operation context. Streaming
errors that surface mid-Read also increment
`s3o_encryption_errors_total{op,error_type="stream_failed"}` so operators
have an alertable signal.

**Operator action items after upgrade:**

- Add an alert on `rate(s3o_encryption_errors_total{error_type="stream_failed"}[5m])`
  once the new label starts emitting.
- Run a scrub pass on encrypted objects to surface any pre-existing
  truncated replicas; the read-time integrity check (`verify_on_read`)
  will flag them.

**Streaming SigV4 chunk validation (v0.46.3)**

The SigV4 verifier previously accepted the streaming-payload sentinels
(`STREAMING-AWS4-HMAC-SHA256-PAYLOAD`, `STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER`,
`STREAMING-UNSIGNED-PAYLOAD-TRAILER`) as the canonical-request payload
hash without validating the per-chunk signatures or stripping the
`aws-chunked` framing. A request whose seed signature was valid could
ship arbitrary body bytes; the framing landed in the stored object. The
orchestrator now wraps the request body in a chunk-validating reader
that verifies each chunk-signature in the chain (or the trailer
signature for the unsigned-trailer variant), enforces
`x-amz-decoded-content-length`, and rejects malformed framing before
any byte reaches storage.

**Behavioural changes:**

- Streaming-payload PUTs now have their bodies validated on the wire.
  Conforming clients (`aws-cli`, `aws-sdk-go-v2`, `boto3`, `minio-go`,
  etc.) work without any client-side change.
- A request signed with a streaming sentinel but carrying mismatched or
  bogus chunk signatures is rejected with `403 SignatureDoesNotMatch`.
- A request whose body is shorter or longer than
  `x-amz-decoded-content-length` is rejected with `400 IncompleteBody`.
- Malformed chunk framing (bare LF, missing CRLF, malformed hex size,
  missing `chunk-signature=` extension on a signed variant, missing
  `x-amz-trailer-signature` on a trailer variant) returns
  `400 InvalidRequest`.

**New metrics:**

- `s3o_auth_streaming_requests_total{variant}` -- count of streaming
  requests received, labelled `signed`, `signed_trailer`, or
  `unsigned_trailer`.
- `s3o_auth_streaming_rejections_total{reason}` -- count of streaming
  requests rejected mid-stream, labelled by reason
  (`chunk_signature_mismatch`, `trailer_signature_mismatch`,
  `chunk_malformed`, `chunk_too_large`, `decoded_length_mismatch`,
  `trailer_malformed`).

**Operator action items after upgrade:**

- Run the new diagnostic test against your cluster to detect any
  pre-existing on-disk corruption from clients that streamed before
  this release. The test is gated by `//go:build diag` and reads from
  the orchestrator's S3 API:

  ```bash
  DIAG_S3_ENDPOINT=https://s3.example.com \
  DIAG_S3_ACCESS_KEY=... DIAG_S3_SECRET_KEY=... \
  go test -tags=diag -run TestScanChunkedFraming -v -timeout=30m \
      ./internal/integration/chunkframing/...
  ```

  The test prints one `t.Errorf` line per object whose stored body
  begins with `aws-chunked` framing and exits non-zero if any are
  found.

- Set up an alert on any non-zero rate of
  `s3o_auth_streaming_rejections_total` -- every increment is either a
  legitimate client misconfiguration or a tampered request.

### v0.44.x

**Cleanup queue dead-letter for unrecoverable orphans**

Cleanup queue rows that exhausted their retry budget previously stayed pinned in `cleanup_queue` with `attempts >= 10`, invisible to the worker (filtered out by the partial index) and surfaced only by a single counter increment. They are now graduated to a new `cleanup_dlq` table by `core.MoveCleanupToDLQ` so an operator can find them, retry them manually, or write each one off deliberately.

**Database migration:**

- `00009_cleanup_dlq.sql` - adds the `cleanup_dlq` table (auto-applied on startup). The columns mirror `cleanup_queue` plus `original_id`, `first_enqueued_at`, and `moved_at` so each DLQ row carries enough context to investigate the orphan.

**Behavioral changes:**

- **Exhaustion path** - the cleanup worker now calls `MoveCleanupToDLQ(id, last_error)` instead of `RetryCleanupItem(id, 0, ...)` when `attempts` reaches 10. The move is a single transaction (read queue row -> insert DLQ row -> delete queue row) so the row is never duplicated or lost.
- **Quota accounting unchanged** - `orphan_bytes` is intentionally NOT decremented when a row is moved to the DLQ. The backend object is still on disk; the bytes really are still occupying the backend's quota. Reclaim happens only when an operator confirms the object is gone (e.g. via the reconciler) and writes off the row deliberately.

**New metrics:**

- `s3o_cleanup_dlq_depth` (gauge) - current count of unrecoverable orphans waiting in the DLQ.
- `s3o_cleanup_dlq_enqueued_total{backend}` (counter) - rate of graduations per backend; one backend dominating means that backend's delete path is broken.

**New audit event:**

- `cleanup_queue.exhausted_to_dlq` - emitted with the row's key, backend, attempts, size_bytes, and final last_error each time a queue row is graduated.

**Operator action items after upgrade:**

- Set up an alert on `s3o_cleanup_dlq_depth > 0` so unrecoverable orphans surface promptly.
- Use the SQL recipes in [cleanup-and-lifecycle.md#cleanup-queue](../cleanup-and-lifecycle/#cleanup-queue) and [disaster-recovery.md#cleanup-queue-recovery](../disaster-recovery/#cleanup-queue-recovery) to inspect and resolve DLQ entries.

### v0.41.x

**New feature: Integrity verification**

SHA-256 content hashing for object integrity verification. When enabled, objects are checksummed on write and optionally verified on read and by a background scrubber.

**Database migration:**

- Migration `00005_add_content_hash` adds a nullable `content_hash TEXT` column to `object_locations`. Applied automatically on startup.

**New config section:**

```yaml
integrity:
  enabled: false                     # Enable integrity verification
  verify_on_read: false              # Hash-check GET responses as they stream
  scrubber_interval: "6h"            # Background verification interval (0 = disabled)
  scrubber_batch_size: 100           # Objects per scrub cycle
```

A `verify_on_replicate` field was also parsed from this section, but nothing read it and replicas were never hash-checked. It became a real setting in v0.101.x.

All fields are optional and default to disabled. This is a non-breaking change - existing configs work without modification.

**New admin commands:**

- `admin scrub [-batch-size N]` - trigger an on-demand integrity scrub cycle.
- `admin backfill-checksums [-batch-size N]` - compute and store hashes for objects written before integrity was enabled.

**New metrics:**

- `s3o_integrity_checks_total{operation}` - hash verifications performed (read, scrub).
- `s3o_integrity_errors_total{operation}` - hash mismatches detected (read, scrub).

**Behavioral notes:**

- Integrity config is hot-reloadable via SIGHUP.
- The scrubber reads objects from backends, which counts against usage quota (API calls + egress).
- Encrypted objects are decrypted before hashing - the hash is always computed on plaintext.

### v0.19.x

**Breaking changes:**

- `encryption.NewEncryptor` now returns `(*Encryptor, error)` instead of `*Encryptor`. Callers must handle the error.
- `LoginThrottle.IsLockedOut`, `RecordFailure`, and `RecordSuccess` accept a resolved client IP string instead of a raw `remoteAddr`. Callers are responsible for IP extraction via `ExtractClientIP`.

**Config validation:**

- `encryption.master_key_file` must exist and be exactly 32 bytes at startup. Previously validated only at first use.
- Invalid worker pool concurrency (<= 0) logs a warning when clamped to 1.

**Metrics:**

- `s3o_rebalance_pending` (gauge) - objects planned for rebalance in the current cycle.
- `s3o_encryption_unknown_key_id_total` (counter) - decryption attempts with an unrecognized keyID.

**Behavioral changes:**

- `Close()` is idempotent on `RedisCounterBackend`, `RateLimiter`, and `LoginThrottle`.
- Parallel broadcast reads cancel losing goroutine contexts on first success.
- Backend drain queries only the target backend's multipart uploads (`GetMultipartUploadsByBackend`).
- UI API error responses return `Content-Type: application/json`.
- UI login evaluates `checkSecret` unconditionally to prevent timing side-channel on access key validity.
- Admin token check no longer short-circuits on empty token.
- `remove-backend --purge` now requires `--confirm` flag. Without it, `--purge` is a dry-run that shows what would be destroyed. API requires two-phase confirmation with a signed token (60s TTL).
- UI API POST requests now require a `X-CSRF-Token` header matching the `s3orch_csrf` cookie (double-submit cookie pattern). GET requests are unaffected.
- `/health` and `/health/ready` responses no longer include the `instance` field (hostname).
- Prometheus metrics can be served on a separate listener via `telemetry.metrics.listen`.

**New config fields:**

- `buckets[].max_multipart_uploads` - optional limit on active multipart uploads per bucket (default: 0, unlimited). Returns `503 SlowDown` when exceeded.
- `telemetry.metrics.listen` - optional separate address for the metrics endpoint (e.g., `127.0.0.1:9091`).

### v0.14.x

**New configuration fields:**

- `server.max_concurrent_reads` -- separate concurrency limit for read operations (GET, HEAD). Default: 0 (uses global limit).
- `server.max_concurrent_writes` -- separate concurrency limit for write operations (PUT, POST, DELETE). Default: 0 (uses global limit).
- `server.load_shed_threshold` -- active load shedding threshold as a fraction of pool capacity (0.0--1.0). When in-flight requests exceed this ratio, new requests are probabilistically rejected with probability ramping linearly to 100% at full capacity. Default: 0 (disabled).
- `server.admission_wait` -- brief wait duration before rejecting when the admission semaphore is full (e.g. `50ms`, `100ms`). Smooths micro-bursts without adding latency during sustained overload. Default: 0 (instant rejection).

**Behavioral changes:**

- **Retry-After headers** -- 503 (admission control) and 429 (rate limit) responses now include a `Retry-After: 1` header. AWS S3 SDKs and well-behaved HTTP clients use this for backoff timing instead of retrying immediately.
- **Early upload rejection** -- PUT requests are pre-checked for backend capacity before the request body is read. When clients send `Expect: 100-continue`, uploads to full backends are rejected without transmitting the body, saving bandwidth.
- **Separate read/write admission pools** -- when `max_concurrent_reads` and `max_concurrent_writes` are both set, reads and writes get independent concurrency limits. A burst of large uploads no longer starves GETs and HEADs.
- **Active load shedding** -- when `load_shed_threshold` is set, requests are probabilistically rejected before the hard admission limit. This provides smooth degradation instead of a cliff at the concurrency limit.
- **Admission queue timeout** -- when `admission_wait` is set, requests briefly wait for a slot before being rejected, smoothing short traffic spikes.

**New metrics:**

- `s3o_load_shed_total` (counter) -- requests probabilistically shed before the hard admission limit
- `s3o_early_rejections_total` (counter) -- uploads rejected before body transmission due to no backend capacity

### v0.13.x

**Performance improvements:**

- **Dedicated HTTP transport per backend** -- each S3 backend now gets its own `http.Transport` with tuned connection pool settings (100 max idle, 90s idle timeout, 30s keepalive, 10s dial/TLS timeouts). Improves throughput by reducing connection setup latency and provides per-backend resource isolation.
- **DNS freshness via idle connection recycling** -- the 90-second `IdleConnTimeout` forces fresh DNS resolution on reconnection, allowing the orchestrator to follow backend endpoint changes without restarts.
- **Shared buffer pool for streaming** -- a `sync.Pool` of reusable 32 KB buffers replaces per-call `io.Copy` allocations at all streaming sites (GET proxy, PUT body buffering, CopyObject, multipart assembly, UI downloads), reducing GC pressure under high concurrency.

### v0.12.x

**Database migrations:**

- `00004_add_orphan_bytes.sql` -- adds `orphan_bytes` column to `backend_quotas` and `size_bytes` column to `cleanup_queue` (auto-applied on startup)

**New configuration fields:**

- `replication.concurrency` -- parallel object replications per cycle (default: 5)
- `cleanup_queue.concurrency` -- parallel cleanup deletions per worker tick (default: 10)

**Behavioral changes:**

- **Worker pool parallelism** - the cleanup worker, replicator, single-key DeleteObject, batch DeleteObjects, and rebalancer now use a shared bounded-concurrency worker pool. The cleanup worker and replicator concurrency are configurable; the rebalancer retains its existing `rebalance.concurrency` field.
- **Orphan bytes tracking** - the cleanup queue now tracks the size of each enqueued item. On enqueue, the backend's `orphan_bytes` counter is incremented; on successful cleanup, it is decremented. All capacity checks (write routing, replication target selection, spread utilization ratio) subtract `orphan_bytes` from available space to prevent quota overcommitment during backend outages.
- **Exhausted cleanup items preserved** - items that exceed 10 retry attempts remain in the queue with `orphan_bytes` still reserved, rather than being removed. This prevents the write path from overcommitting storage. Operators must manually resolve these items.
- **Overwrite displaced copies** - when a PutObject overwrites an existing key, stale copies on other backends are now enqueued for cleanup with their size tracked, rather than being silently abandoned if the immediate delete fails.

**New metrics:**

- `s3o_quota_orphan_bytes` (gauge, `backend` label) - bytes reserved by pending cleanup items per backend

### v0.11.x

**New configuration fields:**

- `rate_limit.cleanup_interval` -- stale entry eviction interval (default: 1m)
- `rate_limit.cleanup_max_age` -- entries not seen within this window are evicted (default: 5m)
- `redis` section -- optional shared usage counters via Redis for multi-instance deployments
  - `redis.address` -- Redis host:port (required when section is present)
  - `redis.password` -- AUTH password (optional)
  - `redis.db` -- Redis database number (default: 0)
  - `redis.tls` -- enable TLS (default: false)
  - `redis.key_prefix` -- key namespace (default: "s3orch")
  - `redis.failure_threshold` -- circuit breaker threshold (default: 3)
  - `redis.open_timeout` -- circuit breaker probe delay (default: 15s)
- `backends[].disable_checksum` -- disable AWS SDK default checksums (default: false). Required for Google Cloud Storage HMAC interoperability, where the SDK's streaming CRC64NVME checksums cause `SignatureDoesNotMatch` errors.
- `backends[].strip_sdk_headers` -- strip AWS SDK v2 headers (`amz-sdk-invocation-id`, `amz-sdk-request`, `accept-encoding`) and the `x-id` query parameter before request signing (default: false). Required for Google Cloud Storage, where the SDK-added headers cause `SignatureDoesNotMatch` because GCS does not include them in signature verification.

**Behavioral changes:**

- `unsigned_payload` on HTTP backends is no longer force-disabled when explicitly set to `true`. Previously, the orchestrator always forced signed (buffered) payloads over HTTP regardless of config. Now an explicit `unsigned_payload: true` is respected, which is required for large uploads to HTTP backends (MinIO, etc.) to avoid buffering the entire object in memory. HTTPS backends continue to default to unsigned payload automatically.

**New features:**

- `x-amz-meta-*` user metadata passthrough on PutObject, GetObject, HeadObject, CopyObject, and multipart uploads
- `govulncheck` CI job for Go dependency vulnerability scanning
- Optional Redis shared counters for multi-instance usage tracking with circuit breaker fallback to local counters
- Dashboard file download - download individual objects directly from the file tree in the admin UI

**New dependencies:**

- `github.com/redis/go-redis/v9`

**Database migrations:**

- `00002_multipart_metadata.sql` -- adds `metadata` JSONB column to `multipart_uploads` table (auto-applied on startup)

### v0.8.x

**New configuration fields:**

- `server.log_level` -- runtime log level (debug, info, warn, error). Default: `info`. Reloadable via SIGHUP.

**New features:**

- Admin API and CLI (`s3-orchestrator admin`) for operational tasks
- Top-level `help` subcommand listing all available commands

### v0.7.x

**New configuration fields:**

- `lifecycle.rules[]` -- object expiration rules with prefix matching and configurable retention
- `server.shutdown_delay` -- pre-stop delay for load balancer deregistration (default: 0)

### v0.6.x

**New configuration fields:**

- `backends[].ingress_byte_limit` -- monthly ingress byte limit per backend
- `usage_flush.adaptive_enabled`, `usage_flush.adaptive_threshold`, `usage_flush.fast_interval` -- adaptive usage flushing near limits
- `circuit_breaker.parallel_broadcast` -- fan-out reads during degraded mode

### v0.5.x

**New configuration fields:**

- `backends[].api_request_limit`, `backends[].egress_byte_limit` -- monthly usage limits
- `usage_flush` section -- periodic usage counter flush settings
- `server.read_header_timeout`, `server.read_timeout`, `server.write_timeout`, `server.idle_timeout` -- HTTP server timeouts
- `server.tls` section -- TLS and mTLS support

### v0.4.x

**New configuration fields:**

- `ui` section -- built-in web dashboard
- `rate_limit` section -- per-IP rate limiting
- `circuit_breaker.cache_ttl` -- key-to-backend cache during degraded mode

### v0.3.x

**New configuration fields:**

- `replication` section -- cross-backend object replication
- `rebalance.concurrency` -- parallel move operations

### v0.2.x

**New configuration fields:**

- `rebalance` section -- periodic backend rebalancing
- `buckets` section -- multi-bucket support with per-bucket credentials
- `routing_strategy` -- pack or spread write routing

### v0.1.x

Initial release with core functionality:

- Single-backend S3 proxy with PostgreSQL metadata
- Quota-based write routing across multiple backends
- Basic SigV4 authentication

## Rollback Considerations

### Database

Goose migrations support `-- +goose Down` sections for rollback. However, rolling back database migrations is generally not recommended in production because:

- Down migrations may drop columns or tables that the newer version populated with data.
- The older binary may not understand schema changes made by the newer version's startup logic.

**Recommended approach:** take a database backup before upgrading and restore it if you need to roll back.

```bash
# Before upgrade
pg_dump -h localhost -U s3proxy s3proxy > backup.sql

# If rollback needed
psql -h localhost -U s3proxy s3proxy < backup.sql
```

### Configuration

Keep the previous config file when upgrading. New versions only add fields with defaults -- they don't change the meaning of existing fields.

### Binary

The orchestrator is a single static binary. Roll back by deploying the previous version:

```bash
# Debian package
apt install s3-orchestrator=0.7.0

# Docker
docker pull ghcr.io/afreidah/s3-orchestrator:v0.7.0

# Binary
# Replace with the previous version's binary and restart
```

## Breaking Changes Policy

Starting with v1.0.0, the project will follow semantic versioning:

- **Patch** (v1.0.x): bug fixes, no config or API changes
- **Minor** (v1.x.0): new features, new optional config fields, backward-compatible
- **Major** (vX.0.0): breaking config changes, removed fields, incompatible API changes

Pre-v1.0.0 releases may include breaking changes in minor versions. Always check this document before upgrading.
