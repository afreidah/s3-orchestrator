// -------------------------------------------------------------------------------
// TUI - Admin API Client Tests
//
// Author: Alex Freidah
//
// Exercises apiClient.ListObjects against an httptest server: the request shape
// (path, signature, query), a decoded success response, and the
// transport/decoding error paths.
// -------------------------------------------------------------------------------

package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/afreidah/s3-orchestrator/internal/cli/admintarget"
	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminapi"
	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminstream"
)

// testAccessKeyID is the access key these tests sign with. No server here
// verifies a signature, so it is only ever asserted on by name.
const testAccessKeyID = "AKIATUITEST"

// testTarget points the client at addr with the test keypair.
func testTarget(addr string) admintarget.Target {
	return admintarget.Target{Addr: addr, AccessKeyID: testAccessKeyID, SecretKey: "tui-test-secret"}
}

// TestAPIClient_ListObjects_Success asserts the request shape and decoded page.
func TestAPIClient_ListObjects_Success(t *testing.T) {
	t.Parallel()
	var gotPath, gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotQuery = r.URL.Path, r.Header.Get("Authorization"), r.URL.RawQuery
		_, _ = w.Write([]byte(`{"common_prefixes":["photos/"],"objects":[{"key":"a","size":7}],"truncated":true,"next":"a"}`))
	}))
	defer srv.Close()

	page, err := newAPIClient(testTarget(srv.URL)).ListObjects(context.Background(), "p/", "cont")
	if err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if gotPath != "/admin/api/objects" {
		t.Errorf("path = %q, want /admin/api/objects", gotPath)
	}
	if !strings.Contains(gotAuth, testAccessKeyID) {
		t.Errorf("Authorization = %q, want it to name %s", gotAuth, testAccessKeyID)
	}
	for _, want := range []string{"prefix=p%2F", "delimiter=%2F", "continuation=cont"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
	if len(page.CommonPrefixes) != 1 || page.CommonPrefixes[0] != "photos/" {
		t.Errorf("common_prefixes = %v", page.CommonPrefixes)
	}
	if len(page.Objects) != 1 || page.Objects[0].Key != "a" || page.Objects[0].Size != 7 {
		t.Errorf("objects = %+v", page.Objects)
	}
	if !page.Truncated || page.Next != "a" {
		t.Errorf("truncated = %v, next = %q", page.Truncated, page.Next)
	}
}

// TestAPIClient_ListObjects_OmitsEmptyContinuation asserts no continuation param
// is sent when the token is empty.
func TestAPIClient_ListObjects_OmitsEmptyContinuation(t *testing.T) {
	t.Parallel()
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	if _, err := newAPIClient(testTarget(srv.URL)).ListObjects(context.Background(), "", ""); err != nil {
		t.Fatalf("ListObjects: %v", err)
	}
	if strings.Contains(gotQuery, "continuation=") {
		t.Errorf("query %q should omit continuation", gotQuery)
	}
}

// TestAPIClient_GetObjectLocations_Success asserts the request shape and the
// decoded location ledger.
func TestAPIClient_GetObjectLocations_Success(t *testing.T) {
	t.Parallel()
	var gotPath, gotAuth, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotQuery = r.URL.Path, r.Header.Get("Authorization"), r.URL.RawQuery
		_, _ = w.Write([]byte(`{"key":"photos/a","locations":[{"backend":"b1","size_bytes":9,"encrypted":true,"key_id":"kid"}]}`))
	}))
	defer srv.Close()

	resp, err := newAPIClient(testTarget(srv.URL)).GetObjectLocations(context.Background(), "photos/a")
	if err != nil {
		t.Fatalf("GetObjectLocations: %v", err)
	}
	if gotPath != "/admin/api/object-locations" {
		t.Errorf("path = %q, want /admin/api/object-locations", gotPath)
	}
	if !strings.Contains(gotAuth, testAccessKeyID) {
		t.Errorf("Authorization = %q, want it to name %s", gotAuth, testAccessKeyID)
	}
	if !strings.Contains(gotQuery, "key=photos%2Fa") {
		t.Errorf("query %q missing key", gotQuery)
	}
	if resp.Key != "photos/a" || len(resp.Locations) != 1 {
		t.Fatalf("resp = %+v", resp)
	}
	if l := resp.Locations[0]; l.Backend != "b1" || l.SizeBytes != 9 || !l.Encrypted || l.KeyID != "kid" {
		t.Errorf("location = %+v", resp.Locations[0])
	}
}

// TestAPIClient_ScrubKey asserts the targeted scrub POSTs the key and decodes a
// verdict per copy.
func TestAPIClient_ScrubKey(t *testing.T) {
	t.Parallel()
	var gotPath, gotMethod, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod, gotQuery = r.URL.Path, r.Method, r.URL.RawQuery
		_, _ = w.Write([]byte(`{"key":"photos/a","copies":[{"backend":"b1","outcome":"verified"},{"backend":"b2","outcome":"mismatch","detail":"discarded"}]}`))
	}))
	defer srv.Close()

	resp, err := newAPIClient(testTarget(srv.URL)).ScrubKey(context.Background(), "photos/a")
	if err != nil {
		t.Fatalf("ScrubKey: %v", err)
	}
	if gotPath != "/admin/api/object-scrub" || gotMethod != http.MethodPost {
		t.Errorf("%s %s, want POST /admin/api/object-scrub", gotMethod, gotPath)
	}
	if !strings.Contains(gotQuery, "key=photos%2Fa") {
		t.Errorf("query %q missing key", gotQuery)
	}
	if len(resp.Copies) != 2 || resp.Copies[0].Outcome != adminapi.CopyVerified || resp.Copies[1].Outcome != adminapi.CopyMismatch {
		t.Errorf("copies = %+v", resp.Copies)
	}
}

// TestAPIClient_GetReplicationStatus_Success asserts the request shape and the
// decoded replication snapshot.
func TestAPIClient_GetReplicationStatus_Success(t *testing.T) {
	t.Parallel()
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"factor":2,"under_replicated":143,"over_replicated":12,"computed_at":"2026-07-21T14:03:22Z"}`))
	}))
	defer srv.Close()

	resp, err := newAPIClient(testTarget(srv.URL)).GetReplicationStatus(context.Background())
	if err != nil {
		t.Fatalf("GetReplicationStatus: %v", err)
	}
	if gotPath != "/admin/api/replication" {
		t.Errorf("path = %q, want /admin/api/replication", gotPath)
	}
	if !strings.Contains(gotAuth, testAccessKeyID) {
		t.Errorf("Authorization = %q, want it to name %s", gotAuth, testAccessKeyID)
	}
	if resp.Factor != 2 || resp.UnderReplicated != 143 || resp.OverReplicated != 12 {
		t.Errorf("resp = %+v", resp)
	}
}

// TestAPIClient_GetInstances_Success asserts the request path and that each
// instance's reload block decodes.
func TestAPIClient_GetInstances_Success(t *testing.T) {
	t.Parallel()
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"instances":[{"instance":{"id":"host-a1"},"reload":{"status":"full_success","generation":3}}]}`))
	}))
	defer srv.Close()

	resp, err := newAPIClient(testTarget(srv.URL)).GetInstances(context.Background())
	if err != nil {
		t.Fatalf("GetInstances: %v", err)
	}
	if gotPath != adminapi.PathInstances {
		t.Errorf("path = %q, want %s", gotPath, adminapi.PathInstances)
	}
	if len(resp.Instances) != 1 || resp.Instances[0].Instance.ID != "host-a1" ||
		resp.Instances[0].Reload.Status != adminapi.ReloadFullSuccess || *resp.Instances[0].Reload.Generation != 3 {
		t.Errorf("resp = %+v", resp)
	}
}

// TestAPIClient_ListObjects_ErrorStatus surfaces a >= 400 response as an error.
func TestAPIClient_ListObjects_ErrorStatus(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("denied"))
	}))
	defer srv.Close()

	_, err := newAPIClient(testTarget(srv.URL)).ListObjects(context.Background(), "", "")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want to mention 403", err)
	}
}

// TestAPIClient_ListObjects_BadJSON surfaces a decode failure as an error.
func TestAPIClient_ListObjects_BadJSON(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{not json"))
	}))
	defer srv.Close()

	if _, err := newAPIClient(testTarget(srv.URL)).ListObjects(context.Background(), "", ""); err == nil {
		t.Error("expected a decode error")
	}
}

// The two action shapes RunOp branches on: a long-running one that streams, and
// a short one that decodes a summary.
var (
	streamingTestAction = opsAction{method: http.MethodPost, path: "/admin/api/scrub"}
	oneShotTestAction   = opsAction{
		method: http.MethodPost,
		path:   "/admin/api/cache/flush",
		result: decodeOneShot[cacheFlushResult],
	}
)

// TestAPIClient_RunOp_Streaming asserts a streaming action opts into NDJSON and
// yields the server's events in order.
func TestAPIClient_RunOp_Streaming(t *testing.T) {
	t.Parallel()
	var gotMethod, gotPath, gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAccept = r.Method, r.URL.Path, r.Header.Get("Accept")
		_, _ = w.Write([]byte(`{"event":"start","op":"scrub"}` + "\n" + `{"event":"result","outcome":"ok","message":"12 checked"}` + "\n"))
	}))
	defer srv.Close()

	s, err := newAPIClient(testTarget(srv.URL)).RunOp(context.Background(), &streamingTestAction, opsRequest{path: streamingTestAction.path})
	if err != nil {
		t.Fatalf("RunOp: %v", err)
	}
	defer s.Close()
	if gotMethod != http.MethodPost || gotPath != "/admin/api/scrub" {
		t.Errorf("method=%s path=%q", gotMethod, gotPath)
	}
	if gotAccept != adminstream.ContentType {
		t.Errorf("Accept = %q, want %q", gotAccept, adminstream.ContentType)
	}
	first, _ := s.Next()
	if first.Kind != adminstream.KindStart || first.Op != "scrub" {
		t.Errorf("first event = %+v", first)
	}
	second, _ := s.Next()
	if second.Kind != adminstream.KindResult || second.Message != "12 checked" {
		t.Errorf("second event = %+v", second)
	}
	if _, err := s.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("end err = %v, want EOF", err)
	}
}

// TestAPIClient_RunOp_OneShot asserts a non-streaming action POSTs without the
// NDJSON opt-in and synthesizes a single terminal result from the JSON summary.
func TestAPIClient_RunOp_OneShot(t *testing.T) {
	t.Parallel()
	var gotAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAccept = r.Header.Get("Accept")
		_, _ = w.Write([]byte(`{"status":"flushed","entries_dropped":12}`))
	}))
	defer srv.Close()

	s, err := newAPIClient(testTarget(srv.URL)).RunOp(context.Background(), &oneShotTestAction, opsRequest{path: oneShotTestAction.path})
	if err != nil {
		t.Fatalf("RunOp: %v", err)
	}
	defer s.Close()
	if strings.Contains(gotAccept, adminstream.ContentType) {
		t.Errorf("one-shot should not opt into streaming; Accept=%q", gotAccept)
	}
	e, _ := s.Next()
	if e.Kind != adminstream.KindResult || e.Outcome != adminstream.OutcomeOK || e.Message != "dropped 12 cache entries" {
		t.Errorf("result event = %+v", e)
	}
	if _, err := s.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("end err = %v, want EOF", err)
	}
}

// TestAPIClient_RunOp_ErrorStatus surfaces a >= 400 response as an error.
func TestAPIClient_RunOp_ErrorStatus(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("denied"))
	}))
	defer srv.Close()

	if _, err := newAPIClient(testTarget(srv.URL)).RunOp(context.Background(), &streamingTestAction, opsRequest{path: streamingTestAction.path}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want to mention 403", err)
	}
}

// TestAPIClient_GetCacheStats_Success asserts the hit/miss counters decode, so
// the pane can compute a rate without scraping Prometheus.
func TestAPIClient_GetCacheStats_Success(t *testing.T) {
	t.Parallel()
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"entries":3,"size_bytes":2048,"max_bytes":4096,"hits":30,"misses":10}`))
	}))
	defer srv.Close()

	stats, err := newAPIClient(testTarget(srv.URL)).GetCacheStats(context.Background())
	if err != nil {
		t.Fatalf("GetCacheStats: %v", err)
	}
	if gotPath != "/admin/api/cache" {
		t.Errorf("path = %q, want /admin/api/cache", gotPath)
	}
	if stats.Entries != 3 || stats.SizeBytes != 2048 || stats.MaxBytes != 4096 || stats.Hits != 30 || stats.Misses != 10 {
		t.Errorf("stats = %+v", stats)
	}
}

// TestAPIClient_RunOp_CleanupActions checks that retry and requeue POSTs
// target the selected backend and display the returned counts, including zero.
func TestAPIClient_RunOp_CleanupActions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ path, body, message string }{
		{"/admin/api/cleanup-dlq/requeue", `{"backend":"b1","requeued":4}`, "requeued 4 rows from b1"},
		{"/admin/api/cleanup-queue/retry", `{"backend":"b1","retried":1}`, "scheduled 1 row for retry on b1"},
		{"/admin/api/cleanup-queue/retry", `{"backend":"b1","retried":0}`, "scheduled 0 rows for retry on b1"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			var gotMethod, gotPath, gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod, gotPath, gotQuery = r.Method, r.URL.Path, r.URL.RawQuery
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			a, ok := actionAt(backendActions(), tc.path)
			if !ok {
				t.Fatalf("no backend menu entry for %s", tc.path)
			}
			req := scopeToBackend(opsRequest{path: a.path}, "b1")
			events, err := newAPIClient(testTarget(srv.URL)).RunOp(context.Background(), a, req)
			if err != nil {
				t.Fatalf("RunOp: %v", err)
			}
			defer events.Close()

			if gotMethod != http.MethodPost || gotPath != tc.path || gotQuery != "backend=b1" {
				t.Errorf("request = %s %s?%s", gotMethod, gotPath, gotQuery)
			}
			e, err := events.Next()
			if err != nil || e.Kind != adminstream.KindResult || e.Message != tc.message {
				t.Errorf("event = %+v, %v; want the one result", e, err)
			}
		})
	}
}

// -------------------------------------------------------------------------
// PER-BACKEND ACTIONS
// -------------------------------------------------------------------------

// TestAPIClient_DrainVerbs asserts the three drain verbs all address the same
// per-backend path, so a start, a poll and a cancel cannot drift apart.
func TestAPIClient_DrainVerbs(t *testing.T) {
	t.Parallel()
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"backend":"minio-a","active":true,"objects_moved":4,"objects_remaining":6}`))
	}))
	defer srv.Close()
	client := newAPIClient(testTarget(srv.URL))

	if _, err := client.StartDrain(context.Background(), "minio-a"); err != nil {
		t.Fatalf("StartDrain: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/admin/api/backends/minio-a/drain" {
		t.Errorf("start = %s %s, want POST the drain path", gotMethod, gotPath)
	}

	progress, err := client.DrainProgress(context.Background(), "minio-a")
	if err != nil {
		t.Fatalf("DrainProgress: %v", err)
	}
	if gotMethod != http.MethodGet {
		t.Errorf("progress method = %s, want GET", gotMethod)
	}
	if !progress.Active || progress.ObjectsMoved != 4 || progress.ObjectsRemaining != 6 {
		t.Errorf("progress = %+v, want the served counts", progress)
	}

	if _, err := client.CancelDrain(context.Background(), "minio-a"); err != nil {
		t.Fatalf("CancelDrain: %v", err)
	}
	if gotMethod != http.MethodDelete {
		t.Errorf("cancel method = %s, want DELETE", gotMethod)
	}
}

// TestAPIClient_SetCordon_MethodAndPath asserts cordon posts and uncordon
// deletes the backend's cordon route.
func TestAPIClient_SetCordon_MethodAndPath(t *testing.T) {
	t.Parallel()
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		_, _ = w.Write([]byte(`{"status":"ok","backend":"minio-a"}`))
	}))
	defer srv.Close()

	client := newAPIClient(testTarget(srv.URL))
	for _, cordoned := range []bool{true, false} {
		if _, err := client.SetCordon(context.Background(), "minio-a", cordoned); err != nil {
			t.Fatalf("SetCordon(%v): %v", cordoned, err)
		}
	}
	want := []string{"POST /admin/api/backends/minio-a/cordon", "DELETE /admin/api/backends/minio-a/cordon"}
	if !slices.Equal(got, want) {
		t.Errorf("requests = %v, want %v", got, want)
	}
}

// TestAPIClient_CancelDrain_ErrorStatus asserts a refused cancel surfaces the
// status rather than a nil result the caller would misread as success.
func TestAPIClient_CancelDrain_ErrorStatus(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"no drain in progress"}`))
	}))
	defer srv.Close()

	_, err := newAPIClient(testTarget(srv.URL)).CancelDrain(context.Background(), "minio-a")
	if err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("err = %v, want the 409 surfaced", err)
	}
}

// -------------------------------------------------------------------------
// OBJECT ACTIONS
// -------------------------------------------------------------------------

// TestAPIClient_ListObjectsFlat_SendsEmptyDelimiter asserts the flat listing
// sends the delimiter explicitly, since omitting it asks the server for a
// hierarchical page instead.
func TestAPIClient_ListObjectsFlat_SendsEmptyDelimiter(t *testing.T) {
	t.Parallel()
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"objects":[{"key":"bucket/a"}],"truncated":true}`))
	}))
	defer srv.Close()

	page, err := newAPIClient(testTarget(srv.URL)).ListObjectsFlat(context.Background(), "bucket/", "")
	if err != nil {
		t.Fatalf("ListObjectsFlat: %v", err)
	}
	if !strings.Contains(gotQuery, "delimiter=") {
		t.Errorf("query = %q, want an explicit empty delimiter", gotQuery)
	}
	if len(page.Objects) != 1 || !page.Truncated {
		t.Errorf("page = %+v, want the served page and its truncation", page)
	}
}

// TestAPIClient_DownloadObject_ReturnsBodyAndSize asserts the caller gets the
// open body and the length it needs to report progress against.
func TestAPIClient_DownloadObject_ReturnsBodyAndSize(t *testing.T) {
	t.Parallel()
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte("hello world"))
	}))
	defer srv.Close()

	body, size, err := newAPIClient(testTarget(srv.URL)).DownloadObject(context.Background(), "bucket/dir/file.txt")
	if err != nil {
		t.Fatalf("DownloadObject: %v", err)
	}
	defer body.Close()
	if gotPath != "/admin/api/objects/bucket/dir/file.txt" {
		t.Errorf("path = %q, want the key appended verbatim", gotPath)
	}
	got, _ := io.ReadAll(body)
	if string(got) != "hello world" || size != 11 {
		t.Errorf("body = %q size = %d, want the served object", got, size)
	}
}

// TestAPIClient_DownloadObject_ErrorStatus asserts a refused download surfaces
// the status instead of a body the caller would write to disk.
func TestAPIClient_DownloadObject_ErrorStatus(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	defer srv.Close()

	if _, _, err := newAPIClient(testTarget(srv.URL)).DownloadObject(context.Background(), "bucket/ghost"); err == nil ||
		!strings.Contains(err.Error(), "404") {
		t.Errorf("err = %v, want the 404 surfaced", err)
	}
}

// TestAPIClient_UploadObject_SendsRawBytes asserts the body reaches the server
// verbatim with the declared length and the octet-stream type the endpoint
// expects, rather than being wrapped as JSON.
func TestAPIClient_UploadObject_SendsRawBytes(t *testing.T) {
	t.Parallel()
	var gotBody []byte
	var gotType, gotPath string
	var gotLength int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		gotType, gotPath, gotLength = r.Header.Get("Content-Type"), r.URL.Path, r.ContentLength
		_, _ = w.Write([]byte(`{"etag":"e1"}`))
	}))
	defer srv.Close()

	payload := []byte("raw payload")
	err := newAPIClient(testTarget(srv.URL)).
		UploadObject(context.Background(), "bucket/up.bin", strings.NewReader(string(payload)), int64(len(payload)))
	if err != nil {
		t.Fatalf("UploadObject: %v", err)
	}
	if !bytes.Equal(gotBody, payload) {
		t.Errorf("body = %q, want it sent verbatim", gotBody)
	}
	if gotType != "application/octet-stream" {
		t.Errorf("content-type = %q, want octet-stream", gotType)
	}
	if gotLength != int64(len(payload)) {
		t.Errorf("content-length = %d, want %d", gotLength, len(payload))
	}
	if gotPath != "/admin/api/objects/bucket/up.bin" {
		t.Errorf("path = %q, want the key appended", gotPath)
	}
}

// TestAPIClient_UploadObject_ErrorStatus asserts a refused upload is reported.
func TestAPIClient_UploadObject_ErrorStatus(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
	}))
	defer srv.Close()

	err := newAPIClient(testTarget(srv.URL)).UploadObject(context.Background(), "bucket/big", strings.NewReader("x"), 1)
	if err == nil || !strings.Contains(err.Error(), "413") {
		t.Errorf("err = %v, want the 413 surfaced", err)
	}
}

// TestAPIClient_DeleteObject asserts a single delete addresses the key's
// endpoint and decodes the count that comes back.
func TestAPIClient_DeleteObject(t *testing.T) {
	t.Parallel()
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_, _ = w.Write([]byte(`{"deleted":1}`))
	}))
	defer srv.Close()

	one, err := newAPIClient(testTarget(srv.URL)).DeleteObject(context.Background(), "bucket/file.txt")
	if err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/admin/api/objects/bucket/file.txt" {
		t.Errorf("request = %s %s, want DELETE on the key", gotMethod, gotPath)
	}
	if one.Deleted != 1 {
		t.Errorf("deleted = %d, want the served count", one.Deleted)
	}
}

// TestAPIClient_TagWrites asserts a set goes out as a PUT carrying the JSON
// tag list and a clear as a DELETE, both on the key's escaped tags path.
func TestAPIClient_TagWrites(t *testing.T) {
	t.Parallel()
	var gotMethod, gotRawPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotMethod, gotRawPath, gotBody = r.Method, r.URL.EscapedPath(), string(b)
		_, _ = w.Write([]byte(`{"tags":[{"key":"a","value":"1"}]}`))
	}))
	defer srv.Close()
	client := newAPIClient(testTarget(srv.URL))

	resp, err := client.SetObjectTags(context.Background(), "bucket/k", []adminapi.ObjectTag{{Key: "a", Value: "1"}})
	if err != nil {
		t.Fatalf("SetObjectTags: %v", err)
	}
	if gotMethod != http.MethodPut || gotRawPath != "/admin/api/objects/tags/bucket%2Fk" ||
		gotBody != `{"tags":[{"key":"a","value":"1"}]}` || len(resp.Tags) != 1 {
		t.Errorf("request = %s %s %s, resp %+v", gotMethod, gotRawPath, gotBody, resp)
	}

	if _, err := client.DeleteObjectTags(context.Background(), "bucket/k"); err != nil {
		t.Fatalf("DeleteObjectTags: %v", err)
	}
	if gotMethod != http.MethodDelete || gotRawPath != "/admin/api/objects/tags/bucket%2Fk" || gotBody != "" {
		t.Errorf("request = %s %s %q, want a bodiless DELETE on the key", gotMethod, gotRawPath, gotBody)
	}
}

// TestAPIClient_DeleteErrorStatus asserts a refused delete surfaces its status
// rather than a zero count that reads as a no-op.
func TestAPIClient_DeleteErrorStatus(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"deleted":0}`))
	}))
	defer srv.Close()

	if _, err := newAPIClient(testTarget(srv.URL)).DeleteObject(context.Background(), "bucket/k"); err == nil ||
		!strings.Contains(err.Error(), "500") {
		t.Errorf("err = %v, want the 500 surfaced", err)
	}
}
