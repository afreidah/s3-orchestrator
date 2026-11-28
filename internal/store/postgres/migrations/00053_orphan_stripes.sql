-- -----------------------------------------------------------------------------
-- Orphan Byte Stripes
--
-- Author: Alex Freidah
--
-- A backend's orphan bytes are the sum of its cleanup_queue and cleanup_dlq
-- rows. Triggers on both tables keep that sum in backend_orphan_stripes in the
-- same statement that changes the rows, so backend_capacity reads at most 16
-- rows per backend instead of the cleanup backlog, which a claim on a capped
-- backend reads while it holds the backend's claim lock. A transaction adds to
-- the stripe its connection maps to, so concurrent cleanup writes on one
-- backend seldom wait on one row. Rows are signed and only their sum means
-- anything, as with backend_quota_stripes.
--
-- reconcile_orphan_stripes() adds each backend's difference between its rows
-- and its stripes to stripe zero. It fills the stripes here, runs after a
-- TRUNCATE, which fires no row or statement triggers, and runs with the usage
-- reconcile for anything else that bypasses them, such as a data-only restore.
-- -----------------------------------------------------------------------------

-- +goose Up

-- Holds cleanup writes off until the triggers exist and the fill has run, so no
-- row lands between the two.
LOCK TABLE cleanup_queue, cleanup_dlq IN SHARE ROW EXCLUSIVE MODE;

CREATE TABLE backend_orphan_stripes (
    backend_name TEXT     NOT NULL REFERENCES backend_quotas(backend_name) ON DELETE CASCADE,
    stripe_id    SMALLINT NOT NULL,
    bytes        BIGINT   NOT NULL DEFAULT 0,
    PRIMARY KEY (backend_name, stripe_id)
);

-- Both sides are read from the statement's one snapshot and the difference is
-- added rather than written over, so a cleanup write committing alongside keeps
-- its own adjustment. Every stripe write takes its rows in backend byte order.
-- +goose StatementBegin
CREATE FUNCTION reconcile_orphan_stripes() RETURNS void
LANGUAGE sql AS $$
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes)
    SELECT q.backend_name, 0, (COALESCE(r.bytes, 0) - COALESCE(s.bytes, 0))::bigint
    FROM backend_quotas q
    LEFT JOIN (
        SELECT backend_name, SUM(size_bytes) AS bytes
        FROM (
            SELECT backend_name, size_bytes FROM cleanup_queue
            UNION ALL
            SELECT backend_name, size_bytes FROM cleanup_dlq
        ) queued
        GROUP BY backend_name
    ) r ON r.backend_name = q.backend_name
    LEFT JOIN (
        SELECT backend_name, SUM(bytes) AS bytes
        FROM backend_orphan_stripes
        GROUP BY backend_name
    ) s ON s.backend_name = q.backend_name
    WHERE COALESCE(r.bytes, 0) <> COALESCE(s.bytes, 0)
    ORDER BY q.backend_name COLLATE "C"
    ON CONFLICT (backend_name, stripe_id) DO UPDATE
    SET bytes = backend_orphan_stripes.bytes + EXCLUDED.bytes;
$$;
-- +goose StatementEnd

-- Adds the bytes of the rows a statement inserted, or takes off those it
-- deleted. The insert and delete triggers both name their transition table
-- changed, so one function serves both.
-- +goose StatementBegin
CREATE FUNCTION orphan_stripes_adjust() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes)
    SELECT backend_name, pg_backend_pid() % 16,
           CASE TG_OP WHEN 'INSERT' THEN SUM(size_bytes) ELSE -SUM(size_bytes) END
    FROM changed
    GROUP BY backend_name
    HAVING SUM(size_bytes) <> 0
    ORDER BY backend_name COLLATE "C"
    ON CONFLICT (backend_name, stripe_id) DO UPDATE
    SET bytes = backend_orphan_stripes.bytes + EXCLUDED.bytes;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- Moves a row's bytes when an update changes its backend or its size.
-- +goose StatementBegin
CREATE FUNCTION orphan_stripes_move() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes)
    SELECT backend_name, pg_backend_pid() % 16, SUM(bytes)
    FROM (VALUES (OLD.backend_name, -OLD.size_bytes), (NEW.backend_name, NEW.size_bytes)) moved (backend_name, bytes)
    GROUP BY backend_name
    HAVING SUM(bytes) <> 0
    ORDER BY backend_name COLLATE "C"
    ON CONFLICT (backend_name, stripe_id) DO UPDATE
    SET bytes = backend_orphan_stripes.bytes + EXCLUDED.bytes;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION orphan_stripes_after_truncate() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM reconcile_orphan_stripes();
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER cleanup_queue_orphans_insert AFTER INSERT ON cleanup_queue
    REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION orphan_stripes_adjust();
CREATE TRIGGER cleanup_queue_orphans_delete AFTER DELETE ON cleanup_queue
    REFERENCING OLD TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION orphan_stripes_adjust();
CREATE TRIGGER cleanup_queue_orphans_update AFTER UPDATE OF backend_name, size_bytes ON cleanup_queue
    FOR EACH ROW EXECUTE FUNCTION orphan_stripes_move();
CREATE TRIGGER cleanup_queue_orphans_truncate AFTER TRUNCATE ON cleanup_queue
    FOR EACH STATEMENT EXECUTE FUNCTION orphan_stripes_after_truncate();

CREATE TRIGGER cleanup_dlq_orphans_insert AFTER INSERT ON cleanup_dlq
    REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION orphan_stripes_adjust();
CREATE TRIGGER cleanup_dlq_orphans_delete AFTER DELETE ON cleanup_dlq
    REFERENCING OLD TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION orphan_stripes_adjust();
CREATE TRIGGER cleanup_dlq_orphans_update AFTER UPDATE OF backend_name, size_bytes ON cleanup_dlq
    FOR EACH ROW EXECUTE FUNCTION orphan_stripes_move();
CREATE TRIGGER cleanup_dlq_orphans_truncate AFTER TRUNCATE ON cleanup_dlq
    FOR EACH STATEMENT EXECUTE FUNCTION orphan_stripes_after_truncate();

SELECT reconcile_orphan_stripes();

CREATE OR REPLACE VIEW backend_capacity AS
SELECT q.backend_name,
       q.bytes_limit,
       GREATEST(0, COALESCE(s.bytes_used, 0))::bigint AS bytes_used,
       GREATEST(0, COALESCE(o.orphan_bytes, 0))::bigint AS orphan_bytes,
       (COALESCE(m.inflight, 0) + COALESCE(p.inflight, 0))::bigint AS inflight_bytes,
       CASE WHEN q.bytes_limit = 0 THEN NULL
            ELSE (q.bytes_limit
                  - GREATEST(0, COALESCE(s.bytes_used, 0))
                  - GREATEST(0, COALESCE(o.orphan_bytes, 0))
                  - COALESCE(m.inflight, 0)
                  - COALESCE(p.inflight, 0))::bigint
       END AS available_bytes,
       COALESCE(st.flags, 0)::bigint AS flags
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

-- +goose Down
CREATE OR REPLACE VIEW backend_capacity AS
SELECT q.backend_name,
       q.bytes_limit,
       GREATEST(0, COALESCE(s.bytes_used, 0))::bigint AS bytes_used,
       COALESCE(o.orphan_bytes, 0)::bigint AS orphan_bytes,
       (COALESCE(m.inflight, 0) + COALESCE(p.inflight, 0))::bigint AS inflight_bytes,
       CASE WHEN q.bytes_limit = 0 THEN NULL
            ELSE (q.bytes_limit
                  - GREATEST(0, COALESCE(s.bytes_used, 0))
                  - COALESCE(o.orphan_bytes, 0)
                  - COALESCE(m.inflight, 0)
                  - COALESCE(p.inflight, 0))::bigint
       END AS available_bytes,
       COALESCE(st.flags, 0)::bigint AS flags
FROM backend_quotas q
LEFT JOIN (
    SELECT backend_name, SUM(bytes_used) AS bytes_used
    FROM backend_quota_stripes
    GROUP BY backend_name
) s ON s.backend_name = q.backend_name
LEFT JOIN (
    SELECT backend_name, SUM(size_bytes) AS orphan_bytes
    FROM (
        SELECT backend_name, size_bytes FROM cleanup_queue
        UNION ALL
        SELECT backend_name, size_bytes FROM cleanup_dlq
    ) queued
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

-- Each function goes with CASCADE, which drops the triggers that call it.
DROP FUNCTION orphan_stripes_after_truncate() CASCADE;
DROP FUNCTION orphan_stripes_move() CASCADE;
DROP FUNCTION orphan_stripes_adjust() CASCADE;
DROP FUNCTION reconcile_orphan_stripes();
DROP TABLE backend_orphan_stripes;
