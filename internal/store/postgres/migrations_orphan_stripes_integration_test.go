// -------------------------------------------------------------------------------
// Postgres Orphan Stripes Migration Integration Test
//
// Author: Alex Freidah
//
// Upgrades a database whose backend_capacity summed the cleanup rows for
// orphan bytes: after the upgrade the stripes hold that sum and a TRUNCATE of
// a cleanup table is reconciled into them. Rolling back reads the rows again.
// -------------------------------------------------------------------------------

//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"
)

// rowSumSchemaVersion is the last schema whose backend_capacity summed the
// cleanup rows for orphan bytes.
const rowSumSchemaVersion = 52

// TestMigrations_OrphanStripesFilledFromCleanupRows verifies the upgrade fills
// the stripes from the queue and DLQ rows already present, that truncating the
// DLQ takes its bytes back off, and that a rollback drops the stripes and
// derives the bytes from the rows.
func TestMigrations_OrphanStripesFilledFromCleanupRows(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	s := freshDatabase(ctx, t)
	migrateTo(ctx, t, s.connStr, rowSumSchemaVersion)

	for _, stmt := range []string{
		`INSERT INTO backend_quotas (backend_name, bytes_limit) VALUES ($1, 1000)`,
		`INSERT INTO cleanup_queue (backend_name, object_key, storage_key, reason, size_bytes) VALUES ($1, 'k', 'k', 'r', 100), ($1, 'k', 'k2', 'r', 50)`,
		`INSERT INTO cleanup_dlq (original_id, backend_name, object_key, storage_key, reason, size_bytes, attempts, first_enqueued_at) VALUES (1, $1, 'k', 'k3', 'r', 25, 10, NOW())`,
	} {
		if _, err := s.pool.Exec(ctx, stmt, migrationBackend); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	migrateTo(ctx, t, s.connStr, ExpectedSchemaVersion)
	assertOrphanBytes(t, s, migrationBackend, 175)
	if _, err := s.pool.Exec(ctx, `TRUNCATE cleanup_dlq`); err != nil {
		t.Fatalf("truncate cleanup_dlq: %v", err)
	}
	assertOrphanBytes(t, s, migrationBackend, 150)

	migrateDownTo(ctx, t, s.connStr, rowSumSchemaVersion)
	assertOrphanBytes(t, s, migrationBackend, 150)
	var stripes *string
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('backend_orphan_stripes')::text`).Scan(&stripes); err != nil {
		t.Fatalf("look up backend_orphan_stripes: %v", err)
	}
	if stripes != nil {
		t.Errorf("backend_orphan_stripes still exists after the rollback")
	}
}
