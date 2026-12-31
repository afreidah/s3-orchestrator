// -------------------------------------------------------------------------------
// Cleanup Queue Retry Contract Tests
//
// Author: Alex Freidah
//
// Exercises the same retry and worker claim sequence in PostgreSQL and SQLite.
// Checks that retries preserve attempts, active claims and dead-letter rows.
// -------------------------------------------------------------------------------

package storetest

import (
	"testing"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

// CheckCleanupRetry verifies that manual retries make only unclaimed
// rows in backoff due immediately, preserving attempts, existing claims,
// overdue rows and dead-letter entries.
func CheckCleanupRetry(t *testing.T, s core.CleanupStore, enqueue func(backend, key string) core.CleanupItem) {
	t.Helper()
	ctx := t.Context()
	a := enqueue("backend-a", "retry-a")
	b := enqueue("backend-b", "retry-b")
	held := enqueue("backend-a", "held")
	dead := enqueue("backend-a", "dead")
	if ok, err := s.MoveCleanupToDLQ(ctx, &dead, "failed"); err != nil || !ok {
		t.Fatalf("move to DLQ: %v, %v", ok, err)
	}
	for _, item := range []core.CleanupItem{a, b} {
		if ok, err := s.RetryCleanupItem(ctx, &item, time.Hour, "offline"); err != nil || !ok {
			t.Fatalf("schedule backoff: %v, %v", ok, err)
		}
	}
	if items := claimDueCleanups(t, s); len(items) != 0 {
		t.Fatalf("claimed during backoff: %+v", items)
	}
	if n, err := s.RetryCleanupQueue(ctx, "missing"); err != nil || n != 0 {
		t.Fatalf("unknown backend: %d, %v", n, err)
	}
	checkRetryClaim(t, s, "backend-a", a.ID)
	// The first claim stays held while the global retry makes b due.
	checkRetryClaim(t, s, "", b.ID)

	overdue := enqueue("backend-a", "overdue")
	checkOverdueCleanup(t, s, &overdue)

	if ok, err := s.RetryCleanupItem(ctx, &held, time.Hour, "offline"); err != nil || !ok {
		t.Fatalf("original claim lost: %v, %v", ok, err)
	}
	if n, err := s.CleanupDLQDepth(ctx); err != nil || n != 1 {
		t.Fatalf("DLQ depth: %d, %v, want 1", n, err)
	}
}

// checkOverdueCleanup releases a row with a retry time in the past and
// verifies that a manual retry leaves it out of the updated row count.
func checkOverdueCleanup(t *testing.T, s core.CleanupStore, item *core.CleanupItem) {
	t.Helper()
	ctx := t.Context()
	if ok, err := s.RetryCleanupItem(ctx, item, -time.Hour, "offline"); err != nil || !ok {
		t.Fatalf("schedule overdue cleanup: %v, %v", ok, err)
	}
	if n, err := s.RetryCleanupQueue(ctx, item.BackendName); err != nil || n != 0 {
		t.Fatalf("retry overdue cleanup: %d, %v, want 0", n, err)
	}
}

// claimDueCleanups claims due rows as the worker would, using a grace
// cutoff that keeps the test's fresh claims out of the batch.
func claimDueCleanups(t *testing.T, s core.CleanupStore) []core.CleanupItem {
	t.Helper()
	items, err := s.ClaimPendingCleanups(t.Context(), 10, "worker", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return items
}

// checkRetryClaim verifies that a manual retry makes only the expected
// row claimable and preserves its previous attempt count.
func checkRetryClaim(t *testing.T, s core.CleanupStore, backend string, wantID int64) {
	t.Helper()
	if n, err := s.RetryCleanupQueue(t.Context(), backend); err != nil || n != 1 {
		t.Fatalf("retry %q: %d, %v, want one row", backend, n, err)
	}
	items := claimDueCleanups(t, s)
	if len(items) != 1 || items[0].ID != wantID || items[0].Attempts != 1 {
		t.Fatalf("retry %q: claimed %+v, want row %d with one attempt", backend, items, wantID)
	}
}
