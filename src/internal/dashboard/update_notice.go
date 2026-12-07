package dashboard

import (
	"fmt"
	"os"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/orlandoburli/apiary/internal/updatecheck"
	"github.com/orlandoburli/apiary/internal/version"
)

// cachedLatestVersion returns the newest release the CLI's once-a-day update
// check has already written to disk, or "" when there is nothing to say.
//
// The dashboard deliberately checks nothing itself. It is usually the
// longest-running apiary process on a machine, so a poll loop — or a goroutine
// that reaches out to GitHub behind a TUI — would be noise the operator cannot
// see or stop. Reusing the CLI's cache means the notice here appears exactly
// when the operator has already been told on stderr: after some CLI invocation
// refreshed it. The cost is one small file read, which is nothing next to the
// database and process-table work the dashboard does before its first frame, so
// it happens at construction rather than in a tea.Cmd that would add a message
// and a handler to save nothing.
//
// APIARY_NO_UPDATE_CHECK is honoured even though nothing is fetched. The
// variable is the operator's opt-out from being told about updates, and a line
// that stays on screen for as long as the dashboard is open is the nagging they
// turned off — reading the cache costs nothing, but showing it would not.
func cachedLatestVersion() string {
	if os.Getenv("APIARY_NO_UPDATE_CHECK") != "" {
		return ""
	}
	path, err := updatecheck.Path()
	if err != nil {
		return ""
	}
	return updatecheck.Load(path).Latest
}

// renderUpdateNotice returns the persistent footer line saying a newer release
// is known and how to get it, or "" when the cache holds nothing newer than
// this build.
//
// It gets a line of its own below the key hints, in the warning colour: it is
// the one thing in the footer that asks the operator to do something, and a
// hint chip among the others would read as "press this key". Being persistent
// is the point — a notice that expired after a few seconds would be gone long
// before the operator looked down at a dashboard they left open.
func (a *App) renderUpdateNotice() string {
	if a == nil || a.model == nil {
		return ""
	}
	latest := a.model.LatestVersion
	if !updatecheck.NewerAvailable(version.Version, latest) {
		return ""
	}

	text := fmt.Sprintf("update available: %s → %s — run 'apiary update'", version.Version, latest)
	// Same width discipline as the hints line above it: a notice that wrapped
	// would push the footer off the bottom of a short terminal, and the terminal
	// is where the layout is tightest.
	if w := a.model.width - 2; w > 8 && lipgloss.Width(text) > w {
		text = ansi.Truncate(text, w, "…")
	}
	return fitLine(StyleWarning.Render(" "+text), a.model.width)
}
