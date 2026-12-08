package dashboard

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/orlandoburli/apiary/internal/config"
)

// statusFixtureApp is a Tasks list mixing source statuses, a source-less task
// and a task parked on an approval gate — the mix that makes each filter's
// contribution visible on its own.
func statusFixtureApp() *App {
	a := &App{
		model: NewModel(),
		cfg: &config.Config{Sources: []config.SourceConfig{
			{ID: "github", Type: "github"},
			{ID: "routines", Type: "plugin"},
		}},
	}
	a.model.activeTab = 1 // Tasks
	a.model.tasksTab.History = []TaskItem{
		{TaskID: "t-open", Status: "running", SourceStatus: "open",
			Bindings: []SourceBindingItem{{SourceID: "github"}}},
		{TaskID: "t-closed", Status: "done", SourceStatus: "closed",
			Bindings: []SourceBindingItem{{SourceID: "github"}}},
		{TaskID: "t-review", Status: "running", SourceStatus: "In Review",
			Bindings: []SourceBindingItem{{SourceID: "github"}}},
		// No source status: the column falls back to the lifecycle state.
		{TaskID: "t-spawned", Status: "failed",
			Bindings: []SourceBindingItem{{SourceID: "routines"}}},
		{TaskID: "t-gate", Status: "approval_waiting", SourceStatus: "open",
			Bindings: []SourceBindingItem{{SourceID: "github"}}},
	}
	return a
}

func taskIDs(items []TaskItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.TaskID)
	}
	return out
}

// The filter keeps rows whose STATUS column shows the chosen value — the source
// status when there is one, the lifecycle state when there is not. Filtering on
// the lifecycle state alone would keep a row whose column says something else.
func TestStatusFilterKeepsTheDisplayedStatus(t *testing.T) {
	a := statusFixtureApp()
	tt := a.model.tasksTab

	cases := map[string][]string{
		"open":      {"t-open", "t-gate"},
		"closed":    {"t-closed"},
		"In Review": {"t-review"},
		// The source-less task falls back to its lifecycle state, and a
		// lifecycle state must not match a row that has a source status.
		"failed":  {"t-spawned"},
		"running": nil,
	}
	for status, want := range cases {
		tt.StatusFilter = status
		got := taskIDs(a.filteredTasks(tt))
		if len(got) != len(want) {
			t.Fatalf("status %q = %v, want %v", status, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("status %q = %v, want %v", status, got, want)
			}
		}
	}

	tt.StatusFilter = ""
	if got := taskIDs(a.filteredTasks(tt)); len(got) != 5 {
		t.Fatalf("cleared filter = %v, want the whole list", got)
	}
}

// The filters are a strict AND: a row has to satisfy every one of them, which is
// what makes "approvals that are still open" a question the list can answer.
func TestStatusFilterComposesAsStrictAnd(t *testing.T) {
	a := statusFixtureApp()
	tt := a.model.tasksTab

	tt.StatusFilter = "open"
	tt.ApprovalsOnly = true
	if got := taskIDs(a.filteredTasks(tt)); len(got) != 1 || got[0] != "t-gate" {
		t.Fatalf("status+approvals = %v, want just the open gate", got)
	}

	tt.ApprovalsOnly = false
	tt.TicketsOnly = true
	if got := taskIDs(a.filteredTasks(tt)); len(got) != 2 || got[0] != "t-open" || got[1] != "t-gate" {
		t.Fatalf("status+tickets = %v, want the two open github-bound tasks", got)
	}

	// All three: only the open, github-bound, approval-parked task survives.
	tt.ApprovalsOnly = true
	if got := taskIDs(a.filteredTasks(tt)); len(got) != 1 || got[0] != "t-gate" {
		t.Fatalf("status+tickets+approvals = %v, want just t-gate", got)
	}

	// A status no row shows, combined with the others, is still empty rather
	// than falling back to one of the other filters.
	tt.StatusFilter = "closed"
	if got := a.filteredTasks(tt); len(got) != 0 {
		t.Fatalf("closed+tickets+approvals = %v, want nothing", taskIDs(got))
	}
}

// The filter has to reach the query, not just the loaded rows, or pagination
// would fetch pages of rows the in-memory predicate then hides.
func TestStatusFilterReachesTheQuery(t *testing.T) {
	a := statusFixtureApp()
	tt := a.model.tasksTab

	if got := a.taskListFilter(tt).Status; got != "" {
		t.Fatalf("default query filter Status = %q, want empty", got)
	}
	unfiltered := a.taskListFilterKey(tt)

	tt.StatusFilter = "In Review"
	f := a.taskListFilter(tt)
	if f.Status != "In Review" {
		t.Fatalf("query filter Status = %q, want the chosen status", f.Status)
	}
	if a.taskListFilterKey(tt) == unfiltered {
		t.Fatal("the filter key did not change, so a page for the old filter would be applied")
	}

	// The in-memory predicate and the SQL one are the same predicate: both go
	// through displayedTaskStatus.
	for _, it := range tt.History {
		inMemory := displayedTaskStatus(it) == tt.StatusFilter
		if inMemory != (f.Status == displayedTaskStatus(it)) {
			t.Fatalf("in-memory and query predicates disagree for %+v", it)
		}
	}
}

// Shift+F opens the picker over the statuses the list can show, and esc closes
// it without changing anything.
func TestStatusPickerOpensAndCloses(t *testing.T) {
	a := statusFixtureApp()
	a.noteTaskStatuses(a.model.tasksTab.History)

	a.handleKeyMsg(keyPress("F"))
	if !a.model.statusPickerActive {
		t.Fatal("F should open the status picker")
	}
	opts := a.model.statusPickerOpts
	if len(opts) == 0 || opts[0] != statusPickerAll {
		t.Fatalf("picker rows = %v, want the clear row first", opts)
	}
	// Every displayed status is offered, including the lifecycle state the
	// source-less task falls back to. The gate's own lifecycle state is not
	// offered: it has a source status, so that is what its column shows.
	for _, want := range []string{"open", "closed", "In Review", "failed"} {
		found := false
		for _, o := range opts {
			if o == want {
				found = true
			}
		}
		if !found {
			t.Errorf("picker is missing %q: %v", want, opts)
		}
	}
	if len(opts) != 5 {
		t.Errorf("picker rows = %v, want the clear row plus four distinct statuses", opts)
	}
	if !strings.Contains(stripANSI(a.renderStatusPicker("")), "Filter by status") {
		t.Error("the picker did not render")
	}

	a.handleKeyMsg(keyPress("esc"))
	if a.model.statusPickerActive {
		t.Fatal("esc should close the picker")
	}
	if a.model.tasksTab.StatusFilter != "" {
		t.Fatalf("esc must not set a filter, got %q", a.model.tasksTab.StatusFilter)
	}
}

// Choosing a row filters the list and re-queries from the first page; the clear
// row takes it back off.
func TestStatusPickerAppliesAndClears(t *testing.T) {
	a := statusFixtureApp()
	a.noteTaskStatuses(a.model.tasksTab.History)
	a.model.tasksTab.ListWindow = 5
	a.model.tasksTab.ListHasMore = true

	a.handleKeyMsg(keyPress("F"))
	// Row 0 is "all statuses"; the next row is the first sorted status.
	a.handleKeyMsg(keyPress("down"))
	if _, cmd := a.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil {
		t.Fatal("choosing a status should re-query the list")
	}
	if a.model.statusPickerActive {
		t.Fatal("choosing a row should close the picker")
	}
	chosen := a.model.tasksTab.StatusFilter
	if chosen == "" || chosen == statusPickerAll {
		t.Fatalf("StatusFilter = %q, want a real status", chosen)
	}
	if a.model.tasksTab.ListWindow != 0 || a.model.tasksTab.ListHasMore {
		t.Error("a filter change must forget the loaded pages")
	}
	if got := a.filteredTasks(a.model.tasksTab); len(got) == 0 {
		t.Fatalf("filter %q hid every row", chosen)
	}

	// Reopening offers the same statuses, not only the one now loaded — the
	// picker would otherwise be a filter you cannot change without clearing.
	a.handleKeyMsg(keyPress("F"))
	if len(a.model.statusPickerOpts) < 5 {
		t.Fatalf("picker rows after filtering = %v, want every status still offered",
			a.model.statusPickerOpts)
	}
	// It reopens on the status already in force, so the row to clear from is
	// the first one.
	if got := a.model.statusPickerOpts[a.model.statusPickerIdx]; got != chosen {
		t.Fatalf("picker reopened on %q, want the active status %q", got, chosen)
	}
	a.handleKeyMsg(keyPress("home"))
	if _, cmd := a.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter}); cmd == nil {
		t.Fatal("clearing the filter should re-query the list")
	}
	if a.model.tasksTab.StatusFilter != "" {
		t.Fatalf("the clear row left StatusFilter = %q", a.model.tasksTab.StatusFilter)
	}
}

// A source whose status is literally spelled "all statuses" must stay
// filterable. The picker's clear-the-filter row is identified by its POSITION
// (the first one), not by its text: comparing the text would make that
// source's status unreachable — both rows would clear the filter instead of
// one of them selecting it.
func TestStatusPickerClearRowIsIdentifiedByPositionNotText(t *testing.T) {
	a := &App{model: NewModel()}
	a.model.activeTab = 1 // Tasks
	tab := a.model.tasksTab
	tab.History = []TaskItem{
		{TaskID: "1", Status: "running", SourceStatus: "all statuses"},
		{TaskID: "2", Status: "running", SourceStatus: "open"},
	}
	a.noteTaskStatuses(tab.History)

	a.handleKeyMsg(keyPress("F"))
	if !a.model.statusPickerActive {
		t.Fatal("the picker should open")
	}
	opts := a.model.statusPickerOpts
	if len(opts) < 2 {
		t.Fatalf("picker rows = %v, want the clear row plus both statuses", opts)
	}
	if opts[statusPickerAllIndex] != statusPickerAll {
		t.Fatalf("row %d = %q, want the clear row %q", statusPickerAllIndex, opts[statusPickerAllIndex], statusPickerAll)
	}

	// The source's own "all statuses" sits at a later index and must be
	// selectable as a real status.
	idx := -1
	for i, o := range opts {
		if o == "all statuses" && i != statusPickerAllIndex {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.Fatalf("the source status %q is not offered as its own row: %v", "all statuses", opts)
	}

	a.model.statusPickerIdx = idx
	a.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEnter})
	if got := a.model.tasksTab.StatusFilter; got != "all statuses" {
		t.Errorf("StatusFilter = %q, want the source's own status %q", got, "all statuses")
	}
}

// The footer is the only discoverability the list has.
func TestFooterAdvertisesTheStatusFilter(t *testing.T) {
	a := statusFixtureApp()
	var found bool
	for _, f := range a.footerKeys() {
		if f.k == "F" && strings.Contains(f.d, "status") {
			found = true
		}
	}
	if !found {
		t.Fatalf("footer does not advertise the status filter: %+v", a.footerKeys())
	}
}

// An advertised key must not fail silently: with nothing loaded there is nothing
// to pick, and the list says so instead of doing nothing.
func TestStatusPickerWithNothingLoadedSaysSo(t *testing.T) {
	a := &App{model: NewModel()}
	a.model.activeTab = 1 // Tasks

	_, cmd := a.handleKeyMsg(keyPress("F"))
	if a.model.statusPickerActive {
		t.Fatal("the picker should not open with no statuses to offer")
	}
	if cmd == nil {
		t.Fatal("F with nothing loaded should say so rather than do nothing")
	}
	if msg, ok := cmd().(noticeMsg); !ok || msg.isErr || !strings.Contains(msg.text, "status") {
		t.Fatalf("notice = %#v, want a plain notice naming statuses", cmd())
	}
}

// The box title has to say which status is narrowing the list, or an empty or
// short list reads as "nothing is happening" rather than "nothing matches".
func TestTaskListTitleShowsTheStatusFilter(t *testing.T) {
	a := statusFixtureApp()
	a.model.width = 100
	tt := a.model.tasksTab
	tt.StatusFilter = "open"

	out := stripANSI(a.renderTaskList(tt, 20))
	if !strings.Contains(out, "status:open") {
		t.Fatalf("box title does not show the status filter:\n%s", out)
	}

	tt.StatusFilter = "no-such-status"
	out = stripANSI(a.renderTaskList(tt, 20))
	if !strings.Contains(out, "status:no-such-status") || !strings.Contains(out, "Shift+F") {
		t.Fatalf("the empty list does not say how to change the status filter:\n%s", out)
	}
}

// esc takes the status filter off again, so a filtered list is never a dead end.
func TestEscClearsTheStatusFilter(t *testing.T) {
	a := statusFixtureApp()
	tt := a.model.tasksTab
	tt.StatusFilter = "open"
	tt.FilterText = "login"

	if _, cmd := a.handleKeyMsg(tea.KeyMsg{Type: tea.KeyEsc}); cmd == nil {
		t.Fatal("esc should re-query once a filter is cleared")
	}
	if tt.StatusFilter != "" || tt.FilterText != "" {
		t.Fatalf("esc left StatusFilter=%q FilterText=%q", tt.StatusFilter, tt.FilterText)
	}
}

// An approval-only view must never claim nothing is waiting when a leftover
// status filter is what is hiding the gate.
func TestApprovalsEmptyMessageNamesTheStatusFilter(t *testing.T) {
	a := &App{model: NewModel()}
	tt := a.model.tasksTab
	tt.ApprovalsOnly = true
	tt.StatusFilter = "closed"
	tt.History = []TaskItem{{TaskID: "t1", Status: "approval_waiting", SourceStatus: "open"}}

	if got := a.filteredTasks(tt); len(got) != 0 {
		t.Fatalf("fixture should combine to an empty result, got %v", taskIDs(got))
	}
	got := a.approvalsEmptyMessage(tt)
	if strings.Contains(got, "Nothing is waiting") {
		t.Errorf("approvalsEmptyMessage() = %q, falsely claims nothing is waiting", got)
	}
	if !strings.Contains(got, "1") || !strings.Contains(got, "Shift+F") {
		t.Errorf("approvalsEmptyMessage() = %q, want the count and the Shift+F picker", got)
	}
}
