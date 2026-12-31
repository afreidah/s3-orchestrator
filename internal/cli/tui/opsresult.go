// -------------------------------------------------------------------------------
// TUI - One-Shot Action Results
//
// Author: Alex Freidah
//
// The admin actions that finish in a single round trip answer with one JSON
// summary. Each is decoded into the adminapi type its endpoint declares and
// reported in the operation's own words, so the ops pane shows "moved 12
// objects" rather than the response fields spelled back as key=value pairs.
// The long-running actions stream their own progress and do not come through
// here.
// -------------------------------------------------------------------------------

package tui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/afreidah/s3-orchestrator/internal/util/humanize"

	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminapi"
	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminstream"
)

// -------------------------------------------------------------------------
// TYPES
// -------------------------------------------------------------------------

// opsResult is a decoded one-shot response that can account for itself:
// skipReason is why the pass did not run, or "" when it did, and describe
// states what it changed.
type opsResult interface {
	skipReason() string
	describe() string
}

// oneShotDecoder turns a non-streaming action's response body into the single
// terminal event the ops pane renders.
type oneShotDecoder func(io.Reader) (adminstream.Event, error)

// decodeOneShot decodes a response into T and renders it as one result event,
// so a one-shot action displays exactly as a streamed one's final event does.
func decodeOneShot[T opsResult](r io.Reader) (adminstream.Event, error) {
	var res T
	if err := json.NewDecoder(r).Decode(&res); err != nil {
		return adminstream.Event{}, err
	}
	if reason := res.skipReason(); reason != "" {
		return adminstream.Event{
			Kind:    adminstream.KindResult,
			Outcome: adminstream.OutcomeSkipped,
			Message: reason,
		}, nil
	}
	return adminstream.Event{
		Kind:    adminstream.KindResult,
		Outcome: adminstream.OutcomeOK,
		Message: res.describe(),
	}, nil
}

// usageReconcileResult reports the corrections applied to the per-backend usage
// counters.
type usageReconcileResult struct {
	adminapi.UsageReconcileResponse
}

// -------------------------------------------------------------------------
// INTERNALS
// -------------------------------------------------------------------------

func (r usageReconcileResult) skipReason() string { return skippedBecause(r.Status) }

func (r usageReconcileResult) describe() string {
	if len(r.Adjustments) == 0 {
		return "counters already accurate"
	}
	names := slices.Sorted(maps.Keys(r.Adjustments))

	deltas := make([]string, 0, len(names))
	for _, name := range names {
		deltas = append(deltas, name+" "+signedSize(r.Adjustments[name]))
	}
	return fmt.Sprintf("corrected %s: %s",
		humanize.Count(int64(len(names)), "backend", "backends"), strings.Join(deltas, ", "))
}

// cacheFlushResult reports how much of the object data cache a flush dropped.
type cacheFlushResult struct {
	adminapi.CacheInvalidateResponse
}

func (r cacheFlushResult) skipReason() string { return skippedBecause(r.Status) }

func (r cacheFlushResult) describe() string {
	if r.EntriesDropped == 0 {
		return "cache was already empty"
	}
	return "dropped " + humanize.Count(int64(r.EntriesDropped), "cache entry", "cache entries")
}

// cacheInvalidateKeyResult reports one key dropped from the cache. The cache
// treats an unknown key as a no-op, so the answer names the key rather than
// claiming a count it cannot know.
type cacheInvalidateKeyResult struct {
	adminapi.CacheInvalidateKeyResponse
}

func (r cacheInvalidateKeyResult) skipReason() string { return skippedBecause(r.Status) }

func (r cacheInvalidateKeyResult) describe() string { return "invalidated " + r.Key }

// usageFlushResult reports that the buffered usage counters reached the
// database. The endpoint answers with a status alone, so there is no count to
// report back.
type usageFlushResult struct {
	adminapi.UsageFlushResponse
}

func (r usageFlushResult) skipReason() string { return skippedBecause(r.Status) }

func (r usageFlushResult) describe() string { return "counters flushed to the database" }

// The encryption and compression passes have no one-shot result type here: all
// four stream their progress, so the TUI renders the step events and the
// terminal summary the server sends rather than decoding a final JSON body.

// replicationRebuildResult reports how many keys a rebuild of the replication
// queue found off their factor, and how many virtual buckets set their own.
type replicationRebuildResult struct {
	adminapi.ReplicationRebuildResponse
}

func (r replicationRebuildResult) skipReason() string {
	if skippedBecause(r.Status) == "" {
		return ""
	}
	return cmp.Or(r.Reason, r.Status)
}

func (r replicationRebuildResult) describe() string {
	text := fmt.Sprintf("queued %s off factor %d", humanize.Count(r.Queued, "key", "keys"), r.Factor)
	if n := len(r.BucketFactors); n > 0 {
		text += ", " + ownFactorsText(n)
	}
	return text
}

// requeueResult reports how many dead-lettered cleanups went back into the
// queue, and for which backend.
type requeueResult struct {
	adminapi.CleanupDLQRequeueResponse
}

func (r requeueResult) skipReason() string { return "" }

func (r requeueResult) describe() string {
	return fmt.Sprintf("requeued %s from %s",
		humanize.Count(r.Requeued, "row", "rows"), cmp.Or(r.Backend, "all backends"))
}

// retryCleanupResult reports how many rows the admin request made due.
// The cleanup worker attempts the deletes on a later pass.
type retryCleanupResult struct {
	adminapi.CleanupQueueRetryResponse
}

// skipReason returns an empty string because a successful request with
// no matching rows still ran and should display its zero count.
func (r retryCleanupResult) skipReason() string { return "" }

// describe summarizes the number of rows scheduled for retry and names
// the selected backend, falling back to all backends for an empty scope.
func (r retryCleanupResult) describe() string {
	return fmt.Sprintf("scheduled %s for retry on %s",
		humanize.Count(r.Retried, "row", "rows"), cmp.Or(r.Backend, "all backends"))
}

// skippedBecause reports why a pass did not run, or "" when it did. These
// responses carry no reason field, so the status is the whole of the
// explanation the endpoint offers.
func skippedBecause(status string) string {
	if status == adminstream.OutcomeSkipped {
		return status
	}
	return ""
}

// signedSize renders a byte delta with an explicit sign, so a correction reads
// as a direction and not just a magnitude.
func signedSize(delta int64) string {
	if delta < 0 {
		return humanize.Bytes(delta) // the formatter carries the minus sign
	}
	return "+" + humanize.Bytes(delta)
}
