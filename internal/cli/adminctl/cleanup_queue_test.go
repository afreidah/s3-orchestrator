// -------------------------------------------------------------------------------
// Admin CLI - Cleanup Queue Retry Tests
//
// Author: Alex Freidah
//
// Checks the retry request and row count for one backend and all backends.
// Cleanup commands must reject positional backend names before sending a request.
// -------------------------------------------------------------------------------

package adminctl

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCleanupQueueRetry checks the request scope and the displayed row
// count for both single-backend and global retries.
func TestCleanupQueueRetry(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                  string
		args                  []string
		query, response, want string
	}{
		{"scoped", []string{"retry", "-backend", "b2"}, "backend=b2", `{"backend":"b2","retried":1}`, "Scheduled 1 cleanup row for retry on backend b2."},
		{"global", []string{"retry"}, "", `{"retried":0}`, "Scheduled 0 cleanup rows for retry on all backends."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/admin/api/cleanup-queue/retry" || r.URL.RawQuery != tc.query {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				_, _ = w.Write([]byte(tc.response))
			}))
			defer srv.Close()
			var stdout, stderr bytes.Buffer
			if code := Command("cleanup-queue", tc.args, srv.URL, testCreds, &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			if got := strings.TrimSpace(stdout.String()); got != tc.want {
				t.Errorf("output = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCleanupScopeRejectsPositionalBackend verifies that a bare backend
// name cannot accidentally trigger a request against every backend.
func TestCleanupScopeRejectsPositionalBackend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ noun, verb string }{
		{"cleanup-queue", "retry"},
		{"cleanup-dlq", "list"},
		{"cleanup-dlq", "requeue"},
	} {
		t.Run(tc.noun+" "+tc.verb, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			}))
			defer srv.Close()
			var stdout, stderr bytes.Buffer
			code := Command(tc.noun, []string{tc.verb, "b2"}, srv.URL, testCreds, &stdout, &stderr)
			if code == 0 || !strings.Contains(stderr.String(), "-backend") {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
		})
	}
}
