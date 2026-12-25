// -------------------------------------------------------------------------------
// Admin CLI - Cleanup Queue Retry Tests
//
// Author: Alex Freidah
//
// Checks the retry request and row count for one backend and all backends.
// A positional backend name must fail before the CLI sends a global retry.
// -------------------------------------------------------------------------------

package adminctl

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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

func TestCleanupQueueRetryRejectsPositionalBackend(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("invalid scope must not trigger a global retry")
	}))
	defer srv.Close()
	var stdout, stderr bytes.Buffer
	if code := Command("cleanup-queue", []string{"retry", "b2"}, srv.URL, testCreds, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "-backend") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
}
