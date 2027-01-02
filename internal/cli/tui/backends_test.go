// -------------------------------------------------------------------------------
// TUI - Backends View Tests
//
// Author: Alex Freidah
//
// Deterministic tests for the backends status pane: the status-to-row mapping,
// the health/drain formatters, body rendering per state, the detail under the
// table, key handling (back, reload), and the load error path.
// -------------------------------------------------------------------------------

package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/table"
	tea "github.com/charmbracelet/bubbletea"

	"github.com/afreidah/s3-orchestrator/internal/cli/output"
	"github.com/afreidah/s3-orchestrator/internal/s3op"
	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminapi"
)

// TestHealthRank verifies the HEALTH sort leads with the worst backend: down,
// then degraded, then healthy.
func TestHealthRank(t *testing.T) {
	t.Parallel()
	down := healthRank([]string{"PutObject", "GetObject", "HeadObject", "DeleteObject", "DeleteObjects", "CopyObject", "ListObjects"})
	degraded := healthRank([]string{"GetObject"})
	healthy := healthRank(nil)
	if down >= degraded || degraded >= healthy {
		t.Errorf("ranks down/degraded/healthy = %d/%d/%d, want strictly increasing", down, degraded, healthy)
	}
}

// TestDrainEndStatus reports a drain that finished as a success and one that
// failed as a failure carrying its reason.
func TestDrainEndStatus(t *testing.T) {
	t.Parallel()
	if ok, text := drainEndStatus("b1", &adminapi.DrainProgressResponse{State: "drained"}); !ok {
		t.Errorf("drained = %q, want ok", text)
	}
	ok, text := drainEndStatus("b1", &adminapi.DrainProgressResponse{State: "failed", Error: "list failed"})
	if ok || !strings.Contains(text, "list failed") {
		t.Errorf("failed = %v %q, want not ok with the reason", ok, text)
	}
}

func TestBackendRow(t *testing.T) {
	t.Parallel()
	rows := rowsOf([]adminapi.BackendStatus{
		{Name: "b1", Healthy: true, BytesUsed: 2048, BytesLimit: 4096, ObjectCount: 3, APIRequests: 9, IngressBytes: 1024, EgressBytes: 512},
		{Name: "b2", RefusedCalls: []string{"GetObject"}, Draining: true, Flags: []string{"draining"}, BytesUsed: 0, BytesLimit: 0},
	}, backendRow)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	// b1: healthy, no flags, human sizes, real limit, use% = 2048/4096 = 50%.
	if r := rows[0]; !slices.Equal(r, table.Row{"b1", "healthy", "-", "2.0 KiB", "4.0 KiB", "50%", "3"}) {
		t.Errorf("b1 row = %v", r)
	}
	// b2: degraded, draining, and a zero limit reads as no limit, use% a dash.
	if r := rows[1]; !slices.Equal(r, table.Row{"b2", "degraded", "draining", "0 B", output.NoLimit, "-", "0"}) {
		t.Errorf("b2 row = %v", r)
	}
}

func TestUsageStyle_Thresholds(t *testing.T) {
	t.Parallel()
	// green under 70, yellow 70-89, red 90+.
	if usageStyle(20).GetForeground() != usageStyle(69).GetForeground() {
		t.Error("20 and 69 should share the low (green) style")
	}
	if usageStyle(75).GetForeground() == usageStyle(20).GetForeground() {
		t.Error("75 (warn) should differ from 20 (ok)")
	}
	if usageStyle(95).GetForeground() == usageStyle(75).GetForeground() {
		t.Error("95 (error) should differ from 75 (warn)")
	}
}

func TestBackendsStatsLine(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.dbHealthy = new(true)
	m.backends.list.setItems([]adminapi.BackendStatus{
		{Name: "a", BytesUsed: 2048, BytesLimit: 4096},
		{Name: "b", BytesUsed: 1024, BytesLimit: 4096},
	})
	// total 3 KiB / 8 KiB = 37%, db healthy.
	got := m.backendsStatsLine()
	for _, want := range []string{"db:", "healthy", "total:", "37%"} {
		if !strings.Contains(got, want) {
			t.Errorf("stats line missing %q: %q", want, got)
		}
	}

	m.dbHealthy = new(false)
	if got := m.backendsStatsLine(); !strings.Contains(got, "UNAVAILABLE") {
		t.Errorf("unhealthy stats line = %q", got)
	}
}

func TestApplyStatus(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.width, m.height = 120, 20
	m.backends.loading = true
	m.applyStatus(&adminapi.StatusResponse{
		DBHealthy: true,
		Backends:  []adminapi.BackendStatus{{Name: "b1", Healthy: true}},
	})
	if m.backends.loading || !*m.dbHealthy {
		t.Errorf("state = %+v", m.backends)
	}
	if len(m.backends.list.items) != 1 || len(m.backends.list.table.Rows()) != 1 {
		t.Errorf("items=%d tableRows=%d", len(m.backends.list.items), len(m.backends.list.table.Rows()))
	}
}

func TestBackendsBody_States(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.backends.err = errors.New("boom")
	if got := bodyText(m.backendsBody()); !strings.Contains(got, "boom") {
		t.Errorf("error body = %q", got)
	}
	m.backends = newBackendsView()
	m.backends.loading = true
	if got := bodyText(m.backendsBody()); !strings.Contains(got, "loading") {
		t.Errorf("loading body = %q", got)
	}
	m.backends = newBackendsView()
	if got := bodyText(m.backendsBody()); !strings.Contains(got, "no backends") {
		t.Errorf("empty body = %q", got)
	}
}

// TestBackendsBody_DetailFollowsTheCursor verifies the detail under the table
// describes whichever backend is highlighted, with no key to open it.
func TestBackendsBody_DetailFollowsTheCursor(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.width, m.height = 160, 40
	m.applyStatus(&adminapi.StatusResponse{Backends: []adminapi.BackendStatus{
		{Name: "b1", Profile: adminapi.BackendProfile{Endpoint: "https://one.example.com", Bucket: "one"}},
		{Name: "b2", Profile: adminapi.BackendProfile{Endpoint: "https://two.example.com", Bucket: "two"}},
	}})

	if got := bodyText(m.backendsBody()); !strings.Contains(got, "https://one.example.com") {
		t.Errorf("detail before moving does not describe b1:\n%s", got)
	}
	m.handleBackendsKey(key("j"))
	got := bodyText(m.backendsBody())
	if !strings.Contains(got, "https://two.example.com") || strings.Contains(got, "https://one.example.com") {
		t.Errorf("detail after moving does not describe b2 alone:\n%s", got)
	}
}

// TestBackendDetail_Contents verifies the detail carries the backend's
// configuration, what it holds, a bar per limit with the calls a budget
// charges, and the instance whose view it is, and lists unsupported features
// only for a backend that refused some.
func TestBackendDetail_Contents(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.width = 160
	m.backends.instance = adminapi.InstanceStatus{ID: "host-1a2b3c4d", Version: "v1.2.3", Mode: "all"}
	b := &adminapi.BackendStatus{
		Name:                    "b1",
		BytesUsed:               512,
		BytesLimit:              1024,
		ObjectCount:             1200,
		UnhashedCopies:          4,
		UnmanagedUnhashedCopies: 7,
		ActiveMultipartUploads:  2,
		Profile:                 adminapi.BackendProfile{Endpoint: "https://s3.example.com", Region: "us-east-1", Bucket: "data", MaxObjectSize: 5 << 30},
		UsageLimits: []adminapi.UsageMeter{
			{Kind: "egress", Used: 10, Limit: 100},
			{Kind: "requests", Budget: "writes", Used: 5, Limit: 5, Operations: []s3op.Operation{s3op.PutObject, s3op.CopyObject}},
		},
	}

	got := m.backendDetail(b)
	for _, want := range []string{
		"https://s3.example.com", "region us-east-1", "bucket data", "max object 5.0 GiB",
		"1,200 objects", "4 unhashed (+7 unmanaged)", "2 uploads in progress",
		"storage", "512 B / 1.0 KiB", "egress", "requests:writes", "PutObject, CopyObject",
		"host-1a2b3c4d  v1.2.3  mode all",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("detail missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "saved") {
		t.Errorf("detail reports a saving on a backend that compresses nothing:\n%s", got)
	}
	if strings.Contains(got, "unsupported") {
		t.Errorf("detail lists unsupported features for a backend that refused none:\n%s", got)
	}

	if strings.Contains(got, "pressure") {
		t.Errorf("detail reports pressure on a backend under none:\n%s", got)
	}

	b.Unsupported = []string{"range", "batch-delete"}
	if got := m.backendDetail(b); !strings.Contains(got, "unsupported") || !strings.Contains(got, "range,batch-delete") {
		t.Errorf("detail missing the unsupported features:\n%s", got)
	}

	b.Pressure = adminapi.BackendPressure{Reasons: []string{"slow"}, SlowShare: 0.31, BaselineSeconds: 0.042}
	if got := m.backendDetail(b); !strings.Contains(got, "slow (31% slow, 0% timed out over 1m, baseline 42ms)") {
		t.Errorf("detail missing the pressure:\n%s", got)
	}
}

// TestProfileText_LeavesOutWhatIsUnset verifies a backend with no region and
// no size cap names only its endpoint and bucket.
func TestProfileText_LeavesOutWhatIsUnset(t *testing.T) {
	t.Parallel()
	got := profileText(adminapi.BackendProfile{Endpoint: "https://s3.example.com", Bucket: "data"})
	if got != "https://s3.example.com   bucket data" {
		t.Errorf("profileText = %q", got)
	}
}

// TestHoldingsText_ReportsSavings verifies a backend where compression saves
// anything reports how much, and one saving nothing says nothing about it.
func TestHoldingsText_ReportsSavings(t *testing.T) {
	t.Parallel()
	if got := holdingsText(&adminapi.BackendStatus{CompressionSavedBytes: 750}); !strings.Contains(got, "750 B saved") {
		t.Errorf("holdings = %q, want the 750 saved bytes", got)
	}
	if got := holdingsText(&adminapi.BackendStatus{}); strings.Contains(got, "saved") {
		t.Errorf("holdings with nothing compressed = %q, want no saving", got)
	}
}

// TestChargedCalls verifies a budget names its calls, counts those past the
// shown few, and a byte limit names none.
func TestChargedCalls(t *testing.T) {
	t.Parallel()
	if got := chargedCalls(adminapi.UsageMeter{Kind: "egress", Used: 1, Limit: 2}); got != "" {
		t.Errorf("byte limit = %q, want nothing", got)
	}
	two := adminapi.UsageMeter{Kind: "requests", Limit: 10, Operations: []s3op.Operation{s3op.PutObject, s3op.CopyObject}}
	if got := chargedCalls(two); !strings.Contains(got, "PutObject, CopyObject") || strings.Contains(got, "more") {
		t.Errorf("two calls = %q, want both named", got)
	}
	every := adminapi.UsageMeter{Kind: "requests", Limit: 10, Operations: s3op.All()}
	want := fmt.Sprintf("+%d more", len(s3op.All())-chargedCallsShown)
	if got := chargedCalls(every); !strings.Contains(got, want) {
		t.Errorf("every call = %q, want %q", got, want)
	}
}

func TestBackendsHeaderView_CountAndDBHealth(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.width, m.height = 120, 20
	m.backends.list.setItems([]adminapi.BackendStatus{{Name: "b1"}, {Name: "b2"}})
	m.dbHealthy = new(true)
	out := m.backendsHeaderView()
	for _, want := range []string{"2 configured", "db: healthy"} {
		if !strings.Contains(out, want) {
			t.Errorf("header missing %q: %q", want, out)
		}
	}
}

func TestHandleBackendsKey_BackAndReload(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.section = sectionBackends
	m.backends = newBackendsView()

	// esc returns focus to the sidebar, cursor on the current section.
	m.handlePaneKey(tea.KeyMsg{Type: tea.KeyEsc})
	if !m.navFocus || m.navCursor != int(sectionBackends) {
		t.Errorf("after esc: navFocus=%v cursor=%d", m.navFocus, m.navCursor)
	}

	// "r" reloads: sets loading and returns a fetch command.
	m.navFocus = false
	_, cmd := m.handlePaneKey(key("r"))
	if !m.backends.loading || cmd == nil {
		t.Errorf("reload: loading=%v cmd=%v", m.backends.loading, cmd)
	}
	if _, ok := cmd().(loadDone); !ok {
		t.Errorf("reload result = %#v, want loadDone", cmd())
	}
}

func TestLoadStatus_Error(t *testing.T) {
	t.Parallel()
	m := initialModel(errLister{})
	m.Update(m.loadStatus()())
	if m.backends.err == nil {
		t.Error("a failed fetch should surface on the pane")
	}
}

// TestIntegrityCoverage renders each state the verification summary can be in.
// The never-verified case is the one that matters: it is what a fleet whose
// scrubber has never reached it looks like.
func TestIntegrityCoverage(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   adminapi.IntegrityStatus
		want string
	}{
		{"never verified dominates", adminapi.IntegrityStatus{NeverVerifiedCopies: 132986, OldestUnverifiedSeconds: 90}, "132,986 never"},
		{"fully swept", adminapi.IntegrityStatus{}, "up to date"},
		{"oldest age once everything has been seen", adminapi.IntegrityStatus{OldestUnverifiedSeconds: 7200}, "2h"},
		{"unreachable copies are named", adminapi.IntegrityStatus{DeferredCopies: 2686}, "2,686 unreachable"},
		{"a clean reachable sweep still shows what it could not reach",
			adminapi.IntegrityStatus{DeferredCopies: 5}, "up to date"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := initialModel(&fakeLister{})
			m.backends.integrity = tt.in
			if got := m.integrityCoverage(); !strings.Contains(got, tt.want) {
				t.Errorf("integrityCoverage() = %q, want it to contain %q", got, tt.want)
			}
		})
	}
}

// TestBackendsStatsLine_CarriesIntegrity verifies the verification summary
// reaches the stats line, not just its own helper.
func TestBackendsStatsLine_CarriesIntegrity(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.dbHealthy = new(true)
	m.backends.integrity = adminapi.IntegrityStatus{NeverVerifiedCopies: 7}
	if got := m.backendsStatsLine(); !strings.Contains(got, "verified:") {
		t.Errorf("stats line missing the verification summary: %q", got)
	}
}

// TestEncryptionCoverage pins when the plaintext count appears at all. It is a
// standing gap that only an operator action closes, so it stays visible while
// non-zero and disappears entirely once the fleet is fully encrypted rather
// than sitting on the stats line reading zero.
func TestEncryptionCoverage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		plaintext int64
		want      string
	}{
		{"fully encrypted renders nothing", 0, ""},
		{"negative renders nothing", -1, ""},
		{"outstanding copies are shown", 1234, "plaintext:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			m := initialModel(&fakeLister{})
			m.backends.integrity = adminapi.IntegrityStatus{PlaintextCopies: tt.plaintext}

			got := m.encryptionCoverage()
			if tt.want == "" {
				if got != "" {
					t.Errorf("encryptionCoverage() = %q, want empty", got)
				}
				return
			}
			if !strings.Contains(got, tt.want) {
				t.Errorf("encryptionCoverage() = %q, want it to contain %q", got, tt.want)
			}
			if !strings.Contains(got, "1,234") {
				t.Errorf("encryptionCoverage() = %q, want a thousands-separated count", got)
			}
		})
	}
}

// -------------------------------------------------------------------------
// PER-BACKEND ACTIONS
// -------------------------------------------------------------------------

// backendsModel returns a model on the backends pane with two rows loaded and
// the cursor on the first.
func backendsModel(t *testing.T, f *fakeLister) *model {
	t.Helper()
	m := initialModel(f)
	m.section = sectionBackends
	m.width, m.height = 120, 30
	m.applyStatus(&adminapi.StatusResponse{Backends: []adminapi.BackendStatus{
		{Name: "minio-a", Healthy: true},
		{Name: "minio-b", Healthy: true},
	}})
	return m
}

// accept resolves an armed confirmation and runs the command it holds,
// returning the message that command produced.
func accept(t *testing.T, m *model) tea.Msg {
	t.Helper()
	if m.confirm == nil {
		t.Fatal("no confirmation was armed")
	}
	_, cmd := m.handleConfirmKey(key("y"))
	if cmd == nil {
		t.Fatal("accepting the confirmation produced no command")
	}
	return cmd()
}

// finish applies a finished action's message and returns the footer it left
// and the refresh it asked for, failing unless msg is an action result.
func finish(t *testing.T, m *model, msg tea.Msg) (*actionStatus, tea.Cmd) {
	t.Helper()
	done, ok := msg.(actionDoneMsg)
	if !ok {
		t.Fatalf("msg = %#v, want actionDoneMsg", msg)
	}
	_, cmd := m.applyActionDone(done)
	return m.status, cmd
}

// TestBackendActions_ConfirmNamesTheRow asserts each action confirms against
// the highlighted backend, so a keystroke on the wrong row is visible before
// it acts.
func TestBackendActions_ConfirmNamesTheRow(t *testing.T) {
	t.Parallel()
	cases := []struct{ key, want string }{
		{"d", "minio-a"},
		{"R", "minio-a"},
		{"Q", "minio-a"},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			t.Parallel()
			m := backendsModel(t, &fakeLister{})
			m.handleBackendsKey(key(tc.key))
			if m.confirm == nil {
				t.Fatalf("%q armed no confirmation", tc.key)
			}
			if !strings.Contains(m.confirm.text, tc.want) {
				t.Errorf("confirm = %q, want it to name %q", m.confirm.text, tc.want)
			}
		})
	}
}

// TestBackendActions_ActOnTheSecondRow asserts the action follows the cursor
// rather than always hitting the first backend.
func TestBackendActions_ActOnTheSecondRow(t *testing.T) {
	t.Parallel()
	f := &fakeLister{}
	m := backendsModel(t, f)
	m.backends.list.table.SetCursor(1)

	m.handleBackendsKey(key("R"))
	if !strings.Contains(m.confirm.text, "minio-b") {
		t.Fatalf("confirm = %q, want it to name minio-b", m.confirm.text)
	}
	accept(t, m)
	if got := f.opRequest.query.Get(adminapi.ParamBackend); got != "minio-b" {
		t.Errorf("ran against %q, want minio-b", got)
	}
}

// TestDrain_StartsPollsAndFinishes drives a drain from acceptance through a
// progress reading to completion, which is what makes the counts move without
// a stream.
func TestCordon_TogglesWithTheSelectedBackend(t *testing.T) {
	t.Parallel()
	f := &fakeLister{}
	m := backendsModel(t, f)

	if label := cordonHintLabel(m); label != "cordon" {
		t.Errorf("hint for a backend in service = %q, want cordon", label)
	}
	m.handleBackendsKey(key("C"))
	if m.confirm == nil || !strings.HasPrefix(m.confirm.text, "Cordon minio-a?") {
		t.Fatalf("confirm = %+v, want a cordon of minio-a", m.confirm)
	}
	if status, refresh := finish(t, m, accept(t, m)); status.text != "cordoned minio-a" || refresh == nil {
		t.Fatalf("status = %+v, want minio-a cordoned and the status refreshed", status)
	}

	m.applyStatus(&adminapi.StatusResponse{Backends: []adminapi.BackendStatus{
		{Name: "minio-a", Healthy: true, Flags: []string{"cordoned"}},
		{Name: "minio-b", Healthy: true},
	}})
	if label := cordonHintLabel(m); label != "uncordon" {
		t.Errorf("hint for a cordoned backend = %q, want uncordon", label)
	}
	m.handleBackendsKey(key("C"))
	if m.confirm == nil || !strings.HasPrefix(m.confirm.text, "Uncordon minio-a?") {
		t.Fatalf("confirm = %+v, want an uncordon of minio-a", m.confirm)
	}
	if status, _ := finish(t, m, accept(t, m)); status.text != "uncordoned minio-a" {
		t.Fatalf("status = %+v, want minio-a uncordoned", status)
	}

	if !slices.Equal(f.cordonCalls, []string{"cordon minio-a", "uncordon minio-a"}) {
		t.Errorf("client calls = %v", f.cordonCalls)
	}
}

// cordonHintLabel is the label the backends keymap gives C right now.
func cordonHintLabel(m *model) string {
	for _, h := range m.backendsKeys() {
		if h.key == "C" {
			return h.label
		}
	}
	return ""
}

func TestDrain_StartsPollsAndFinishes(t *testing.T) {
	t.Parallel()
	f := &fakeLister{drainProgress: []*adminapi.DrainProgressResponse{
		{Active: true, ObjectsMoved: 4, ObjectsRemaining: 6, BytesRemaining: 2048},
		{Active: false},
	}}
	m := backendsModel(t, f)

	m.handleBackendsKey(key("d"))
	msg := accept(t, m)
	if m.backends.drain.backend != "minio-a" {
		t.Fatalf("watch backend = %q, want minio-a set the moment the drain is accepted", m.backends.drain.backend)
	}

	started, ok := msg.(drainStartedMsg)
	if !ok {
		t.Fatalf("msg = %#v, want drainStartedMsg", msg)
	}
	if f.drainStarted != "minio-a" {
		t.Errorf("StartDrain got %q, want minio-a", f.drainStarted)
	}

	// the accepted drain begins polling
	_, cmd := m.applyDrainStarted(started)
	if cmd == nil {
		t.Fatal("a started drain should schedule a poll")
	}
	if !m.backends.drain.following {
		t.Error("the poller should be following the accepted drain")
	}

	// an active reading renders the counts
	m.applyDrainProgress(drainProgressMsg{backend: "minio-a", progress: f.drainProgress[0]})
	if line := m.drainProgressLine(); !strings.Contains(line, "moved 4") || !strings.Contains(line, "remaining 6") {
		t.Errorf("progress line = %q, want the moved and remaining counts", line)
	}

	// an inactive reading ends the watch and refreshes the snapshot
	_, done := m.applyDrainProgress(drainProgressMsg{backend: "minio-a", progress: &adminapi.DrainProgressResponse{}})
	if m.backends.drain.backend != "" {
		t.Error("a finished drain should end the watch")
	}
	if done == nil {
		t.Error("a finished drain should refresh the status snapshot")
	}
	if m.status == nil || !m.status.ok {
		t.Errorf("status = %+v, want a successful completion line", m.status)
	}
}

// TestDrain_StaleProgressIgnored asserts a reading for a drain the pane is no
// longer following cannot resurrect the watch.
func TestDrain_StaleProgressIgnored(t *testing.T) {
	t.Parallel()
	m := backendsModel(t, &fakeLister{})
	m.backends.drain = drainWatch{backend: "minio-a"}

	m.applyDrainProgress(drainProgressMsg{
		backend:  "minio-b",
		progress: &adminapi.DrainProgressResponse{Active: true, ObjectsMoved: 99},
	})
	if m.backends.drain.progress != nil {
		t.Error("a reading for another backend should be ignored")
	}
}

// TestDrain_StartFailureClearsTheWatch asserts a drain that never started does
// not leave the pane claiming to follow one.
func TestDrain_StartFailureClearsTheWatch(t *testing.T) {
	t.Parallel()
	m := backendsModel(t, &fakeLister{})
	m.beginDrainWatch("minio-a")

	m.applyDrainStarted(drainStartedMsg{backend: "minio-a", err: errors.New("backend busy")})
	if m.backends.drain.backend != "" {
		t.Error("a failed start should clear the watch")
	}
	if m.status == nil || m.status.ok {
		t.Errorf("status = %+v, want a failure line", m.status)
	}
}

// TestDrain_CancelArmsOnAnyDrain asserts the cancel key arms on the highlighted
// backend when this pane is following its drain or the status reports a drain
// on it in any state, and does nothing on a backend with no drain.
func TestDrain_CancelArmsOnAnyDrain(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		flags     []string
		following bool
		want      bool
	}{
		{name: "no drain"},
		{name: "cordoned only", flags: []string{"cordoned"}},
		{name: "followed", following: true, want: true},
		{name: "draining", flags: []string{"draining"}, want: true},
		{name: "drained", flags: []string{"drained"}, want: true},
		{name: "drain failed", flags: []string{"cordoned", "drain-failed"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeLister{}
			m := backendsModel(t, f)
			m.applyStatus(&adminapi.StatusResponse{Backends: []adminapi.BackendStatus{{Name: "minio-a", Flags: tc.flags}}})
			if tc.following {
				m.beginDrainWatch("minio-a")
			}

			m.handleBackendsKey(key("x"))
			if armed := m.confirm != nil; armed != tc.want {
				t.Fatalf("cancel armed = %v, want %v", armed, tc.want)
			}
			if !tc.want {
				return
			}
			if msg := accept(t, m); f.drainCancelled != "minio-a" {
				t.Errorf("CancelDrain got %q (msg %#v), want minio-a", f.drainCancelled, msg)
			}
		})
	}
}

// TestDrain_CancelElsewhereKeepsTheWatch asserts cancelling one backend's drain
// leaves the pane following another backend's.
func TestDrain_CancelElsewhereKeepsTheWatch(t *testing.T) {
	t.Parallel()
	m := backendsModel(t, &fakeLister{})
	m.backends.drain = drainWatch{backend: "minio-b"}

	finish(t, m, m.cancelDrain("minio-a")())
	if m.backends.drain.backend != "minio-b" {
		t.Errorf("followed drain = %q, want minio-b", m.backends.drain.backend)
	}
}

// TestBackendHotkeys_RunTheMenuEntry asserts R and Q run what the backend menu
// runs, scoped to the highlighted row.
func TestBackendHotkeys_RunTheMenuEntry(t *testing.T) {
	t.Parallel()
	for hotkey, path := range map[string]string{"R": adminapi.PathReconcile, "Q": adminapi.PathCleanupDLQRequeue} {
		t.Run(hotkey, func(t *testing.T) {
			t.Parallel()
			f := &fakeLister{}
			m := backendsModel(t, f)

			m.handleBackendsKey(key(hotkey))
			accept(t, m)
			if f.opRequest.path != path || f.opRequest.query.Get(adminapi.ParamBackend) != "minio-a" {
				t.Errorf("request = %+v, want %s scoped to minio-a", f.opRequest, path)
			}
		})
	}
}

// TestBackendsFooter_OffersCancelWhileDraining asserts the cancel key is only
// advertised when the highlighted backend has a drain to stop.
func TestBackendsFooter_OffersCancelWhileDraining(t *testing.T) {
	t.Parallel()
	m := backendsModel(t, &fakeLister{})
	if strings.Contains(m.hintFooter(), "cancel drain") {
		t.Error("cancel offered with no drain in flight")
	}

	m.backends.drain = drainWatch{backend: "minio-b"}
	if strings.Contains(m.hintFooter(), "cancel drain") {
		t.Error("cancel offered on a row other than the followed drain")
	}

	m.backends.drain = drainWatch{backend: "minio-a"}
	if !strings.Contains(m.hintFooter(), "cancel drain") {
		t.Error("cancel not offered while a drain is being followed")
	}

	m.backends.drain = drainWatch{}
	m.applyStatus(&adminapi.StatusResponse{Backends: []adminapi.BackendStatus{{Name: "minio-a", Flags: []string{"drained"}}}})
	if !strings.Contains(m.hintFooter(), "cancel drain") {
		t.Error("cancel not offered on a drained backend")
	}
}

// TestDrain_CancelOutcomes asserts a cancelled drain ends the watch and
// refreshes the snapshot, and that a refused cancel leaves the watch alone so
// the operator can try again.
func TestDrain_CancelOutcomes(t *testing.T) {
	t.Parallel()
	f := &fakeLister{drainErr: errors.New("no drain in progress")}
	m := backendsModel(t, f)
	m.backends.drain = drainWatch{backend: "minio-a"}

	status, cmd := finish(t, m, m.cancelDrain("minio-a")())
	if m.backends.drain.backend == "" {
		t.Error("a refused cancel should leave the watch in place")
	}
	if cmd != nil {
		t.Error("a refused cancel should not refresh the snapshot")
	}
	if status.ok {
		t.Errorf("status = %+v, want a failure line", status)
	}

	f.drainErr = nil
	_, cmd = finish(t, m, m.cancelDrain("minio-a")())
	if m.backends.drain.backend != "" {
		t.Error("a successful cancel should end the watch")
	}
	if cmd == nil {
		t.Error("a successful cancel should refresh the snapshot")
	}
}

// TestDrainProgressLine_States pins what the header reports at each stage of a
// drain, including the poll failure an operator needs to see.
func TestDrainProgressLine_States(t *testing.T) {
	t.Parallel()
	m := backendsModel(t, &fakeLister{})

	if got := m.drainProgressLine(); got != "" {
		t.Errorf("line = %q, want nothing while idle", got)
	}

	m.backends.drain = drainWatch{backend: "minio-a"}
	if got := m.drainProgressLine(); !strings.Contains(got, "starting") {
		t.Errorf("line = %q, want a starting notice before the first poll", got)
	}

	m.backends.drain.err = errors.New("connection refused")
	if got := m.drainProgressLine(); !strings.Contains(got, "connection refused") {
		t.Errorf("line = %q, want the poll failure surfaced", got)
	}
}

// TestSelectedBackend_EmptyTable asserts an action on an empty pane is a no-op
// rather than an index panic.
func TestSelectedBackend_EmptyTable(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.section = sectionBackends

	if got := m.selectedBackend(); got != "" {
		t.Errorf("selectedBackend = %q, want empty", got)
	}
	if _, cmd := m.handleBackendsKey(key("d")); cmd != nil || m.confirm != nil {
		t.Error("an action on an empty pane should do nothing")
	}
}

// TestDrainProgress_PollErrorKeepsWatching asserts one failed poll reports
// itself without abandoning the drain, since the next tick may well succeed.
func TestDrainProgress_PollErrorKeepsWatching(t *testing.T) {
	t.Parallel()
	m := backendsModel(t, &fakeLister{})
	m.backends.drain = drainWatch{backend: "minio-a", following: true}

	m.applyDrainProgress(drainProgressMsg{backend: "minio-a", err: errors.New("timeout")})
	if m.backends.drain.backend != "minio-a" {
		t.Error("a failed poll should not end the watch")
	}
	if m.backends.drain.err == nil {
		t.Error("a failed poll should be recorded for the header")
	}
}
