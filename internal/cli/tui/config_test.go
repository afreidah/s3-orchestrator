// -------------------------------------------------------------------------------
// TUI - Config View Tests
//
// Author: Alex Freidah
//
// Covers the config pane: loading on entry, the body's states, the
// pending-restart line, the reload outcome lines, and the keys that reload and
// leave.
// -------------------------------------------------------------------------------

package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminapi"

	tea "github.com/charmbracelet/bubbletea"
)

// TestConfig_EntryLoadsAndRenders asserts entering the pane fetches the
// configuration and renders its YAML under the log level, pending fields and
// the reload line.
func TestConfig_EntryLoadsAndRenders(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{
		config: &adminapi.ConfigResponse{
			Config:         "server:\n  listen_addr: :9000\n",
			LogLevel:       "debug",
			PendingRestart: []string{"database"},
		},
		instances: &adminapi.InstancesResponse{Instances: []adminapi.InstanceReport{
			{Instance: adminapi.InstanceStatus{ID: "host-a1"}, Reload: adminapi.ReloadStatusResponse{Status: adminapi.ReloadNotYet}},
		}},
	})
	m.width, m.height = 120, 30

	_, cmd := m.selectSection(sectionConfig)
	if !m.config.loading {
		t.Error("entering with nothing loaded did not set loading")
	}
	runCmd(m, cmd)

	if got := m.configHeaderView(); !strings.Contains(got, "log level: debug") {
		t.Errorf("header = %q", got)
	}
	body := bodyText(m.configBody())
	for _, want := range []string{"pending restart: database", "reload: no reload yet", "server:"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
}

// TestConfigBody_States asserts the error, loading and not-yet-loaded bodies.
func TestConfigBody_States(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})

	m.config = configView{err: errors.New("boom")}
	if got := bodyText(m.configBody()); !strings.Contains(got, "boom") {
		t.Errorf("error body = %q", got)
	}
	m.config = configView{loading: true}
	if got := bodyText(m.configBody()); !strings.Contains(got, "loading") {
		t.Errorf("loading body = %q", got)
	}
	m.config = configView{}
	if got := bodyText(m.configBody()); !strings.Contains(got, "no configuration loaded") {
		t.Errorf("empty body = %q", got)
	}
}

// TestReloadLines_Outcomes asserts each reload outcome renders its status, and
// a failure the error beneath it, while hooks that did not fail stay off the
// pane.
func TestReloadLines_Outcomes(t *testing.T) {
	t.Parallel()
	ended := time.Now().Add(-150 * time.Second)
	cases := []struct {
		name   string
		reload adminapi.ReloadStatusResponse
		want   []string
		absent []string
	}{
		{
			name:   "full success",
			reload: adminapi.ReloadStatusResponse{Status: adminapi.ReloadFullSuccess, Generation: new(int64(4)), EndedAt: &ended},
			want:   []string{"reload: full success", "generation 4", "2m ago"},
		},
		{
			name: "partial with a failed hook",
			reload: adminapi.ReloadStatusResponse{Status: adminapi.ReloadPartialApplied, Generation: new(int64(5)), Outcomes: []adminapi.ReloadHookOutcome{
				{Name: "log-level", Status: adminapi.ReloadHookApplied},
				{Name: "ui", Status: adminapi.ReloadHookSkipped},
				{Name: "backends", Status: adminapi.ReloadHookFailed, Error: "dial tcp: refused"},
			}},
			want:   []string{"reload: partial applied", "generation 5", "backends: dial tcp: refused"},
			absent: []string{"log-level", "ui"},
		},
		{
			name:   "load failure",
			reload: adminapi.ReloadStatusResponse{Status: adminapi.ReloadLoadFailed, Generation: new(int64(0)), LoadError: "yaml: line 3: bad indent"},
			want:   []string{"reload: load failed", "generation 0", "yaml: line 3: bad indent"},
		},
		{
			name: "validation failure",
			reload: adminapi.ReloadStatusResponse{Status: adminapi.ReloadValidationFailed, Generation: new(int64(2)), Outcomes: []adminapi.ReloadHookOutcome{
				{Name: "buckets", Status: adminapi.ReloadHookFailed, Error: "unknown backend b9"},
			}},
			want: []string{"reload: validation failed", "buckets: unknown backend b9"},
		},
		{
			name:   "no reload yet",
			reload: adminapi.ReloadStatusResponse{Status: adminapi.ReloadNotYet},
			want:   []string{"reload: no reload yet"},
			absent: []string{"generation", "ago"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := strings.Join(reloadLines(&adminapi.InstanceReport{Reload: tc.reload}, false), "\n")
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("lines missing %q:\n%s", want, got)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Errorf("lines carry %q:\n%s", absent, got)
				}
			}
		})
	}
}

// TestReloadView_NamesInstancesOnlyWhenSeveral asserts the instance id labels
// each line once a second instance reports, and stays off a lone instance's
// line where it would add nothing.
func TestReloadView_NamesInstancesOnlyWhenSeveral(t *testing.T) {
	t.Parallel()
	report := func(id string) adminapi.InstanceReport {
		return adminapi.InstanceReport{
			Instance: adminapi.InstanceStatus{ID: id},
			Reload:   adminapi.ReloadStatusResponse{Status: adminapi.ReloadFullSuccess},
		}
	}
	m := initialModel(&fakeLister{})

	m.config.instances = []adminapi.InstanceReport{report("host-a1")}
	if got := m.reloadView(); got != "reload: full success" {
		t.Errorf("one instance = %q, want no id", got)
	}

	m.config.instances = []adminapi.InstanceReport{report("host-a1"), report("host-b2")}
	got := m.reloadView()
	if !strings.Contains(got, "reload host-a1: full success") || !strings.Contains(got, "reload host-b2: full success") {
		t.Errorf("two instances = %q, want each line named", got)
	}
}

// TestConfig_InstancesFailureKeepsTheYAML asserts a failed read of the instance
// reports leaves the configuration on screen with a warning in place of the
// reload lines, and that the next good read clears the warning.
func TestConfig_InstancesFailureKeepsTheYAML(t *testing.T) {
	t.Parallel()
	f := &fakeLister{
		config:  &adminapi.ConfigResponse{Config: "server:\n"},
		instErr: errors.New("roster down"),
	}
	m := initialModel(f)
	m.width, m.height = 120, 30

	runCmd(m, m.loadConfig())
	if m.config.err != nil {
		t.Errorf("pane error set by an instances failure: %v", m.config.err)
	}
	body := bodyText(m.configBody())
	if !strings.Contains(body, "server:") || !strings.Contains(body, "reload status unavailable: roster down") {
		t.Errorf("body = %q, want the YAML and the warning", body)
	}

	f.instErr = nil
	runCmd(m, m.loadConfig())
	if got := bodyText(m.configBody()); strings.Contains(got, "unavailable") {
		t.Errorf("body = %q, want the warning cleared", got)
	}
}

// TestConfigKeys_ReloadAndBack asserts r refetches and esc hands focus back.
func TestConfigKeys_ReloadAndBack(t *testing.T) {
	t.Parallel()
	m := initialModel(&fakeLister{})
	m.section = sectionConfig

	_, cmd := m.handlePaneKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if !m.config.loading || cmd == nil {
		t.Fatal("r did not start a reload")
	}
	runCmd(m, cmd)
	if m.config.loading || m.config.resp == nil {
		t.Error("the reload did not land on the pane")
	}

	m.handlePaneKey(tea.KeyMsg{Type: tea.KeyEsc})
	if !m.navFocus {
		t.Error("esc did not return focus to the nav")
	}
}

// TestLoadConfig_Error asserts a failed fetch surfaces on the pane.
func TestLoadConfig_Error(t *testing.T) {
	t.Parallel()
	m := initialModel(errLister{})
	runCmd(m, m.loadConfig())
	if m.config.err == nil {
		t.Error("a failed fetch should surface on the pane")
	}
}
