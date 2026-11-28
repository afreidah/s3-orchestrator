---
description: "Choosing between embedded SQLite and PostgreSQL, sizing the connection pool, and the migrations that manage the metadata schema."
title: "Database"
linkTitle: "Database"
---

## database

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
  max_conns: 50                  # default: 50; size to 2-3x max_concurrent_requests
  min_conns: 10                  # default: 10
  max_conn_lifetime: "5m"        # default: 5m
```

Pool settings (`max_conns`, `min_conns`, `max_conn_lifetime`) control the pgx connection pool. Size `max_conns` to 2-3x your `max_concurrent_requests` setting. See [Performance Tuning - Connection Pool Sizing](performance-tuning.md#connection-pool-sizing) for detailed guidance.


## Engines and schema

SQLite is the default for single-instance use; PostgreSQL is required for multi-instance deployments.

The orchestrator supports two metadata-store engines:

- **SQLite** (default) - embedded, zero-dependency, single-instance. A new
  database is created from a consolidated `schema.sql`; an existing one is
  upgraded by the numbered migrations embedded in the binary, each applied in
  its own transaction and recorded in a `schema_version` table. A database
  written by a newer binary is refused rather than silently mis-read.
- **PostgreSQL** - required for multi-instance deployments. Connects via
  pgx/v5 pools and auto-applies versioned migrations on startup using
  [goose](https://github.com/pressly/goose); migration files are embedded
  in the binary and tracked via a `goose_db_version` table so only
  unapplied migrations run.

Engine-agnostic orchestration lives in `internal/store/core/` (transactional
business logic against a `TxAdapter` interface). Each engine package
(`internal/store/postgres/`, `internal/store/sqlite/`) is a thin adapter
that implements the same `TxAdapter`, so the same code drives both engines.

The schema currently provisions:

| Table | Purpose |
|-------|---------|
| `backend_quotas` | Per-backend byte limit |
| `backend_quota_stripes` | Each backend's stored byte total, split across rows so concurrent writes do not serialize on one |
| `backend_orphan_stripes` | Each backend's orphan bytes, the sum of its `cleanup_queue` and `cleanup_dlq` rows, split across rows the same way. Triggers on both cleanup tables keep it in the statement that changes their rows, and usage reconciliation repairs it from the rows |
| `object_locations` | Maps object keys to backends with size tracking. `storage_key` is the path the copy's bytes occupy on its backend: each write stores its bytes at `<object key>!<id>`, so two writes of one key never share a path, and a copy whose bytes are at the object key carries `storage_key = object_key`. `(backend_name, storage_key)` is unique. `size_bytes` counts what the backend holds, so the `compression_*` columns and `logical_size` are what describe the object it decodes to; a NULL algorithm means the bytes are stored verbatim. The `managed` flag is false for objects reconcile found outside every configured virtual bucket prefix, and for encrypted objects it found with no key to decrypt them: they count toward quota, but replication, rebalance, integrity and drain skip them, and S3 listings and reads treat them as absent |
| `object_tags` | One row per [tag](tagging.md) on an object, keyed `(object_key, tag_key)`. Keyed by object key alone, not by backend, because a tag set describes the object and per-replica rows would let copies of one key disagree. `idx_object_tags_lookup` on `(tag_key, tag_value)` serves the reverse lookup: which objects carry a given tag |
| `multipart_uploads` | In-progress multipart upload metadata, including the `tagging` column holding a query-string-encoded tag set from `CreateMultipartUpload` until the upload completes |
| `multipart_parts` | Individual parts for active multipart uploads. `storage_key` is the path the part's bytes occupy, `__multipart/<upload_id>/<part>!<id>`; it is NULL for a part recorded at the part number's fixed path, `__multipart/<upload_id>/<part>` |
| `backend_usage` | Hourly API request and data transfer counters per backend and workload, keyed by `bucket_start` (UTC). A backend's cycle is the sum of its buckets from the cycle's start, and buckets older than 100 days are pruned when the backend's usage is flushed. A backend's totals are the sum of its workloads. `api_requests` counts every call made, including operations no budget charges, so it stays an honest record of request volume |
| `backend_request_usage` | Hourly request counts per backend and workload, bucketed like `backend_usage` and keyed by the pool names config declares, which is what admission judges a request against. Pools are additive - an operation charges every pool containing it - so these do not sum to `backend_usage.api_requests` and are not a decomposition of it |
| `cleanup_queue` | Bytes waiting to be deleted. Every transaction that stops recording bytes inserts their rows, claimed by its instance, which deletes the bytes after the commit; the worker retries what that delete could not complete. Deletes go to `storage_key`; `object_key` names the object the orphan belonged to |
| `cleanup_dlq` | Dead-letter for `cleanup_queue` rows that exhausted retries; surfaces unrecoverable orphans for operator action. Carries the same `storage_key` and `object_key` as the queue row |
| `pending_objects` | In-flight write intents, recorded before a write's bytes land - a PUT and its extra copies, a replica, a move, a rewrite or a multipart part - so a DB outage can't silently destroy the prior copy and the bytes are admitted against the backend's room. `storage_key` is the path the upload writes, which the reaper HEADs and deletes at. Carries the same stored-form columns as `object_locations`, so an intent the reaper promotes describes bytes that can actually be read |
| `usage_flushes` | IDs of usage batches already applied, so a batch staged in Redis that more than one flush finds is applied at most once |
| `notification_outbox` | Durable webhook event delivery queue |
| `buckets` | Virtual buckets provisioned through the API rather than the config file |
| `users` | Identities that credentials belong to and grants are given to |
| `credentials` | Keypairs issued through the API, each belonging to one user |
| `grants` | A user's permissions on a bucket, a backend, or the orchestrator |
| `backend_states` | A backend's state flags as one integer - cordoned (1), [draining](operations.md#draining-a-backend) (2), drained (4), drain failed (8) - and its most recent drain's progress: objects moved, the error that stopped a failed drain, and when it started and finished. A backend with no row, or a row with no flags set, is in normal service. Bits are only ever added, never renumbered. No foreign key to `backend_quotas`, so the record outlives that row |

The schema also defines one view, `backend_capacity`: per backend, the byte limit, stored bytes, orphan bytes (the sum of `size_bytes` over its `cleanup_queue` and `cleanup_dlq` rows, read from `backend_orphan_stripes`), in-flight bytes (incomplete multipart parts plus the intents of writes still uploading), the bytes still available (NULL when there is no limit), and its state flags (0 when it has no row). A claim on a backend with a ceiling reads its available bytes here, so a pending intent and a replica are refused by the same definition, and the quota tracker refreshes its baselines from the same figures. Claims and new multipart uploads read the flags from `backend_states`, refusing a backend carrying a flag writes do not accept by testing them against a mask the orchestrator passes in.

Quota updates are transactional: object location inserts/deletes and quota counter changes happen atomically.

`object_tags` carries no foreign key, because there is no table to point at: `object_locations` is keyed `(object_key, backend_name)` and nothing is keyed on object key alone, so `ON DELETE CASCADE` cannot express the relationship. The store clears the rows explicitly instead, in the same transaction and under the same key lock as the write that orphaned them - every path that puts a new object at a key or removes the last copy of one.

All Postgres SQL queries live in `internal/store/postgres/sqlc/queries/` as annotated `.sql` files. Type-safe Go code is generated by sqlc into `internal/store/postgres/sqlc/`. To regenerate after editing queries:

```bash
make generate
```
