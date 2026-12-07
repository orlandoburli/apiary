package dashboard

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	"github.com/orlandoburli/apiary/internal/version"
)

// The tab bar is where an operator answers "which build am I looking at"
// without leaving the dashboard, so the running version has to be on it — dev
// builds included, since "0.1.0-dev" is what is actually running.
func TestTabsShowCurrentVersion(t *testing.T) {
	a := newTestApp(120, 30)

	out := stripANSI(a.renderTabs())
	if !strings.Contains(out, "APIARY") {
		t.Fatalf("tab header lost the brand title: %q", out)
	}
	if !strings.Contains(out, version.Version) {
		t.Errorf("tab header should show the running version %q: %q", version.Version, out)
	}
}

// Nothing cached means nothing to say: the footer must stay the single hints
// line it has always been, or every dashboard without an update check would
// carry a permanently empty second row.
func TestFooterHasNoUpdateNoticeWithoutCachedLatest(t *testing.T) {
	a := newTestApp(100, 24)

	out := stripANSI(a.renderFooter())
	if strings.Contains(out, "update available") {
		t.Errorf("footer should carry no update notice when nothing is cached: %q", out)
	}
	if lines := strings.Count(out, "\n") + 1; lines != 1 {
		t.Errorf("footer = %d lines, want the single hints line: %q", lines, out)
	}
}

// A newer cached release is an action item, so it gets its own line naming both
// versions and what to run — a notice that only said "update available" would
// leave the operator to go and find out how.
func TestFooterShowsUpdateNoticeWhenNewer(t *testing.T) {
	a := newTestApp(100, 24)
	// Deliberately far ahead of anything a build could stamp, so the assertion
	// does not depend on the version this test binary was linked with.
	a.model.LatestVersion = "9999.0.0"

	out := stripANSI(a.renderFooter())
	if !strings.Contains(out, "update available") {
		t.Fatalf("footer should notice a newer release: %q", out)
	}
	for _, want := range []string{version.Version, "9999.0.0", "apiary update"} {
		if !strings.Contains(out, want) {
			t.Errorf("update notice missing %q: %q", want, out)
		}
	}
	if lines := strings.Count(out, "\n") + 1; lines != 2 {
		t.Errorf("footer = %d lines, want the hints line plus the notice: %q", lines, out)
	}
}

// The cache can hold a release that is not newer — the operator updated since
// the check, or the build is ahead of what GitHub last published. Telling them
// to update then would be actively wrong.
func TestFooterHidesUpdateNoticeWhenNotNewer(t *testing.T) {
	for _, latest := range []string{"0.0.1", version.Version} {
		a := newTestApp(100, 24)
		a.model.LatestVersion = latest

		out := stripANSI(a.renderFooter())
		if strings.Contains(out, "update available") {
			t.Errorf("footer should not suggest updating from %q to %q: %q", version.Version, latest, out)
		}
	}
}

// The notice is the line that must never wrap: it sits at the very bottom, so a
// wrapped one would push the footer out of a short terminal and take the key
// hints with it.
func TestUpdateNoticeKeepsFooterWidth(t *testing.T) {
	for _, w := range []int{20, 40, 60, 100} {
		a := newTestApp(w, 24)
		a.model.LatestVersion = "9999.0.0"

		for i, line := range strings.Split(a.renderFooter(), "\n") {
			if got := lipgloss.Width(line); got != w {
				t.Errorf("width %d: footer line %d is %d columns, want exactly %d: %q", w, i, got, w, stripANSI(line))
			}
		}
	}
}

// APIARY_NO_UPDATE_CHECK is the operator's opt-out from being told about
// updates. Nothing is fetched here, but a notice that stays on screen for as
// long as the dashboard is open is exactly the nagging they turned off.
func TestCachedLatestVersionHonoursOptOut(t *testing.T) {
	t.Setenv("APIARY_NO_UPDATE_CHECK", "1")
	if got := cachedLatestVersion(); got != "" {
		t.Errorf("cachedLatestVersion() = %q with the check disabled, want \"\"", got)
	}
}
