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
	"net/url"

	"github.com/afreidah/s3-orchestrator/internal/cli/adminclient"
	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminapi"
	"github.com/afreidah/s3-orchestrator/internal/util/humanize"
)

var cleanupQueueVerbs = []verb{
	{"retry", "Make queued cleanups due immediately", cleanupQueueRetry},
}

func cmdCleanupQueue(args []string, c *client) int {
	if len(args) == 0 {
		return c.get(adminapi.PathCleanupQueue, nil)
	}
	return nounCommand("cleanup-queue", cleanupQueueVerbs)(args, c)
}

func cleanupQueueRetry(args []string, c *client) int {
	fs := c.flags("cleanup-queue retry")
	backend := fs.String(flagBackend, "", "Scope to a single backend (default: all)")
	if !c.parse(fs, args) {
		return 1
	}

	if fs.NArg() != 0 {
		fmt.Fprintln(c.stderr, "cleanup-queue retry: use -backend NAME to select a backend")
		return 1
	}
	q := url.Values{}
	setIf(q, adminapi.ParamBackend, *backend)
	return c.post(
		adminclient.WithQuery(adminapi.PathCleanupQueueRetry, q),
		renderCleanupQueueRetry,
	)
}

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
