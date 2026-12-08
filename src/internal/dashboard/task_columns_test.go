package dashboard

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/orlandoburli/apiary/internal/config"
)

// The Tasks list's table is configurable from settings.dashboard.columns. These
// pin the two halves of that: what an unconfigured list must keep looking like
// (the layout it has always had, with a STATUS column that can finally be read),
// and that nothing an operator can write in apiary.yaml — a typo, a zero, an
// absurd width — can blank the list or push a column off screen.

func columnWidthPtr(n int) *int { return &n }

// appWithColumns builds a test app whose hive configures these columns. A nil
// map is the "no configuration at all" case, which must render the defaults.
func appWithColumns(w, h int, cols map[string]config.DashboardColumn) *App {
	a := newTestApp(w, h)
	a.cfg = &config.Config{Settings: config.Settings{Dashboard: config.DashboardSettings{Columns: cols}}}
	return a
}

// listBody returns the task list's rendered body lines with the box border and
// the ANSI styling stripped: line 0 is the header, the rest are task rows.
func listBody(out string) []string {
	var body []string
	for i, ln := range strings.Split(stripANSI(out), "\n") {
		if i == 0 || strings.HasPrefix(ln, "└") || ln == "" {
			continue
		}
		body = append(body, strings.TrimSuffix(strings.TrimPrefix(ln, "│"), "│"))
	}
	return body
}

func columnItems() []TaskItem {
	now := time.Date(2026, 6, 6, 9, 0, 0, 0, time.UTC)
	return []TaskItem{{
		TaskID: "T-1", Number: "ERP-42", Title: "payments incident",
		Status: "done", SourceStatus: "Waiting for QA",
		StepID: "implement", StepPosition: 1, StepTotal: 3, CompletedAt: &now,
	}}
}

// With no configuration every column shows, and STATUS is wide enough to hold
// the status names the sources actually emit — the reason this setting exists.
func TestTaskListColumns_DefaultsShowEveryColumn(t *testing.T) {
	a := newTestApp(100, 24) // cfg is nil here: the defaults must not need one
	a.model.tasksTab.History = columnItems()
	items := a.model.tasksTab.History

	cols := a.taskColumnWidths(items)
	if cols.number <= 0 || cols.title <= 0 || cols.step <= 0 || cols.status <= 0 || cols.when <= 0 {
		t.Fatalf("an unconfigured list must show all five columns, got %+v", cols)
	}
	if cols.status != taskStatusW {
		t.Errorf("default status width = %d, want %d", cols.status, taskStatusW)
	}
	if cols.status < 8 {
		t.Errorf("default status width = %d, want at least the 8 it has always had", cols.status)
	}

	body := listBody(a.renderTaskList(a.model.tasksTab, 12))
	if len(body) < 2 {
		t.Fatalf("expected a header and a row, got %d lines", len(body))
	}
	for _, label := range []string{"#", "TASK", "STEP", "STATUS", "WHEN"} {
		if !strings.Contains(body[0], label) {
			t.Errorf("header %q missing the %q column", body[0], label)
		}
	}
	// "Waiting for QA" is 14 chars: at the old 8-char column this was "Waiting…".
	if !strings.Contains(body[1], "Waiting for QA") {
		t.Errorf("row %q should show the whole source status at the default width", body[1])
	}
}

// A configured width is the column's width, and truncation follows it rather
// than the 8 chars the badge used to be pinned to.
func TestTaskListColumns_ConfiguredWidthIsHonoured(t *testing.T) {
	a := appWithColumns(100, 24, map[string]config.DashboardColumn{
		"status": {Width: columnWidthPtr(20)},
	})
	a.model.tasksTab.History = []TaskItem{{
		TaskID: "T-1", Number: "ERP-42", Title: "payments incident",
		Status: "running", SourceStatus: "In Review by the QA team",
	}}

	if got := a.taskColumnWidths(a.model.tasksTab.History).status; got != 20 {
		t.Fatalf("status column width = %d, want the configured 20", got)
	}
	row := listBody(a.renderTaskList(a.model.tasksTab, 12))[1]
	if !strings.Contains(row, "In Review by the QA") {
		t.Errorf("row %q should truncate at the configured width, not at 8", row)
	}
	if strings.Contains(row, "In Revi…") {
		t.Errorf("row %q still truncates to the old 8-char column", row)
	}
	if got := len([]rune(stripANSI(taskSourceStatusBadge(a.model.tasksTab.History[0], 20)))); got != 20 {
		t.Errorf("status cell width = %d, want 20", got)
	}
}

// A hidden column leaves no label behind and no hole in the rows, and the space
// it gave up goes to TASK — which is the column that can use it.
func TestTaskListColumns_HiddenColumnDisappears(t *testing.T) {
	items := columnItems()

	full := newTestApp(100, 24)
	full.model.tasksTab.History = items
	hidden := appWithColumns(100, 24, map[string]config.DashboardColumn{
		"step": {Hidden: true},
	})
	hidden.model.tasksTab.History = items

	if got := hidden.taskColumnWidths(items).step; got != 0 {
		t.Fatalf("hidden step column width = %d, want 0", got)
	}
	// The step column's width plus the separator it no longer needs.
	if got, want := hidden.taskColumnWidths(items).title, full.taskColumnWidths(items).title+taskStepW+1; got != want {
		t.Errorf("title width = %d, want %d: hiding a column must give its space to TASK", got, want)
	}

	body := listBody(hidden.renderTaskList(hidden.model.tasksTab, 12))
	if strings.Contains(body[0], "STEP") {
		t.Errorf("header %q still labels the hidden STEP column", body[0])
	}
	if strings.Contains(body[1], "implement 1/3") {
		t.Errorf("row %q still renders the hidden STEP cell", body[1])
	}
	// The remaining columns must still line up: WHEN starts at the same column
	// in the header and in the row. Offsets are measured in display columns,
	// since the selected row's cursor is a multi-byte rune.
	when := columnItems()[0].CompletedAt.Format("01-02 15:04")
	headerAt, rowAt := strings.Index(body[0], "WHEN"), strings.Index(body[1], when)
	if headerAt < 0 || rowAt < 0 {
		t.Fatalf("expected WHEN in the header and %q in the row:\n%s\n%s", when, body[0], body[1])
	}
	if h, r := lipgloss.Width(body[0][:headerAt]), lipgloss.Width(body[1][:rowAt]); h != r {
		t.Errorf("WHEN starts at column %d in the header and %d in the row; columns out of alignment:\n%s\n%s", h, r, body[0], body[1])
	}
}

// A width of zero or less is how an operator says "I do not want this column"
// without a second key.
func TestTaskListColumns_ZeroOrNegativeWidthHides(t *testing.T) {
	a := appWithColumns(100, 24, map[string]config.DashboardColumn{
		"status": {Width: columnWidthPtr(0)},
		"when":   {Width: columnWidthPtr(-3)},
	})
	a.model.tasksTab.History = columnItems()

	cols := a.taskColumnWidths(a.model.tasksTab.History)
	if cols.status != 0 || cols.when != 0 {
		t.Fatalf("zero/negative widths must hide the column, got status=%d when=%d", cols.status, cols.when)
	}
	body := listBody(a.renderTaskList(a.model.tasksTab, 12))
	for _, label := range []string{"STATUS", "WHEN"} {
		if strings.Contains(body[0], label) {
			t.Errorf("header %q still labels the hidden %s column", body[0], label)
		}
	}
	if !strings.Contains(body[1], "ERP-42") || !strings.Contains(body[1], "implement 1/3") {
		t.Errorf("row %q lost a column it should have kept", body[1])
	}
}

// A name that is not a column of this table is ignored rather than fatal: a typo
// in apiary.yaml must not cost the operator the list.
func TestTaskListColumns_UnknownColumnNameIgnored(t *testing.T) {
	a := appWithColumns(100, 24, map[string]config.DashboardColumn{
		"colunm": {Width: columnWidthPtr(5)},
		"bogus":  {Hidden: true},
	})
	a.model.tasksTab.History = columnItems()

	cols := a.taskColumnWidths(a.model.tasksTab.History)
	if cols.number <= 0 || cols.title <= 0 || cols.step <= 0 || cols.status <= 0 || cols.when <= 0 {
		t.Fatalf("an unknown column name must not hide anything, got %+v", cols)
	}
	body := listBody(a.renderTaskList(a.model.tasksTab, 12))
	if len(body) < 2 {
		t.Fatalf("expected a header and a row, got %d lines", len(body))
	}
	for _, label := range []string{"#", "TASK", "STEP", "STATUS", "WHEN"} {
		if !strings.Contains(body[0], label) {
			t.Errorf("header %q missing the %q column after an unknown name was configured", body[0], label)
		}
	}
}

// An absurd width is a config mistake, not a layout: it is capped so the table
// still renders and TASK keeps its floor.
func TestTaskListColumns_AbsurdWidthIsCapped(t *testing.T) {
	a := appWithColumns(100, 24, map[string]config.DashboardColumn{
		"status": {Width: columnWidthPtr(5000)},
		"step":   {Width: columnWidthPtr(4000)},
	})
	a.model.tasksTab.History = columnItems()

	cols := a.taskColumnWidths(a.model.tasksTab.History)
	inner := a.model.width - 2
	for name, w := range map[string]int{"number": cols.number, "step": cols.step, "status": cols.status, "when": cols.when} {
		if w < 1 {
			t.Errorf("%s width = %d, want a visible column to stay visible", name, w)
		}
		if w > inner {
			t.Errorf("%s width = %d, want it capped to the terminal's %d columns", name, w, inner)
		}
	}
	if cols.title < taskTitleFloorW {
		t.Errorf("title width = %d, want at least its floor of %d", cols.title, taskTitleFloorW)
	}
	// The box must still be framed: nothing may run past the right border.
	assertFramed(t, a.renderTaskList(a.model.tasksTab, 12), 100)
}

// A terminal too narrow to hold the layout must still render every column the
// operator asked for: the box clips the row, as it always has, rather than a
// column quietly disappearing.
func TestTaskListColumns_NarrowTerminalKeepsEveryColumn(t *testing.T) {
	a := newTestApp(30, 24)
	a.model.tasksTab.History = columnItems()

	cols := a.taskColumnWidths(a.model.tasksTab.History)
	if cols.number < 1 || cols.step < 1 || cols.status < 1 || cols.when < 1 {
		t.Fatalf("a narrow terminal must not hide a column, got %+v", cols)
	}
	if cols.title < taskTitleFloorW {
		t.Errorf("title width = %d, want at least its floor of %d", cols.title, taskTitleFloorW)
	}
}

// Hiding the title column is allowed too; the rest of the row must survive it.
func TestTaskListColumns_HiddenTitleKeepsTheRest(t *testing.T) {
	a := appWithColumns(100, 24, map[string]config.DashboardColumn{
		"title": {Hidden: true},
	})
	a.model.tasksTab.History = columnItems()

	if got := a.taskColumnWidths(a.model.tasksTab.History).title; got != 0 {
		t.Fatalf("hidden title column width = %d, want 0", got)
	}
	body := listBody(a.renderTaskList(a.model.tasksTab, 12))
	if strings.Contains(body[0], "TASK") {
		t.Errorf("header %q still labels the hidden TASK column", body[0])
	}
	if !strings.Contains(body[1], "ERP-42") || !strings.Contains(body[1], "Waiting for QA") {
		t.Errorf("row %q lost a column it should have kept", body[1])
	}
}
