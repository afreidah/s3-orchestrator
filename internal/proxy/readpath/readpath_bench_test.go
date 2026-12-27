// -------------------------------------------------------------------------------
// Read Failover Benchmarks
//
// Author: lazymememe
//
// Compares read failover with default and configured backend costs.
// An in-memory probe isolates replica selection from backend network I/O.
//
// -------------------------------------------------------------------------------

package readpath

import (
	"context"
	"testing"

	"github.com/afreidah/s3-orchestrator/internal/backend"
	"github.com/afreidah/s3-orchestrator/internal/s3op"
	"github.com/afreidah/s3-orchestrator/internal/store/core"
)

func BenchmarkRead(b *testing.B) {
	cases := []struct {
		name  string
		costs map[string]int
	}{
		{name: "default"},
		{name: "weighted", costs: map[string]int{"a": 90, "b": 10}},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			f, _ := newReadTestFailover(true)
			f.d.ReadCosts = tc.costs

			ctx := context.Background()
			locations := []core.ObjectLocation{
				{ObjectKey: readTestKey, BackendName: "a"},
				{ObjectKey: readTestKey, BackendName: "b"},
			}
			probe := func(_ context.Context, _ string, _ *core.ObjectLocation, _ backend.ObjectBackend) (ProbeResult[struct{}], error) {
				return ProbeResult[struct{}]{Size: 1, Cleanup: NoopCleanup}, nil
			}

			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := f.Read(ctx, s3op.GetObject, readTestKey, locations, nil, probe); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
