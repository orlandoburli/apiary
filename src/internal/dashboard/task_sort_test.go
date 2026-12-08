package dashboard

import (
	"reflect"
	"strings"
	"testing"
)

// TestFilteredTasksSortStableOnTies guards against a regression where the sort
// comparator was not a valid strict weak ordering for descending order: it
// negated the "less" boolean, so two equal elements compared true in BOTH
// directions. sort.SliceStable then reshuffled ties on every pass, so a list
// re-sorted on each refresh tick never settled (status-desc was the worst case
// because statuses tie constantly). Re-sorting must be idempotent.
func TestFilteredTasksSortStableOnTies(t *testing.T) {
	mk := func() *TasksTab {
		return &TasksTab{
			SortField: "status",
			SortAsc:   false, // descending — the broken direction
			History: []TaskItem{
				{Number: "1", Status: "running"},
				{Number: "2", Status: "done"},
				{Number: "3", Status: "running"},
				{Number: "4", Status: "done"},
				{Number: "5", Status: "running"},
			},
		}
	}
	a := &App{model: NewModel()}

	first := a.filteredTasks(mk())

	// Statuses must be in descending order.
	for i := 1; i < len(first); i++ {
		if first[i-1].Status < first[i].Status {
			t.Fatalf("not sorted desc: %q before %q", first[i-1].Status, first[i].Status)
		}
	}

	// Re-sorting the same input must yield the identical order every time.
	for n := 0; n < 5; n++ {
		got := a.filteredTasks(mk())
		var gotNums, wantNums []string
		for _, it := range got {
			gotNums = append(gotNums, it.Number)
		}
		for _, it := range first {
			wantNums = append(wantNums, it.Number)
		}
		if !reflect.DeepEqual(gotNums, wantNums) {
			t.Fatalf("sort not idempotent on ties: pass %d got %v, want %v", n, gotNums, wantNums)
		}
	}
}

// The STATUS column shows the bound source item's own status, so sorting on the
// lifecycle state ordered the list by something the operator cannot see: a
// "closed" issue and an "open" one both read "running" to the comparator and
// landed wherever the stable sort happened to put them.
func TestFilteredTasksSortsByDisplayedStatus(t *testing.T) {
	// Deliberately inverted: the lifecycle states run the other way from the
	// source statuses, so sorting by the wrong one is visible as a wrong order.
	a := &App{model: NewModel()}
	tab := &TasksTab{
		SortField: "status",
		SortAsc:   true,
		History: []TaskItem{
			{Number: "1", Status: "running", SourceStatus: "closed"},
			{Number: "2", Status: "done", SourceStatus: "open"},
			{Number: "3", Status: "failed", SourceStatus: "In Review"},
		},
	}

	got := a.filteredTasks(tab)
	var order []string
	for _, it := range got {
		order = append(order, displayedTaskStatus(it))
	}
	want := []string{"In Review", "closed", "open"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("sorted by %v, want %v (the source statuses the column shows)", order, want)
	}
}

// A task with no source status falls back to the lifecycle badge in the column,
// so it has to fall back to the lifecycle state in the sort too — and to nothing
// else. The precedence is taskSourceStatusBadge's, verbatim.
func TestFilteredTasksSortFallsBackToLifecycleState(t *testing.T) {
	a := &App{model: NewModel()}
	tab := &TasksTab{
		SortField: "status",
		SortAsc:   true,
		History: []TaskItem{
			{Number: "1", Status: "running", SourceStatus: "open"},
			{Number: "2", Status: "blocked"}, // no source status: sorts as "blocked"
			{Number: "3", Status: "queued"},  // no source status: sorts as "queued"
			{Number: "4", Status: "done", SourceStatus: "closed"},
		},
	}

	got := a.filteredTasks(tab)
	var order []string
	for _, it := range got {
		order = append(order, displayedTaskStatus(it))
	}
	want := []string{"blocked", "closed", "open", "queued"}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("sorted by %v, want %v", order, want)
	}
}

// The sort key must be exactly the precedence the column renders with, or the
// list keeps ordering by one thing while showing another.
func TestDisplayedTaskStatusMatchesTheBadgePrecedence(t *testing.T) {
	cases := []struct {
		it   TaskItem
		want string
	}{
		{TaskItem{Status: "running", SourceStatus: "open"}, "open"},
		{TaskItem{Status: "running", SourceStatus: "In Review"}, "In Review"},
		// A source status wins even when the lifecycle state would sort elsewhere.
		{TaskItem{Status: "done", SourceStatus: "open"}, "open"},
		// No source status at all: the lifecycle state, which is what
		// taskSourceStatusBadge falls back to rendering.
		{TaskItem{Status: "approval_waiting"}, "approval_waiting"},
		{TaskItem{Status: "done"}, "done"},
	}
	for _, tc := range cases {
		if got := displayedTaskStatus(tc.it); got != tc.want {
			t.Errorf("displayedTaskStatus(%+v) = %q, want %q", tc.it, got, tc.want)
		}
		// The badge must have made the same choice: a source status takes the
		// column (truncated to its width, so only its leading characters are
		// checked), and its absence leaves the lifecycle badge there.
		badge := strings.TrimSpace(stripANSI(taskSourceStatusBadge(tc.it, statusBadgeW)))
		if tc.it.SourceStatus != "" {
			head := string([]rune(tc.it.SourceStatus)[:4])
			if !strings.HasPrefix(badge, head) {
				t.Errorf("badge %q does not show the source status %q", badge, tc.it.SourceStatus)
			}
		} else if badge == "" {
			t.Errorf("badge is blank for %+v", tc.it)
		}
	}
}

// Ties are still ties: two tasks showing the same status must keep their
// relative order, so a list refreshed on a tick does not reshuffle.
func TestFilteredTasksSortByDisplayedStatusIsStableOnTies(t *testing.T) {
	mk := func() *TasksTab {
		return &TasksTab{
			SortField: "status",
			SortAsc:   false,
			History: []TaskItem{
				{Number: "1", Status: "running", SourceStatus: "open"},
				{Number: "2", Status: "done", SourceStatus: "open"},
				{Number: "3", Status: "failed", SourceStatus: "open"},
				{Number: "4", Status: "queued", SourceStatus: "closed"},
			},
		}
	}
	a := &App{model: NewModel()}
	first := a.filteredTasks(mk())
	var want []string
	for _, it := range first {
		want = append(want, it.Number)
	}
	if !reflect.DeepEqual(want, []string{"1", "2", "3", "4"}) {
		t.Fatalf("ties reordered: %v, want the original order", want)
	}
	for n := 0; n < 5; n++ {
		var got []string
		for _, it := range a.filteredTasks(mk()) {
			got = append(got, it.Number)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("sort not idempotent on ties: pass %d got %v, want %v", n, got, want)
		}
	}
}

// The s / S cycle's "status" field has to be the one that now means the
// displayed status — the cycle is how an operator reaches the sort at all, so a
// cycle that landed on a differently-behaving field would be the same bug under
// another name.
// The STEP column replaced the AGENT column, and the sort field followed it.
// Sorting by the old field sorted by nothing: a list row carries no agent, so
// every comparison was between two empty strings and the order never changed
// while the box title claimed it did.
func TestFilteredTasksSortsByStep(t *testing.T) {
	a := &App{model: NewModel()}
	a.model.activeTab = 1 // Tasks
	tab := a.model.tasksTab
	tab.History = []TaskItem{
		{TaskID: "1", Title: "Zebra", Status: "running", StepID: "review"},
		{TaskID: "2", Title: "Apple", Status: "running", StepID: "build"},
		{TaskID: "3", Title: "Mango", Status: "running", StepID: "deploy"},
	}
	tab.SortField = "step"
	tab.SortAsc = true

	var order []string
	for _, it := range a.filteredTasks(tab) {
		order = append(order, it.StepID)
	}
	if !reflect.DeepEqual(order, []string{"build", "deploy", "review"}) {
		t.Fatalf("sorted by %v, want the steps the column shows", order)
	}

	// The old field name still sorts the same way, so a list sorted before the
	// rename is not stranded on a sort that does nothing.
	tab.SortField = "agent"
	order = nil
	for _, it := range a.filteredTasks(tab) {
		order = append(order, it.StepID)
	}
	if !reflect.DeepEqual(order, []string{"build", "deploy", "review"}) {
		t.Fatalf("the old field name sorted by %v, want the same order", order)
	}
}

// The sort keys are only usable if the cycle names them what they sort by.
func TestSortKeyCycleStepsThroughStep(t *testing.T) {
	a := &App{model: NewModel()}
	a.model.activeTab = 1 // Tasks
	tab := a.model.tasksTab

	a.handleKeyMsg(keyPress("S")) // status
	a.handleKeyMsg(keyPress("S")) // step
	if tab.SortField != "step" {
		t.Fatalf("the cycle landed on %q, want step", tab.SortField)
	}
}

// The footer is the only discoverability the list has.
func TestFooterAdvertisesTheSortKeys(t *testing.T) {
	a := &App{model: NewModel()}
	a.model.activeTab = 1 // Tasks
	a.model.tasksTab.View = TaskViewList

	var foundS, foundSShift bool
	for _, f := range a.footerKeys() {
		if f.k == "s" {
			foundS = true
		}
		if f.k == "S" {
			foundSShift = true
		}
	}
	if !foundS || !foundSShift {
		t.Fatalf("the footer does not advertise the sort keys: %+v", a.footerKeys())
	}
}

func TestSortKeyCycleLandsOnDisplayedStatus(t *testing.T) {
	a := &App{model: NewModel()}
	a.model.activeTab = 1 // Tasks
	tab := a.model.tasksTab
	tab.History = []TaskItem{
		{TaskID: "1", Status: "running", SourceStatus: "closed"},
		{TaskID: "2", Status: "done", SourceStatus: "open"},
	}

	// s from the default (time) sort goes straight to status, ascending.
	a.handleKeyMsg(keyPress("s"))
	if tab.SortField != "status" || !tab.SortAsc {
		t.Fatalf("s set SortField=%q SortAsc=%v, want status ascending", tab.SortField, tab.SortAsc)
	}
	var order []string
	for _, it := range a.filteredTasks(tab) {
		order = append(order, it.SourceStatus)
	}
	if !reflect.DeepEqual(order, []string{"closed", "open"}) {
		t.Fatalf("s sorted by %v, want the displayed statuses", order)
	}

	// S from the default also lands on status.
	tab.SortField = ""
	a.handleKeyMsg(keyPress("S"))
	if tab.SortField != "status" {
		t.Fatalf("S set SortField=%q, want status", tab.SortField)
	}
	order = nil
	for _, it := range a.filteredTasks(tab) {
		order = append(order, it.SourceStatus)
	}
	if !reflect.DeepEqual(order, []string{"closed", "open"}) {
		t.Fatalf("S sorted by %v, want the displayed statuses", order)
	}
}
