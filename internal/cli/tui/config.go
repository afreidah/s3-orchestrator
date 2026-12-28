// -------------------------------------------------------------------------------
// TUI - Config View
//
// Author: Alex Freidah
//
// Read-only pane over the running configuration: the YAML the server is using,
// with secrets redacted, under the log level in effect, any file changes that
// wait on a restart, and the outcome of each instance's last config reload.
// Reached with "n"; "esc" returns focus to the nav, "r" reloads.
// -------------------------------------------------------------------------------

package tui

import (
	"fmt"
	"strings"

	"github.com/afreidah/s3-orchestrator/internal/transport/admin/adminapi"
	"github.com/afreidah/s3-orchestrator/internal/util/humanize"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// configView holds the state of the config pane. instancesErr is kept apart
// from the pane's load state, so a failed read of the instance reports leaves
// the YAML on screen.
type configView struct {
	loadState
	resp         *adminapi.ConfigResponse
	instances    []adminapi.InstanceReport
	instancesErr error
	vp           viewport.Model
}

// -------------------------------------------------------------------------
// MESSAGES AND COMMANDS
// -------------------------------------------------------------------------

// loadConfig returns a command that fetches the running configuration and
// every instance's report off the main loop. The two land separately, so the
// YAML shows even when the reports cannot be read.
func (m *model) loadConfig() tea.Cmd {
	return tea.Batch(
		fetchCmd(noPoll, m.client.GetConfig, (*model).applyConfig,
			func(m *model, err error) { m.config.failed(err) }),
		fetchCmd(noPoll, m.client.GetInstances, (*model).applyInstances,
			func(m *model, err error) { m.config.instances, m.config.instancesErr = nil, err }))
}

// -------------------------------------------------------------------------
// TRANSITIONS
// -------------------------------------------------------------------------

// applyConfig folds a loaded configuration into the pane.
func (m *model) applyConfig(resp *adminapi.ConfigResponse) {
	m.config.resp = resp
	m.config.vp.SetContent(resp.Config)
	m.config.loaded()
}

// applyInstances folds every instance's report into the pane, clearing the
// error a previous failed read left.
func (m *model) applyInstances(resp *adminapi.InstancesResponse) {
	m.config.instances, m.config.instancesErr = resp.Instances, nil
}

// handleConfigKey scrolls the configuration.
func (m *model) handleConfigKey(key tea.KeyMsg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	m.config.vp, cmd = m.config.vp.Update(key)
	return m, cmd
}

// -------------------------------------------------------------------------
// RENDERING
// -------------------------------------------------------------------------

// configHeaderView renders the title bar with the log level in effect.
func (m *model) configHeaderView() string {
	title := "config"
	if m.config.resp != nil {
		title = fmt.Sprintf("config   log level: %s", m.config.resp.LogLevel)
	}
	return m.titleBar(title)
}

// configBody renders the pending-restart fields and the reload outcomes above
// the scrolling YAML.
func (m *model) configBody() []pane {
	return m.paneBody(&m.config.loadState, func() []pane {
		if m.config.resp == nil {
			return []pane{textPane(pathStyle.Render("(no configuration loaded)"))}
		}
		var panes []pane
		if pending := m.config.resp.PendingRestart; len(pending) > 0 {
			panes = append(panes, textPane(logLevelWarn.Render("pending restart: "+strings.Join(pending, ", "))))
		}
		if reloads := m.reloadView(); reloads != "" {
			panes = append(panes, textPane(reloads))
		}
		return append(panes, m.viewportPane(&m.config.vp))
	})
}

// reloadView renders the last config reload of every instance, or why the
// reports could not be read. The instance id is shown only when more than one
// instance reports.
func (m *model) reloadView() string {
	if err := m.config.instancesErr; err != nil {
		return logLevelWarn.Render("reload status unavailable: " + err.Error())
	}
	named := len(m.config.instances) > 1
	var lines []string
	for i := range m.config.instances {
		lines = append(lines, reloadLines(&m.config.instances[i], named)...)
	}
	return strings.Join(lines, "\n")
}

// reloadLines renders one instance's last reload as its status, generation and
// how long ago it finished, with the load error or each failed hook's error
// on the lines beneath.
func reloadLines(rep *adminapi.InstanceReport, named bool) []string {
	r := &rep.Reload
	head := "reload: "
	if named {
		head = "reload " + rep.Instance.ID + ": "
	}
	head += reloadStyle(r.Status).Render(strings.ReplaceAll(r.Status, "_", " "))
	if r.Generation != nil {
		head += pathStyle.Render(fmt.Sprintf("   generation %d", *r.Generation))
	}
	if r.EndedAt != nil {
		head += pathStyle.Render("   " + humanize.Ago(*r.EndedAt))
	}

	lines := []string{head}
	if r.LoadError != "" {
		lines = append(lines, "  "+statusErrStyle.Render(r.LoadError))
	}
	for _, o := range r.Outcomes {
		if o.Status == adminapi.ReloadHookFailed {
			lines = append(lines, "  "+statusErrStyle.Render(o.Name+": "+o.Error))
		}
	}
	return lines
}

// reloadStyle colours a reload status: ok for a full success, warn when some
// hooks failed after the new config was swapped in, error when it was refused,
// and muted before the first reload.
func reloadStyle(status string) lipgloss.Style {
	switch status {
	case adminapi.ReloadFullSuccess:
		return statusOKStyle
	case adminapi.ReloadPartialApplied:
		return logLevelWarn
	case adminapi.ReloadValidationFailed, adminapi.ReloadLoadFailed:
		return statusErrStyle
	default:
		return pathStyle
	}
}
