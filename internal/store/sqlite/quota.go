// -------------------------------------------------------------------------------
// SQLite Quota and Usage - Backend Space Management and Usage Tracking
//
// Author: Alex Freidah
//
// Implements the SQLite quota and usage bindings: per-backend limits, the
// capacity snapshot, the usage drift reconcile, the ledger figures, and the
// usage flush and its reads.
// -------------------------------------------------------------------------------

package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/config"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

// -------------------------------------------------------------------------
// QUOTA ADMIN AND STATS
// -------------------------------------------------------------------------

// SyncQuotaLimits ensures the backend_quotas table has entries for all configured
// backends with their quota limits. Creates new entries or updates existing limits.
func (s *Store) SyncQuotaLimits(ctx context.Context, backends []config.BackendConfig) error {
	return s.withTx(ctx, func(a *sqliteTxAdapter) error {
		now := now()
		for i := range backends {
			if err := a.exec(ctx, "failed to sync quota for backend "+backends[i].Name, `
				INSERT INTO backend_quotas (backend_name, bytes_limit, updated_at)
				VALUES (?, ?, ?)
				ON CONFLICT (backend_name) DO UPDATE SET
					bytes_limit = excluded.bytes_limit,
					updated_at = excluded.updated_at`,
				backends[i].Name, backends[i].QuotaBytes, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetQuotaStats returns each backend's ceiling and the byte totals a write is
// judged against, keyed by backend. The figures come from backend_capacity,
// the same view admission tests against.
func (s *Store) GetQuotaStats(ctx context.Context) (map[string]core.QuotaStat, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT backend_name, bytes_limit, bytes_used, orphan_bytes, inflight_bytes
		FROM backend_capacity`)
	if err != nil {
		return nil, fmt.Errorf("failed to query quota stats: %w", err)
	}
	return collectMap(rows, "quota stats", func(rows *sql.Rows) (string, core.QuotaStat, error) {
		var qs core.QuotaStat
		if err := rows.Scan(&qs.BackendName, &qs.BytesLimit, &qs.BytesUsed, &qs.OrphanBytes, &qs.InflightBytes); err != nil {
			return "", core.QuotaStat{}, fmt.Errorf("failed to scan quota stat: %w", err)
		}
		return qs.BackendName, qs, nil
	})
}

// reconcileOrphanStripes adds each backend's difference between its cleanup
// rows and its orphan stripes to stripe zero, repairing any change the triggers
// on the cleanup tables did not see.
const reconcileOrphanStripes = `
	INSERT INTO backend_orphan_stripes (backend_name, stripe_id, bytes)
	SELECT q.backend_name, 0, COALESCE(r.bytes, 0) - COALESCE(s.bytes, 0)
	FROM backend_quotas q
	LEFT JOIN (
		SELECT backend_name, SUM(size_bytes) AS bytes
		FROM (
			SELECT backend_name, size_bytes FROM cleanup_queue
			UNION ALL
			SELECT backend_name, size_bytes FROM cleanup_dlq
		)
		GROUP BY backend_name
	) r ON r.backend_name = q.backend_name
	LEFT JOIN (
		SELECT backend_name, SUM(bytes) AS bytes
		FROM backend_orphan_stripes
		GROUP BY backend_name
	) s ON s.backend_name = q.backend_name
	WHERE COALESCE(r.bytes, 0) <> COALESCE(s.bytes, 0)
	ON CONFLICT (backend_name, stripe_id) DO UPDATE SET bytes = bytes + excluded.bytes`

// ReconcileUsage brings each backend's orphan total to its cleanup rows and
// every counter to what the ledger's copies hold, by backend, stored form and
// managed flag, and returns each drifted backend with the stored bytes applied
// to it. The differences are added to stripe zero rather than written over the
// counters, and the reads and the writes share one transaction, which SQLite
// serializes against every other write. A group with no copies left is brought
// to zero.
func (s *Store) ReconcileUsage(ctx context.Context) (map[string]int64, error) {
	return withTxVal(ctx, s, func(a *sqliteTxAdapter) (map[string]int64, error) {
		if _, err := a.q.ExecContext(ctx, reconcileOrphanStripes); err != nil {
			return nil, fmt.Errorf("reconcile orphan bytes: %w", err)
		}
		rows, err := a.q.QueryContext(ctx, `
			WITH ledger AS (
				SELECT backend_name, form, managed, COUNT(*) AS copies, SUM(size_bytes) AS stored_bytes,
				       SUM(object_size) AS object_bytes, SUM(last_scrubbed_at IS NULL) AS never_scrubbed
				FROM object_locations
				GROUP BY backend_name, form, managed
			),
			counted AS (
				SELECT backend_name, form, managed, SUM(copies) AS copies, SUM(bytes_used) AS stored_bytes,
				       SUM(object_bytes) AS object_bytes, SUM(never_scrubbed) AS never_scrubbed
				FROM backend_quota_stripes
				GROUP BY backend_name, form, managed
			),
			drift AS (
				SELECT COALESCE(l.backend_name, c.backend_name) AS backend_name,
				       COALESCE(l.form, c.form) AS form, COALESCE(l.managed, c.managed) AS managed,
				       COALESCE(l.copies, 0) - COALESCE(c.copies, 0) AS copies,
				       COALESCE(l.stored_bytes, 0) - COALESCE(c.stored_bytes, 0) AS stored_bytes,
				       COALESCE(l.object_bytes, 0) - COALESCE(c.object_bytes, 0) AS object_bytes,
				       COALESCE(l.never_scrubbed, 0) - COALESCE(c.never_scrubbed, 0) AS never_scrubbed
				FROM ledger l
				FULL JOIN counted c ON c.backend_name = l.backend_name AND c.form = l.form AND c.managed = l.managed
			)
			SELECT backend_name, form, managed, copies, stored_bytes, object_bytes, never_scrubbed
			FROM drift
			WHERE backend_name IN (SELECT backend_name FROM backend_quotas)
			  AND (copies <> 0 OR stored_bytes <> 0 OR object_bytes <> 0 OR never_scrubbed <> 0)`)
		if err != nil {
			return nil, fmt.Errorf("read ledger drift: %w", err)
		}
		groups, err := collectRows(rows, "ledger drift", scanLedgerGroup)
		if err != nil {
			return nil, err
		}
		charges := make([]core.StripeCharge, len(groups))
		drift := make(map[string]int64)
		for i, g := range groups {
			charges[i] = core.StripeCharge{LedgerGroup: g}
			drift[g.Backend] += g.StoredBytes
		}
		if err := a.AdjustQuotaStripes(ctx, charges...); err != nil {
			return nil, err
		}
		return drift, nil
	})
}

// LedgerStats returns every per-backend ledger figure from the ledger's
// counters summed by backend, stored form and managed flag, folded by core. A
// group whose copies sum to zero holds nothing and is left out.
func (s *Store) LedgerStats(ctx context.Context) (core.LedgerStats, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT backend_name, form, managed, SUM(copies), SUM(bytes_used), SUM(object_bytes), SUM(never_scrubbed)
		FROM backend_quota_stripes
		GROUP BY backend_name, form, managed
		HAVING SUM(copies) <> 0`)
	if err != nil {
		return nil, fmt.Errorf("failed to query ledger stats: %w", err)
	}
	groups, err := collectRows(rows, "ledger stats", scanLedgerGroup)
	if err != nil {
		return nil, err
	}
	return core.FoldLedger(groups), nil
}

// scanLedgerGroup reads one ledger group: its backend, form and managed flag,
// then its copies, stored bytes, object bytes and never-scrubbed copies.
func scanLedgerGroup(rows *sql.Rows) (core.LedgerGroup, error) {
	var g core.LedgerGroup
	if err := rows.Scan(&g.Backend, &g.Form, &g.Managed, &g.Copies, &g.StoredBytes,
		&g.ObjectBytes, &g.NeverScrubbed); err != nil {
		return core.LedgerGroup{}, fmt.Errorf("scan ledger group: %w", err)
	}
	return g, nil
}

// -------------------------------------------------------------------------
// USAGE DELTAS
// -------------------------------------------------------------------------

// ApplyUsageBatch adds each workload's totals and pools in a batch to its
// buckets' rows in one transaction, then drops the backend's buckets older
// than core.UsageRetention. A batch with an ID records it first, and one
// already recorded is left alone; see core.UsageFlusher.
func (s *Store) ApplyUsageBatch(ctx context.Context, b *core.UsageBatch) error {
	return s.withTx(ctx, func(a *sqliteTxAdapter) error {
		if fresh, err := recordUsageFlush(ctx, a, b.ID); err != nil || !fresh {
			return err
		}
		if err := b.Each(func(bucket time.Time, workload string, u *core.Usage) error {
			return applyWorkloadUsage(ctx, a, b.Backend, formatTime(bucket), workload, u)
		}); err != nil {
			return err
		}
		return pruneUsageBuckets(ctx, a, b.Backend)
	})
}

// pruneUsageBuckets drops one backend's buckets older than the retention
// window, inside the flush's transaction.
func pruneUsageBuckets(ctx context.Context, a *sqliteTxAdapter, backend string) error {
	cutoff := formatTime(time.Now().Add(-core.UsageRetention))
	if err := a.exec(ctx, "prune backend_usage",
		`DELETE FROM backend_usage WHERE backend_name = ? AND bucket_start < ?`, backend, cutoff); err != nil {
		return err
	}
	return a.exec(ctx, "prune backend_request_usage",
		`DELETE FROM backend_request_usage WHERE backend_name = ? AND bucket_start < ?`, backend, cutoff)
}

// applyWorkloadUsage adds one workload's totals and pools to its bucket's
// rows, inside the batch's transaction.
func applyWorkloadUsage(ctx context.Context, a *sqliteTxAdapter, backend, bucket, workload string, u *core.Usage) error {
	now := now()
	if err := a.exec(ctx, "failed to flush usage deltas", `
		INSERT INTO backend_usage (backend_name, bucket_start, workload, api_requests, egress_bytes, ingress_bytes, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (backend_name, bucket_start, workload) DO UPDATE SET
			api_requests  = backend_usage.api_requests  + excluded.api_requests,
			egress_bytes  = backend_usage.egress_bytes  + excluded.egress_bytes,
			ingress_bytes = backend_usage.ingress_bytes + excluded.ingress_bytes,
			updated_at    = excluded.updated_at`,
		backend, bucket, workload, u.APIRequests, u.EgressBytes, u.IngressBytes, now); err != nil {
		return err
	}
	for pool, requests := range u.Pools {
		if requests == 0 {
			continue
		}
		if err := a.exec(ctx, "failed to flush pool deltas", `
			INSERT INTO backend_request_usage (backend_name, bucket_start, workload, pool, requests, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (backend_name, bucket_start, workload, pool) DO UPDATE SET
				requests   = backend_request_usage.requests + excluded.requests,
				updated_at = excluded.updated_at`,
			backend, bucket, workload, pool, requests, now); err != nil {
			return err
		}
	}
	return nil
}

// recordUsageFlush records a shared batch's id and prunes old ones, reporting
// whether the batch is new and should be applied. A batch with no id is
// always new.
func recordUsageFlush(ctx context.Context, a *sqliteTxAdapter, id string) (bool, error) {
	if id == "" {
		return true, nil
	}
	fresh, err := a.execChanged(ctx, "record usage flush", `
		INSERT INTO usage_flushes (flush_id, applied_at) VALUES (?, ?)
		ON CONFLICT (flush_id) DO NOTHING`, id, now())
	if err != nil || !fresh {
		return false, err
	}
	if err := a.exec(ctx, "prune usage flushes", `DELETE FROM usage_flushes WHERE applied_at < ?`,
		formatTime(time.Now().Add(-core.UsageFlushRetention))); err != nil {
		return false, err
	}
	return true, nil
}

// GetUsageSince sums each backend's buckets from its own start onward, by
// workload, from one query: each workload's summed totals joined to its pool
// sums, so a workload with pools repeats its totals. See core.UsageReader.
func (s *Store) GetUsageSince(ctx context.Context, starts map[string]time.Time) (map[string]core.WorkloadUsage, error) {
	usage := make(map[string]core.WorkloadUsage)
	if len(starts) == 0 {
		return usage, nil
	}
	values := make([]string, 0, len(starts))
	args := make([]any, 0, 2*len(starts))
	for backend, start := range starts {
		values = append(values, "(?, ?)")
		args = append(args, backend, formatTime(start))
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH win(backend_name, start) AS (VALUES `+strings.Join(values, ", ")+`),
		totals AS (
			SELECT u.backend_name, u.workload, SUM(u.api_requests) AS api_requests,
			       SUM(u.egress_bytes) AS egress_bytes, SUM(u.ingress_bytes) AS ingress_bytes
			FROM backend_usage u
			JOIN win ON win.backend_name = u.backend_name AND u.bucket_start >= win.start
			GROUP BY u.backend_name, u.workload
		),
		pools AS (
			SELECT p.backend_name, p.workload, p.pool, SUM(p.requests) AS requests
			FROM backend_request_usage p
			JOIN win ON win.backend_name = p.backend_name AND p.bucket_start >= win.start
			GROUP BY p.backend_name, p.workload, p.pool
		)
		SELECT t.backend_name, t.workload, t.api_requests, t.egress_bytes, t.ingress_bytes, p.pool, p.requests
		FROM totals t
		LEFT JOIN pools p ON p.backend_name = t.backend_name AND p.workload = t.workload`, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query usage: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			name, workload string
			stat           core.UsageStat
			pool           *string
			requests       *int64
		)
		if err := rows.Scan(&name, &workload, &stat.APIRequests, &stat.EgressBytes, &stat.IngressBytes, &pool, &requests); err != nil {
			return nil, fmt.Errorf("failed to scan usage: %w", err)
		}
		core.AddUsageRow(usage, name, workload, stat, pool, requests)
	}
	return usage, rows.Err()
}
