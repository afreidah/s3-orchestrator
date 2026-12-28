// -------------------------------------------------------------------------------
// Admin CLI - cleanup-queue
//
// Author: Alex Freidah
//
// Reports the pending-cleanup depth and a sample of pending items so an
// operator can spot stuck retries before they exhaust to the DLQ.
// `cleanup-queue retry` makes unclaimed rows due immediately without
// resetting their attempt counts. An optional -backend scopes the retry
// to a single backend.
// -------------------------------------------------------------------------------

package adminctl

import (
	"fmt"
	"io"

	"github.com/afreidah/s3-orchestrator/internal/cli/adminclient"
	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminapi"
	"github.com/afreidah/s3-orchestrator/internal/util/humanize"
)

// cleanupQueueVerbs lists the actions available under cleanup-queue.
// The command without a verb still displays the queue.
var cleanupQueueVerbs = []verb{
	{"retry", "Make queued cleanups due immediately", cleanupQueueRetry},
}

// cmdCleanupQueue implements `s3-orchestrator admin cleanup-queue`.
// It shows pending cleanups by default or dispatches the requested verb.
func cmdCleanupQueue(args []string, c *client) int {
	if len(args) == 0 {
		return c.get(adminapi.PathCleanupQueue, nil)
	}
	return nounCommand("cleanup-queue", cleanupQueueVerbs)(args, c)
}

// cleanupQueueRetry makes unclaimed rows in backoff due immediately.
// Without -backend the request covers all backends.
func cleanupQueueRetry(args []string, c *client) int {
	q, ok := cleanupScope(args, c, "cleanup-queue retry")
	if !ok {
		return 1
	}
	return c.post(
		adminclient.WithQuery(adminapi.PathCleanupQueueRetry, q),
		renderCleanupQueueRetry,
	)
}

// renderCleanupQueueRetry reports how many rows were scheduled for retry
// and whether the request targeted one backend or all backends.
var renderCleanupQueueRetry = typed(func(
	w io.Writer, resp *adminapi.CleanupQueueRetryResponse,
) error {
	scope := "all backends"
	if resp.Backend != "" {
		scope = "backend " + resp.Backend
	}

	_, err := fmt.Fprintf(w, "Scheduled %s for retry on %s.\n",
		humanize.Count(resp.Retried, "cleanup row", "cleanup rows"),
		scope,
	)
	return err
})
