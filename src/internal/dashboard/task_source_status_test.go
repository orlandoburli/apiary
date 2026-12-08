package dashboard

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/orlandoburli/apiary/internal/db"
	"github.com/orlandoburli/apiary/internal/model"
)

// The Tasks list's STATUS column shows the bound source item's own status, so a
// GitHub issue reads open/closed and a Jira issue reads its status name. These
// pin the two things that can go wrong with that: the value must survive
// verbatim, and it must not be allowed to break the column it is given, because
// it is unbounded third-party text rather than one of Apiary's own states.
func TestTaskSourceStatusBadge_RendersSourceStatus(t *testing.T) {
	cases := map[string]string{
		"open":   "open",
		"closed": "closed",
	}
	for source, want := range cases {
		out := stripANSI(taskSourceStatusBadge(TaskItem{Status: "running", SourceStatus: source}, statusBadgeW))
		if !strings.Contains(out, want) {
			t.Errorf("taskSourceStatusBadge(SourceStatus=%q) = %q, want it to contain %q", source, out, want)
		}
		if got := lipgloss.Width(out); got != 8 {
			t.Errorf("taskSourceStatusBadge(SourceStatus=%q) width = %d, want the 8-char badge", source, got)
		}
	}
}

// A task with no source binding — or a source that exposes no status — has
// nothing to say in this column, so it must still show the lifecycle state the
// column used to show rather than an empty cell.
func TestTaskSourceStatusBadge_FallsBackToLifecycle(t *testing.T) {
	out := stripANSI(taskSourceStatusBadge(TaskItem{Status: "done"}, statusBadgeW))
	if !strings.Contains(out, "done") {
		t.Errorf("taskSourceStatusBadge(no source status) = %q, want the lifecycle badge 'done'", out)
	}
	if got := lipgloss.Width(out); got != 8 {
		t.Errorf("fallback badge width = %d, want the 8-char badge", got)
	}
}

// A source status longer than the column must be truncated, not rendered at
// full length: an unclipped "In Review by QA team" would push the row's WHEN
// column out of alignment for every row below it.
func TestTaskSourceStatusBadge_LongStatusStaysInColumn(t *testing.T) {
	out := stripANSI(taskSourceStatusBadge(TaskItem{Status: "running", SourceStatus: "In Review by QA team"}, statusBadgeW))
	if got := lipgloss.Width(out); got != 8 {
		t.Errorf("long source status width = %d, want it truncated to the 8-char badge (%q)", got, out)
	}
	if !strings.HasSuffix(strings.TrimRight(out, " "), "…") {
		t.Errorf("long source status %q should be visibly truncated with an ellipsis", out)
	}
	if !strings.HasPrefix(out, "In Revi") {
		t.Errorf("long source status %q should keep its leading characters, which carry the meaning", out)
	}
}

// The source status is already persisted on the InternalTask by the binder, so
// the list row only has to carry it through — and must leave it empty when the
// task has no source state, so the column falls back rather than rendering a
// blank over the lifecycle badge.
func TestTaskItemFromInternal_SourceStatus(t *testing.T) {
	created := time.Date(2026, 6, 6, 9, 0, 0, 0, time.UTC)

	bound := model.InternalTask{
		ID: "tk_1", Title: "Fix login", State: model.TaskStateRunning, CreatedAt: created,
		Metadata: model.TaskMetadata{Source: "github", State: "open"},
	}
	if got := taskItemFromInternal(bound, nil, nil).SourceStatus; got != "open" {
		t.Errorf("SourceStatus = %q, want the source item's state 'open'", got)
	}

	spawned := model.InternalTask{ID: "tk_2", Title: "spawned", State: model.TaskStateRunning, CreatedAt: created}
	if got := taskItemFromInternal(spawned, nil, nil).SourceStatus; got != "" {
		t.Errorf("SourceStatus = %q, want empty for a task whose source exposes no state", got)
	}
}

// End-to-end through the detail fetch glue: the source status must reach the
// detail panel too, since the list column no longer shows the lifecycle state
// and the panel is where both are shown side by side.
func TestFetchTaskDetailCarriesSourceStatus(t *testing.T) {
	ctx := context.Background()
	c, err := db.New(ctx, filepath.Join(t.TempDir(), "source-status.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	tk := &model.InternalTask{
		Title: "Payments incident", State: model.TaskStateRunning,
		CreatedAt: time.Date(2026, 6, 6, 9, 0, 0, 0, time.UTC),
		Metadata:  model.TaskMetadata{Source: "github", State: "closed"},
	}
	if err := c.InternalTasks().CreateTask(ctx, tk); err != nil {
		t.Fatalf("create task: %v", err)
	}

	a := &App{model: NewModel(), dbConn: c}
	msg := a.fetchTaskDetail(tk.ID, tk.ID)()
	dm, ok := msg.(taskDetailMsg)
	if !ok {
		t.Fatalf("expected taskDetailMsg, got %T", msg)
	}
	d := dm.detail
	if d == nil {
		t.Fatal("expected a synthesized detail for a task with no execution row")
	}
	if d.SourceStatus != "closed" {
		t.Errorf("detail SourceStatus = %q, want the source item's state 'closed'", d.SourceStatus)
	}
	// The lifecycle state is displaced in the list, not removed: the panel must
	// still show it, or Apiary's own workflow state would be invisible anywhere.
	if d.Status != "running" {
		t.Errorf("detail Status = %q, want the InternalTask state 'running'", d.Status)
	}

	a.model.width = 90
	tt := a.model.tasksTab
	tt.View = TaskViewDetail
	tt.Detail = d
	panel := stripANSI(strings.Join(a.taskDetailLines(tt), "\n"))
	for _, want := range []string{"Status", "Source", "closed", "running"} {
		if !strings.Contains(panel, want) {
			t.Errorf("task detail missing %q:\n%s", want, panel)
		}
	}
}
