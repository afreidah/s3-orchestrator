-- ---------------------------------------------------------------------------
-- S3 Orchestrator — Consolidated SQLite Schema (v1)
--
-- Translates the PostgreSQL migrations into a single idempotent schema.
-- Translation rules applied:
--   BIGSERIAL        → INTEGER PRIMARY KEY AUTOINCREMENT  (id columns only)
--   TIMESTAMPTZ      → TEXT  (ISO-8601 strings)
--   DEFAULT NOW()    → DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
--   JSONB            → TEXT
--   BYTEA            → BLOB
--   BIGINT           → INTEGER
--   BOOLEAN          → INTEGER  (0/1)
--   text_pattern_ops → removed (SQLite has no operator classes)
--   CONCURRENTLY     → removed (SQLite has no concurrent DDL)
-- ---------------------------------------------------------------------------

-- Schema version tracking (SQLite-specific, replaces goose_db_version).
CREATE TABLE IF NOT EXISTS schema_version (
    version INTEGER NOT NULL
);

-- Track quota usage per backend.
CREATE TABLE IF NOT EXISTS backend_quotas (
    backend_name TEXT PRIMARY KEY,
    bytes_limit  INTEGER NOT NULL,
    updated_at   TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

-- A backend's ledger figures, split across stripe rows so concurrent writers
-- take different row locks, and by the stored form and managed flag of the
-- copies each row counts. A figure is the sum over a backend's rows; an
-- individual row is signed and carries no meaning on its own.
CREATE TABLE IF NOT EXISTS backend_quota_stripes (
    backend_name   TEXT    NOT NULL REFERENCES backend_quotas(backend_name) ON DELETE CASCADE,
    stripe_id      INTEGER NOT NULL,
    form           INTEGER NOT NULL DEFAULT 0,
    managed        INTEGER NOT NULL DEFAULT 1,
    copies         INTEGER NOT NULL DEFAULT 0,
    bytes_used     INTEGER NOT NULL DEFAULT 0,
    object_bytes   INTEGER NOT NULL DEFAULT 0,
    never_scrubbed INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (backend_name, stripe_id, form, managed)
);

-- Track which backend stores which object (composite PK supports replication).
CREATE TABLE IF NOT EXISTS object_locations (
    object_key     TEXT NOT NULL,
    backend_name   TEXT NOT NULL REFERENCES backend_quotas(backend_name),
    -- The path this copy's bytes occupy on the backend. A write stores them
    -- under object_key || '!' || intent_id, so two writes to one backend never
    -- share a path and a cleanup deletes only its own write's bytes. A row
    -- whose bytes are at the object key holds storage_key = object_key.
    storage_key    TEXT NOT NULL,
    size_bytes     INTEGER NOT NULL,
    encrypted      INTEGER NOT NULL DEFAULT 0,
    encryption_key BLOB,
    key_id         TEXT,
    plaintext_size INTEGER,
    content_hash   TEXT,
    managed        INTEGER NOT NULL DEFAULT 1,
    -- NULL means never verified; the scrub queue falls back to created_at.
    last_scrubbed_at TEXT,
    -- NULL algorithm means the bytes are stored verbatim. logical_size is the
    -- size the client wrote, which differs from plaintext_size once the stored
    -- bytes are ciphertext of compressed data.
    compression_algorithm      TEXT,
    compression_level          TEXT,
    compression_format_version INTEGER,
    logical_size               INTEGER,
    -- What the encoder produced for a copy it declined to store compressed, and
    -- the level it produced it at. NULL means never probed. The uncompressed
    -- listing judges these against the current settings so a copy already known
    -- not to shrink enough is not downloaded and encoded again to find out.
    compression_probe_size     INTEGER,
    compression_probe_level    TEXT,
    -- What a HEAD answers with, held here so every copy reports the same
    -- validator and the backend round trip can be skipped. NULL means unknown,
    -- which is distinct from a known-empty content type or metadata set.
    etag           TEXT,
    content_type   TEXT,
    user_metadata  TEXT,
    created_at     TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Generated from the columns above, so neither can disagree with them.
    -- form is the set of layers the bytes carry: compressed (1), encrypted (2),
    -- hashed (4) and keyed (8). object_size is the size the client wrote.
    form INTEGER NOT NULL GENERATED ALWAYS AS (
        (CASE WHEN NULLIF(compression_algorithm, '') IS NOT NULL THEN 1 ELSE 0 END)
        | (CASE WHEN encrypted THEN 2 ELSE 0 END)
        | (CASE WHEN NULLIF(content_hash, '') IS NOT NULL THEN 4 ELSE 0 END)
        | (CASE WHEN length(encryption_key) > 0 THEN 8 ELSE 0 END)
    ) VIRTUAL,
    object_size INTEGER NOT NULL GENERATED ALWAYS AS (
        CASE
            WHEN NULLIF(compression_algorithm, '') IS NOT NULL THEN COALESCE(logical_size, 0)
            WHEN encrypted THEN COALESCE(plaintext_size, 0)
            ELSE size_bytes
        END
    ) VIRTUAL,
    PRIMARY KEY (object_key, backend_name)
);

CREATE INDEX IF NOT EXISTS idx_object_locations_key_pattern
    ON object_locations(object_key);

CREATE INDEX IF NOT EXISTS idx_object_locations_created
    ON object_locations(created_at);

-- Backs the scrub queue: least recently touched first, so a freshly written
-- copy sorts behind an old one that has gone unverified.
CREATE INDEX IF NOT EXISTS idx_object_locations_scrub_queue
    ON object_locations(COALESCE(last_scrubbed_at, created_at), object_key);

CREATE INDEX IF NOT EXISTS idx_object_locations_key_created
    ON object_locations(object_key, created_at);

-- Backs drain and purge paging, which walk a backend's managed rows smallest
-- first by (size_bytes, object_key).
CREATE INDEX IF NOT EXISTS idx_object_locations_managed_size
    ON object_locations(backend_name, size_bytes, object_key) WHERE managed;

-- Backs reconcile's sorted-merge join, which walks the ledger in the byte order
-- a backend listing returns. Being unique, it also enforces one object per path
-- per backend.
CREATE UNIQUE INDEX IF NOT EXISTS idx_object_locations_backend_storage_key
    ON object_locations(backend_name, storage_key);

-- Track in-progress multipart uploads.
CREATE TABLE IF NOT EXISTS multipart_uploads (
    upload_id      TEXT PRIMARY KEY,
    object_key     TEXT NOT NULL,
    backend_name   TEXT NOT NULL REFERENCES backend_quotas(backend_name),
    content_type   TEXT,
    metadata       TEXT,
    encryption_key BLOB,
    key_id         TEXT,
    tagging        TEXT,
    created_at     TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Set while a completion assembles the parts; see migrations/0031.
    completion_heartbeat_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_multipart_uploads_created
    ON multipart_uploads(created_at);

CREATE INDEX IF NOT EXISTS idx_multipart_uploads_key_pattern
    ON multipart_uploads(object_key);

CREATE INDEX IF NOT EXISTS idx_multipart_uploads_backend_name
    ON multipart_uploads(backend_name);

-- Track individual parts of multipart uploads.
CREATE TABLE IF NOT EXISTS multipart_parts (
    upload_id      TEXT NOT NULL REFERENCES multipart_uploads(upload_id) ON DELETE CASCADE,
    part_number    INT NOT NULL,
    etag           TEXT NOT NULL,
    size_bytes     INTEGER NOT NULL,
    encrypted      INTEGER NOT NULL DEFAULT 0,
    encryption_key BLOB,
    key_id         TEXT,
    plaintext_size INTEGER,
    -- MD5 of the bytes the client sent for this part, which etag is not once
    -- the stored part is ciphertext. The AWS multipart ETag is the MD5 of the
    -- concatenated part digests, so it can only be built from these.
    plaintext_etag TEXT,
    created_at     TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- The path this part's upload wrote. NULL for a part recorded before each
    -- upload had its own path, which sits at the part number's fixed path.
    storage_key    TEXT,
    PRIMARY KEY (upload_id, part_number)
);

-- Track per-backend API requests and data transfer by hourly bucket (UTC) and
-- workload. A backend's cycle is the sum of its buckets from the cycle's start.
CREATE TABLE IF NOT EXISTS backend_usage (
    backend_name  TEXT NOT NULL REFERENCES backend_quotas(backend_name),
    bucket_start  TEXT NOT NULL,
    workload      TEXT NOT NULL,
    api_requests  INTEGER NOT NULL DEFAULT 0,
    egress_bytes  INTEGER NOT NULL DEFAULT 0,
    ingress_bytes INTEGER NOT NULL DEFAULT 0,
    updated_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    PRIMARY KEY (backend_name, bucket_start, workload)
);

CREATE INDEX IF NOT EXISTS idx_backend_usage_bucket_start
    ON backend_usage(bucket_start);

-- Per-pool request counts, keyed by the pool names config declares. Additive
-- with each other rather than a decomposition of backend_usage.api_requests:
-- an operation charges every pool that contains it.
CREATE TABLE IF NOT EXISTS backend_request_usage (
    backend_name TEXT NOT NULL REFERENCES backend_quotas(backend_name),
    bucket_start TEXT NOT NULL,
    workload     TEXT NOT NULL,
    pool         TEXT NOT NULL,
    requests     INTEGER NOT NULL DEFAULT 0,
    updated_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    PRIMARY KEY (backend_name, bucket_start, workload, pool)
);

CREATE INDEX IF NOT EXISTS idx_backend_request_usage_bucket_start
    ON backend_request_usage(bucket_start);

-- One row per shared usage batch applied above, written in the same
-- transaction as its deltas, so a batch is never applied twice.
CREATE TABLE IF NOT EXISTS usage_flushes (
    flush_id   TEXT PRIMARY KEY,
    applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);
CREATE INDEX IF NOT EXISTS idx_usage_flushes_applied_at ON usage_flushes(applied_at);

-- Queue for retrying failed backend object deletions (orphan cleanup).
CREATE TABLE IF NOT EXISTS cleanup_queue (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    backend_name TEXT NOT NULL REFERENCES backend_quotas(backend_name),
    object_key   TEXT NOT NULL,
    -- The path the deletion is for. A queued cleanup outlives the row it came
    -- from, so the path travels with it; object_key stays beside it so the
    -- queue still says which object the orphan belongs to.
    storage_key  TEXT NOT NULL,
    reason       TEXT NOT NULL,
    size_bytes   INTEGER NOT NULL DEFAULT 0,
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    next_retry   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    attempts     INT NOT NULL DEFAULT 0,
    last_error   TEXT,
    claimed_at   TEXT,
    claimed_by   TEXT
);

CREATE INDEX IF NOT EXISTS idx_cleanup_queue_claim
    ON cleanup_queue(next_retry, created_at) WHERE attempts < 10;

-- The keys whose copies plus live intents are off the replication factor.
-- direction is -1 for a key short of the factor and 1 for one past it.
CREATE TABLE IF NOT EXISTS replication_queue (
    object_key  TEXT PRIMARY KEY,
    direction   INTEGER NOT NULL,
    attempts    INT NOT NULL DEFAULT 0,
    next_retry  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    version     INTEGER NOT NULL DEFAULT 1,
    created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE INDEX IF NOT EXISTS idx_replication_queue_due
    ON replication_queue (direction, next_retry);

-- size_bytes rides last so backend_capacity's orphan sum runs from the index.
CREATE INDEX IF NOT EXISTS idx_cleanup_queue_backend_storage_key
    ON cleanup_queue(backend_name, storage_key, size_bytes);

-- Dead-letter for cleanup_queue rows that exhausted their retry budget
-- without ever succeeding at the physical backend delete. The bytes are
-- still on disk, so orphan_bytes is NOT decremented; operators inspect
-- this table to find unrecoverable orphans and decide whether to retry
-- or write each entry off deliberately.
CREATE TABLE IF NOT EXISTS cleanup_dlq (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    original_id       INTEGER NOT NULL,
    backend_name      TEXT NOT NULL REFERENCES backend_quotas(backend_name),
    object_key        TEXT NOT NULL,
    storage_key       TEXT NOT NULL,
    reason            TEXT NOT NULL,
    size_bytes        INTEGER NOT NULL DEFAULT 0,
    attempts          INT NOT NULL,
    first_enqueued_at TEXT NOT NULL,
    moved_at          TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    last_error        TEXT
);

CREATE INDEX IF NOT EXISTS idx_cleanup_dlq_backend_storage_key
    ON cleanup_dlq(backend_name, storage_key, size_bytes);

-- A backend's orphan bytes: the sum of its cleanup_queue and cleanup_dlq rows,
-- kept by the triggers below as rows are inserted, updated and deleted. SQLite
-- has one writer, so each total stays on stripe zero; the stripe column keeps
-- the table the shape Postgres gives it.
CREATE TABLE IF NOT EXISTS backend_orphan_stripes (
    backend_name TEXT    NOT NULL REFERENCES backend_quotas(backend_name) ON DELETE CASCADE,
    stripe_id    INTEGER NOT NULL,
    bytes        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (backend_name, stripe_id)
);

CREATE TRIGGER IF NOT EXISTS cleanup_queue_orphans_insert AFTER INSERT ON cleanup_queue
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (NEW.backend_name, 0, NEW.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
END;

CREATE TRIGGER IF NOT EXISTS cleanup_queue_orphans_delete AFTER DELETE ON cleanup_queue
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (OLD.backend_name, 0, -OLD.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
END;

CREATE TRIGGER IF NOT EXISTS cleanup_queue_orphans_update AFTER UPDATE OF backend_name, size_bytes ON cleanup_queue
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (OLD.backend_name, 0, -OLD.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (NEW.backend_name, 0, NEW.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
END;

CREATE TRIGGER IF NOT EXISTS cleanup_dlq_orphans_insert AFTER INSERT ON cleanup_dlq
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (NEW.backend_name, 0, NEW.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
END;

CREATE TRIGGER IF NOT EXISTS cleanup_dlq_orphans_delete AFTER DELETE ON cleanup_dlq
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (OLD.backend_name, 0, -OLD.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
END;

CREATE TRIGGER IF NOT EXISTS cleanup_dlq_orphans_update AFTER UPDATE OF backend_name, size_bytes ON cleanup_dlq
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (OLD.backend_name, 0, -OLD.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes) VALUES (NEW.backend_name, 0, NEW.size_bytes)
    ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes;
END;

-- Durable webhook notification delivery queue.
CREATE TABLE IF NOT EXISTS notification_outbox (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    event_type   TEXT NOT NULL,
    payload      TEXT NOT NULL,
    endpoint_url TEXT NOT NULL,
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    next_retry   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    attempts     INT NOT NULL DEFAULT 0,
    last_error   TEXT
);

CREATE INDEX IF NOT EXISTS idx_notification_outbox_pending
    ON notification_outbox(next_retry);

-- In-flight PutObject intent tracking. The write path inserts a row before
-- the backend PUT and removes it on a successful metadata commit; the
-- pending reaper resolves any rows left behind by a failed commit so a DB
-- outage between PUT and RecordObject cannot silently destroy the prior
-- copy of an overwritten key. See migrations/00008_pending_objects.sql for
-- the full design notes (mirrored here for the SQLite backend).
CREATE TABLE IF NOT EXISTS pending_objects (
    intent_id      TEXT PRIMARY KEY,
    object_key     TEXT NOT NULL,
    -- Where this write is putting its bytes. Written before the upload, so it
    -- is the only record of the path if the commit never happens: the reaper
    -- and the companion-discard path both delete at what it says.
    storage_key    TEXT NOT NULL,
    backend_name   TEXT NOT NULL REFERENCES backend_quotas(backend_name),
    size_bytes     INTEGER NOT NULL,
    encrypted      INTEGER NOT NULL DEFAULT 0,
    encryption_key BLOB,
    key_id         TEXT,
    plaintext_size INTEGER,
    content_hash   TEXT,
    compression_algorithm      TEXT,
    compression_level          TEXT,
    compression_format_version INTEGER,
    logical_size               INTEGER,
    -- Carried so a reaper-promoted intent keeps the identity the write knew.
    etag           TEXT,
    content_type   TEXT,
    user_metadata  TEXT,
    created_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- A primary intent's promotion clears the key's other copies; a companion's
    -- adds to them. Postgres carries a CHECK constraint on the allowed values;
    -- SQLite cannot add one to an existing table, so the store enforces it.
    role           TEXT NOT NULL DEFAULT 'primary',
    -- The write's tag set, query-string encoded, applied if the reaper
    -- promotes the intent. NULL when the write carried none.
    tagging        TEXT
);

CREATE INDEX IF NOT EXISTS idx_pending_objects_created
    ON pending_objects(created_at);

CREATE INDEX IF NOT EXISTS idx_pending_objects_key
    ON pending_objects(object_key);

-- size_bytes rides last so backend_capacity's in-flight sum runs from the index.
CREATE INDEX IF NOT EXISTS idx_pending_objects_backend_storage_key
    ON pending_objects(backend_name, storage_key, size_bytes);

-- S3 object tags, keyed by object rather than by copy so replicas of a key
-- cannot disagree about the set. Rows rather than a JSON column because
-- lifecycle expiry by tag filters on (tag_key, tag_value) and needs an index.
-- No foreign key: nothing is keyed on object_key alone, so core clears these
-- rows at every path that puts a new object at a key or removes its last copy.
-- See migrations/0009_object_tags.sql for the full design notes.
CREATE TABLE IF NOT EXISTS object_tags (
    object_key TEXT NOT NULL,
    tag_key    TEXT NOT NULL,
    tag_value  TEXT NOT NULL,
    PRIMARY KEY (object_key, tag_key)
);

CREATE INDEX IF NOT EXISTS idx_object_tags_lookup
    ON object_tags(tag_key, tag_value);

-- A database-backed set of buckets and the users that reach them, merged with
-- what the config file declares when the bucket registry is assembled.
-- Resolution runs the chain: an access key names a credential, a credential
-- belongs to a user, and a user holds a grant per bucket it may reach. A grant
-- carries no permission column, and its absence means full access.
-- See migrations/0015_bucket_provisioning.sql for the full design notes.
CREATE TABLE IF NOT EXISTS buckets (
    name                  TEXT PRIMARY KEY,
    max_multipart_uploads INTEGER NOT NULL DEFAULT 0,
    cors                  TEXT,
    created_at            TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- See migrations/0038_bucket_storage_settings.sql.
    stored_form           INTEGER,
    replication_factor    INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS users (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL UNIQUE,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

CREATE TABLE IF NOT EXISTS credentials (
    access_key_id TEXT PRIMARY KEY,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    secret        TEXT NOT NULL,
    label         TEXT,
    disabled      INTEGER NOT NULL DEFAULT 0,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    last_used_at  TEXT
);

CREATE INDEX IF NOT EXISTS idx_credentials_user
    ON credentials(user_id);

-- A grant names a resource: a kind and a name. The kinds are bucket, backend and
-- orchestrator, and orchestrator carries the empty name because there is only
-- one of it. The
-- kind is in the key so one user can hold a grant on a bucket and on a backend
-- that happen to share a name.
CREATE TABLE IF NOT EXISTS grants (
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    resource_kind TEXT NOT NULL DEFAULT 'bucket',
    resource_name TEXT NOT NULL,
    permissions   TEXT NOT NULL DEFAULT '',
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    PRIMARY KEY (user_id, resource_kind, resource_name)
);

-- A backend's state flags (cordoned 1, draining 2, drained 4, drain failed 8)
-- and its most recent drain's progress. A row with no flags set is a backend in
-- normal service. Bits are only ever added, never renumbered. No foreign key to
-- backend_quotas: the drained state has to outlive that row when a backend is
-- removed.
CREATE TABLE IF NOT EXISTS backend_states (
    backend_name  TEXT PRIMARY KEY,
    objects_moved INTEGER NOT NULL DEFAULT 0,
    last_error    TEXT,
    started_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    finished_at   TEXT,
    flags         INTEGER NOT NULL DEFAULT 0
);

-- What occupies each backend and the state flags it carries, defined once for
-- the room check and the quota tracker's baseline refresh. In-flight is
-- incomplete multipart parts plus the intents of writes still uploading, and
-- orphans are the bytes queued or dead-lettered cleanup rows still have to
-- delete. available_bytes is NULL for a backend with no ceiling
-- (bytes_limit = 0), and flags is 0 for a backend with no state row.
CREATE VIEW IF NOT EXISTS backend_capacity AS
SELECT q.backend_name,
       q.bytes_limit,
       MAX(0, COALESCE(s.bytes_used, 0)) AS bytes_used,
       MAX(0, COALESCE(o.orphan_bytes, 0)) AS orphan_bytes,
       COALESCE(m.inflight, 0) + COALESCE(p.inflight, 0) AS inflight_bytes,
       CASE WHEN q.bytes_limit = 0 THEN NULL
            ELSE q.bytes_limit
                 - MAX(0, COALESCE(s.bytes_used, 0))
                 - MAX(0, COALESCE(o.orphan_bytes, 0))
                 - COALESCE(m.inflight, 0)
                 - COALESCE(p.inflight, 0)
       END AS available_bytes,
       COALESCE(st.flags, 0) AS flags
FROM backend_quotas q
LEFT JOIN (
    SELECT backend_name, SUM(bytes_used) AS bytes_used
    FROM backend_quota_stripes
    GROUP BY backend_name
) s ON s.backend_name = q.backend_name
LEFT JOIN (
    SELECT backend_name, SUM(bytes) AS orphan_bytes
    FROM backend_orphan_stripes
    GROUP BY backend_name
) o ON o.backend_name = q.backend_name
LEFT JOIN (
    SELECT mu.backend_name, SUM(mp.size_bytes) AS inflight
    FROM multipart_uploads mu
    JOIN multipart_parts mp ON mp.upload_id = mu.upload_id
    GROUP BY mu.backend_name
) m ON m.backend_name = q.backend_name
LEFT JOIN (
    SELECT backend_name, SUM(size_bytes) AS inflight
    FROM pending_objects
    GROUP BY backend_name
) p ON p.backend_name = q.backend_name
LEFT JOIN backend_states st ON st.backend_name = q.backend_name;

-- Stamp the schema version after all tables and indexes are created.
INSERT INTO schema_version (version) VALUES (39);
