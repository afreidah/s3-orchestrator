-- A backend's orphan bytes are the sum of its cleanup_queue and cleanup_dlq
-- rows. Triggers on both tables keep that sum in backend_orphan_stripes as rows
-- are inserted, updated and deleted, so backend_capacity reads it there instead
-- of summing the cleanup backlog on every claim. SQLite has one writer, so the
-- triggers keep each total on stripe zero; the stripe column keeps the table
-- the shape Postgres gives it.

DROP VIEW IF EXISTS backend_capacity;

CREATE TABLE IF NOT EXISTS backend_orphan_stripes (
    backend_name TEXT    NOT NULL REFERENCES backend_quotas(backend_name) ON DELETE CASCADE,
    stripe_id    INTEGER NOT NULL,
    bytes        INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (backend_name, stripe_id)
);

INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes)
SELECT backend_name, 0, SUM(size_bytes)
FROM (
    SELECT backend_name, size_bytes FROM cleanup_queue
    UNION ALL
    SELECT backend_name, size_bytes FROM cleanup_dlq
)
GROUP BY backend_name;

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
