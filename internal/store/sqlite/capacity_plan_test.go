// -------------------------------------------------------------------------------
// Capacity Sum Plan Check
//
// Author: Alex Freidah
//
// backend_capacity sums size_bytes per backend over pending_objects on every
// admission check, from a covering index, and reads orphan bytes from
// backend_orphan_stripes rather than the cleanup rows. A plan that reads the
// table instead, or goes back to the cleanup rows, shows up nowhere else as a
// failure, only as a slower admission check on every write.
// -------------------------------------------------------------------------------

package sqlite

import (
	"context"
	"strings"
	"testing"
)

// TestBackendCapacity_ReadsIndexesAndStripes asserts the view's in-flight sum
// reads a covering index rather than the table, and that its orphan bytes come
// from the stripes without reading either cleanup table.
func TestBackendCapacity_ReadsIndexesAndStripes(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	ctx := context.Background()

	rows, err := s.db.QueryContext(ctx,
		`EXPLAIN QUERY PLAN SELECT orphan_bytes, inflight_bytes FROM backend_capacity WHERE backend_name = ?`, "b1")
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteString("\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read plan: %v", err)
	}

	const index = "idx_pending_objects_backend_storage_key"
	if !strings.Contains(plan.String(), "USING COVERING INDEX "+index) {
		t.Errorf("the in-flight sum does not run from %s alone; size_bytes is missing from it.\n%s", index, plan.String())
	}
	for _, table := range []string{"cleanup_queue", "cleanup_dlq"} {
		if strings.Contains(plan.String(), table) {
			t.Errorf("backend_capacity reads %s; orphan bytes come from backend_orphan_stripes.\n%s", table, plan.String())
		}
	}
}
