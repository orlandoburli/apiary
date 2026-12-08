package db

import (
	"context"
	"testing"
	"time"

	"github.com/orlandoburli/apiary/internal/model"
)

// The status filter has to reach the source item's state, which lives in a JSON
// column, and fall back to the lifecycle state for a task whose source exposes
// none — the same precedence the dashboard's STATUS column renders with. A
// filter that disagreed with the column would hide rows the operator can see.
func TestListTasksPage_StatusFilter(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(t)
	store := c.InternalTasks()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	mk := func(id, title string, st model.TaskState, sourceState string, offset int) {
		t.Helper()
		task := &model.InternalTask{
			ID: id, Title: title, State: st,
			CreatedAt: base.Add(time.Duration(offset) * time.Minute),
			Metadata:  model.TaskMetadata{Source: "github", State: sourceState},
		}
		if err := store.CreateTask(ctx, task); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	mk("tk_open", "bound and live", model.TaskStateRunning, "open", 0)
	mk("tk_closed", "bound and settled", model.TaskStateDone, "closed", 1)
	mk("tk_jira", "bound to jira", model.TaskStateRunning, "In Review", 2)
	// No source state at all: the column falls back to the lifecycle state.
	mk("tk_spawned", "spawned", model.TaskStateFailed, "", 3)

	list := func(status string) []string {
		t.Helper()
		got, err := store.ListTasksPage(ctx, TaskListFilter{Status: status}, TaskCursor{}, 100)
		if err != nil {
			t.Fatalf("ListTasksPage(status=%q): %v", status, err)
		}
		return titles(got)
	}

	if got := list("open"); len(got) != 1 || got[0] != "bound and live" {
		t.Errorf("status=open = %v, want just the open source item", got)
	}
	if got := list("closed"); len(got) != 1 || got[0] != "bound and settled" {
		t.Errorf("status=closed = %v, want just the closed source item", got)
	}
	// Arbitrary third-party text must match verbatim — this is not a vocabulary
	// Apiary can normalise, so it is compared as it is stored.
	if got := list("In Review"); len(got) != 1 || got[0] != "bound to jira" {
		t.Errorf("status=In Review = %v, want just the jira task", got)
	}
	// A task with no source state falls back to its lifecycle state, and the
	// lifecycle state alone must not match a task that has a source state.
	if got := list("failed"); len(got) != 1 || got[0] != "spawned" {
		t.Errorf("status=failed = %v, want just the source-less task", got)
	}
	if got := list("running"); len(got) != 0 {
		t.Errorf("status=running = %v, want nothing: both running tasks have a source state", got)
	}
	if got := list(""); len(got) != 4 {
		t.Errorf("empty status = %v, want the unfiltered list", got)
	}
}

// A row whose metadata is not JSON must not abort a query that excludes it.
// Reading the source state with an unguarded json_extract would turn one
// unreadable legacy row into an empty Tasks list for every filter, including
// the ones that would never have returned it.
func TestListTasksPage_StatusFilterSurvivesUnreadableMetadata(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(t)
	store := c.InternalTasks()

	mk := func(id, title string, st model.TaskState) {
		t.Helper()
		task := &model.InternalTask{ID: id, Title: title, State: st}
		if err := store.CreateTask(ctx, task); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	mk("tk_bad", "legacy row", model.TaskStateDone)
	mk("tk_good", "healthy row", model.TaskStateRunning)
	if _, err := c.db.ExecContext(ctx, `UPDATE internal_tasks SET metadata = 'not json' WHERE id = 'tk_bad'`); err != nil {
		t.Fatalf("corrupt metadata: %v", err)
	}

	got, err := store.ListTasksPage(ctx, TaskListFilter{Status: "running"}, TaskCursor{}, 10)
	if err != nil {
		t.Fatalf("ListTasksPage over unreadable metadata: %v", err)
	}
	if len(got) != 1 || got[0].Title != "healthy row" {
		t.Errorf("status=running = %v, want the healthy row and no error", titles(got))
	}
}

// The status filter is one more AND alongside the others, and the cursor still
// walks the filtered set.
func TestListTasksPage_StatusFilterComposes(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(t)
	store := c.InternalTasks()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	mk := func(id, title string, offset int) {
		t.Helper()
		task := &model.InternalTask{
			ID: id, Title: title, State: model.TaskStateBlocked,
			CreatedAt: base.Add(time.Duration(offset) * time.Minute),
			Metadata:  model.TaskMetadata{Source: "github", State: "open"},
		}
		if err := store.CreateTask(ctx, task); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		if err := store.UpdateTaskStateReason(ctx, id, model.TaskStateBlocked, "approval"); err != nil {
			t.Fatalf("park %s: %v", id, err)
		}
	}
	mk("tk_gate", "parked on a gate", 0)
	mk("tk_other", "also open, not parked", 1)
	if err := c.SourceBindings().CreateBinding(ctx, &model.SourceBinding{
		TaskID: "tk_gate", SourceID: "github", SourceItemID: "1", SourceItemNumber: "#1",
	}); err != nil {
		t.Fatalf("bind: %v", err)
	}

	got, err := store.ListTasksPage(ctx, TaskListFilter{
		Status: "open", ApprovalsOnly: true, TicketsOnly: true,
	}, TaskCursor{}, 10)
	if err != nil {
		t.Fatalf("ListTasksPage: %v", err)
	}
	if len(got) != 1 || got[0].Title != "parked on a gate" {
		t.Errorf("combined filters = %v, want only the parked, bound, open task", titles(got))
	}
}
