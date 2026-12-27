// -------------------------------------------------------------------------------
// Read Failover - Per-Key Backend Failover and Degraded-Mode Broadcast
//
// Author: Alex Freidah
//
// Orchestrates the read protocol on behalf of object.Manager:
//   - happy path: take the object_locations rows the caller looked up and
//     try lower-cost copies first within each pressure group until one
//     succeeds. Backends under pressure are tried last.
//   - DB-unavailable path: fall back to a broadcast over every configured
//     backend (sequential or parallel per configuration), remembering the
//     winner in the in-memory location cache for the next degraded read.
//
// The caller supplies a Probe callback that knows how to perform the
// actual backend operation (HeadObject, GetObject, integrity-wrapped GET,
// ...) and how to release any per-attempt timeout. Failover does not
// care what the operation is, only that the probe returns a size for
// observability and a cleanup func to release the winner's resources.
//
// All observability (span creation, failover attribute, broadcast
// attribute, metric emission) lives here so consumers do not have to
// reproduce the per-operation telemetry shape at every call site.
// -------------------------------------------------------------------------------

package readpath

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/observe"
	"github.com/afreidah/s3-orchestrator/internal/observe/logfmt"
	"github.com/afreidah/s3-orchestrator/internal/observe/telemetry"
	"github.com/afreidah/s3-orchestrator/internal/proxy/accounting"
	"github.com/afreidah/s3-orchestrator/internal/s3op"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
	"github.com/afreidah/s3-orchestrator/internal/util/must"
)

// spanPrefix is prepended to every OpenTelemetry span name the
// Failover creates so traces clearly distinguish the manager layer
// ("Manager GetObject") from the backend layer ("Backend GetObject")
// in the same end-to-end trace. Matches the prefix used by other proxy
// subsystems for consistency at the operator's filter level.
const spanPrefix = "Manager "

// ErrUsageLimitSkip is the sentinel a Probe returns when it declined to
// attempt a backend purely because its usage limit would be exceeded.
// Failover counts these separately from genuine failures so the final
// "all backends declined for usage limits" outcome can be reported as
// core.ErrUsageLimitExceeded rather than as the last underlying error.
var ErrUsageLimitSkip = errors.New("backend skipped: usage limits exceeded")

// ProbeResult is the outcome of one successful backend probe. Value flows back
// to the caller when the probe wins. Cleanup releases a losing result's
// resources, such as a discarded GET body, and is never invoked on the winner,
// whose Value owns its own lifecycle.
type ProbeResult[T any] struct {
	Value   T
	Size    int64
	Cleanup func()
}

// Probe is the per-backend callback the caller provides. loc is the matching
// location row, or nil in degraded-mode broadcasts; beName is always set.
//
// The callback owns its timeout context: it releases it on error, and on
// success hands it to Value (a GET ties the cancel to the body's Close; a HEAD
// releases it before returning). A losing result is released via
// ProbeResult.Cleanup.
type Probe[T any] func(ctx context.Context, beName string, loc *core.ObjectLocation, b backend.ObjectBackend) (ProbeResult[T], error)

// NoopCleanup is the ProbeResult.Cleanup a Probe returns when a losing result
// holds nothing to release - e.g. a HEAD, which carries no body and has already
// cancelled its own timeout before returning.
func NoopCleanup() {
	// meant to be a noop function
}

// Failover orchestrates per-key read failover across backends, with the
// broadcaster as the degraded-mode fan-out used only on a DB outage. One
// instance per object.Manager; safe for concurrent reads.
type Failover struct {
	d           FailoverDeps
	broadcaster *Broadcaster
	log         *slog.Logger
}

// FailoverDeps groups the read-failover constructor parameters. The three
// degraded-mode flags are named fields so call sites can't transpose them.
// BackendTimeout bounds the loser-drain goroutine, and zero takes a safe
// default.
type FailoverDeps struct {
	Core                         ReadRuntime
	Cache                        LocationCache
	ParallelBroadcast            bool
	DegradedBroadcastParallelism int
	DegradedReadsEnabled         bool
	BackendTimeout               time.Duration
	ReadCosts                    map[string]int
}

// New constructs a Failover. When DegradedReadsEnabled is false, a DB
// outage surfaces as ErrServiceUnavailable instead of broadcasting.
func New(d *FailoverDeps) *Failover {
	must.NotNil("d", d)
	must.NotNil("d.Core", d.Core)
	must.NotNil("d.Cache", d.Cache)
	return &Failover{
		d:   *d,
		log: logfmt.Logger("readpath"),
		broadcaster: &Broadcaster{
			core:         d.Core,
			cache:        d.Cache,
			parallel:     d.ParallelBroadcast,
			parallelism:  d.DegradedBroadcastParallelism,
			drainTimeout: drainTimeoutOrDefault(d.BackendTimeout),
		},
	}
}

// -------------------------------------------------------------------------
// READ FAILOVER
// -------------------------------------------------------------------------

// readOp bundles the per-read context shared by the failover and broadcast
// helpers.
type readOp struct {
	operation s3op.Operation
	key       string
	start     time.Time
	span      trace.Span
}

// won settles the read on the backend that answered: the operation metric,
// the winner and its size on the span, and an Ok status. Each path adds only
// the attributes that tell it apart.
func (op readOp) won(rt ReadRuntime, name string, size int64) {
	rt.Acct().Operation(op.operation, name, op.start, nil)
	op.span.SetAttributes(telemetry.AttrBackendName.String(name), telemetry.AttrObjectSize.Int64(size))
	op.span.SetStatus(codes.Ok, "")
}

// Read runs the read-with-failover protocol over the caller's location lookup:
// it starts the span and tries each backend in turn, with lower read costs
// first within each pressure group. Backends under pressure are tried last.
// When a nonzero read cost is configured, draining backends are skipped.
// On core.ErrDBUnavailable it delegates to the broadcaster unless degraded
// reads are disabled. Returns the winning backend name and any error.
func (f *Failover) Read[T any](ctx context.Context, operation s3op.Operation, key string, locations []core.ObjectLocation, err error, probe Probe[T]) (T, string, error) {
	var zero T
	start := time.Now()

	ctx, span := telemetry.StartSpan(ctx, spanPrefix+operation.String(),
		telemetry.AttrObjectKey.String(key),
	)
	defer span.End()
	op := readOp{operation: operation, key: key, start: start, span: span}

	if err != nil {
		if errors.Is(err, core.ErrObjectNotFound) {
			observe.MarkSpanError(span, "object not found")
			return zero, "", err
		}
		if errors.Is(err, core.ErrDBUnavailable) {
			span.SetAttributes(telemetry.AttrDegradedMode.Bool(true))
			telemetry.DegradedReadsTotal.WithLabelValues(operation.String()).Inc()
			if !f.d.DegradedReadsEnabled {
				observe.MarkSpanError(span, "degraded reads disabled by operator")
				return zero, "", core.ErrServiceUnavailable
			}
			return f.broadcaster.broadcastRead(ctx, op, probe)
		}
		observe.RecordSpanError(span, err)
		return zero, "", fmt.Errorf("failed to find object location: %w", err)
	}
	if len(f.d.ReadCosts) > 0 {
		eligible := f.locationsOutsideDrain(locations)
		if len(eligible) == 0 && len(locations) > 0 {
			observe.MarkSpanError(span, "all copies are on draining backends")
			return zero, "", core.ErrServiceUnavailable
		}
		locations = eligible
	}
	ordered := orderByReadCost(locations, f.d.ReadCosts)
	ordered = accounting.PressuredLast(f.d.Core.Acct(), ordered, locationBackend)

	return f.tryEachLocation(ctx, op, ordered, probe)
}

// locationBackend names the backend a location row is on. PressuredLast hands
// each row by value, which is why this takes the copy whole.
var locationBackend = func(loc core.ObjectLocation) string { return loc.BackendName }

// locationsOutsideDrain keeps the original slice until a copy must be skipped.
func (f *Failover) locationsOutsideDrain(locations []core.ObjectLocation) []core.ObjectLocation {
	var eligible []core.ObjectLocation
	for i := range locations {
		if f.d.Core.BackendFlags(locations[i].BackendName).Any(core.FlagDraining) {
			if eligible == nil {
				eligible = make([]core.ObjectLocation, i, len(locations)-1)
				copy(eligible, locations[:i])
			}
			continue
		}
		if eligible != nil {
			eligible = append(eligible, locations[i])
		}
	}
	if eligible == nil {
		return locations
	}
	return eligible
}

// orderByReadCost puts cheaper copies first and preserves the lookup order
// among equally priced copies.
func orderByReadCost(locations []core.ObjectLocation, costs map[string]int) []core.ObjectLocation {
	if len(locations) < 2 || len(costs) == 0 {
		return locations
	}

	ordered := slices.Clone(locations)
	slices.SortStableFunc(ordered, func(a, b core.ObjectLocation) int {
		return cmp.Compare(costs[a.BackendName], costs[b.BackendName])
	})
	return ordered
}

// tryEachLocation walks the resolved location list and runs the probe
// against each, returning on the first success. Records lastErr and a
// count of usage-limit skips so the failure-path return distinguishes
// "all backends declined for usage limits" from "all backends genuinely
// failed."
func (f *Failover) tryEachLocation[T any](ctx context.Context, op readOp, locations []core.ObjectLocation, probe Probe[T]) (T, string, error) {
	var zero T
	var lastErr error
	var limitSkips int
	for i := range locations {
		op.span.SetAttributes(telemetry.AttrBackendName.String(locations[i].BackendName))
		name := locations[i].BackendName

		be, err := f.d.Core.GetBackend(name)
		if err != nil {
			lastErr = err
			continue
		}

		res, err := probe(ctx, name, &locations[i], be)
		if err != nil {
			lastErr = err
			if errors.Is(err, ErrUsageLimitSkip) {
				limitSkips++
			}
			if i < len(locations)-1 {
				f.log.WarnContext(ctx, op.operation.String()+": copy failed, trying next",
					"key", op.key, "failed_backend", name, "error", err)
			}
			continue
		}

		// First success wins; it returns immediately, so there are no losers to
		// clean up here. The winner's Value owns its own lifecycle.
		if i > 0 {
			op.span.SetAttributes(telemetry.AttrFailover.Bool(true))
		}
		op.won(f.d.Core, name, res.Size)
		return res.Value, name, nil
	}

	return zero, "", failoverFailureResult(op.span, op.operation, locations, lastErr, limitSkips)
}

// failoverFailureResult finalises the span and chooses between the
// usage-limit-exceeded sentinel and the underlying lastErr based on
// whether every location declined for over-limit reasons.
func failoverFailureResult(span trace.Span, operation s3op.Operation, locations []core.ObjectLocation, lastErr error, limitSkips int) error {
	if limitSkips > 0 && limitSkips == len(locations) {
		telemetry.UsageLimitRejectionsTotal.WithLabelValues(operation.String(), "read").Inc()
		observe.MarkSpanError(span, "all copies over usage limit")
		return core.ErrUsageLimitExceeded
	}
	// No location was even attempted, so no probe error was recorded. The
	// store contract makes this unreachable, but a nil return here would read
	// as a successful zero-value response.
	if lastErr == nil {
		observe.MarkSpanError(span, "no copies to read from")
		return core.ErrObjectNotFound
	}
	observe.RecordSpanError(span, lastErr)
	return lastErr
}
