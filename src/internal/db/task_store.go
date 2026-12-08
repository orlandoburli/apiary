package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/orlandoburli/apiary/internal/model"
)

// InternalTaskStore persists InternalTask rows — the canonical, source-independent
// unit of work. It is a distinct type (not a Client method set) so its
// UpdateTaskState does not collide with the legacy Client.UpdateTaskState that
// operates on the old `tasks` table.
type InternalTaskStore struct {
	db *sql.DB
}

// InternalTasks returns a store bound to this client's database.
func (c *Client) InternalTasks() *InternalTaskStore {
	return &InternalTaskStore{db: c.db}
}

// NewInternalTaskStore wraps a raw *sql.DB. Used in tests.
func NewInternalTaskStore(db *sql.DB) *InternalTaskStore {
	return &InternalTaskStore{db: db}
}

// newID returns a lexicographically sortable, dependency-free identifier:
// a 48-bit millisecond timestamp prefix (sortable) plus 80 bits of randomness.
// This stands in for a ulid without pulling in an external library.
func newID() string {
	ts := uint64(time.Now().UnixMilli())
	var r [10]byte
	_, _ = rand.Read(r[:])
	return fmt.Sprintf("%012x%s", ts&0xFFFFFFFFFFFF, hex.EncodeToString(r[:]))
}

// CreateTask inserts a new InternalTask. If task.ID is empty a new ID is
// generated and written back to the struct. Metadata and Input are stored as
// JSON; a nil Input is stored as SQL NULL.
func (s *InternalTaskStore) CreateTask(ctx context.Context, task *model.InternalTask) error {
	return insertTask(ctx, s.db, task)
}

// insertTask writes a task row using the given executor (a *sql.DB or a *sql.Tx).
// It fills in a generated ID, timestamps, and the default state on the struct so
// the caller can read them back — notably to set SourceBinding.TaskID.
func insertTask(ctx context.Context, ex execer, task *model.InternalTask) error {
	if task.ID == "" {
		task.ID = newID()
	}
	now := time.Now()
	if task.CreatedAt.IsZero() {
		task.CreatedAt = now
	}
	task.UpdatedAt = now
	if task.State == "" {
		task.State = model.TaskStateRegistered
	}

	metaJSON, err := json.Marshal(task.Metadata)
	if err != nil {
		return fmt.Errorf("marshal task metadata: %w", err)
	}
	var inputJSON any
	if task.Input != nil {
		b, err := json.Marshal(task.Input)
		if err != nil {
			return fmt.Errorf("marshal task input: %w", err)
		}
		inputJSON = string(b)
	}

	_, err = ex.ExecContext(ctx, `
		INSERT INTO internal_tasks
		  (id, parent_task_id, title, description, input, state, metadata,
		   outstanding_workflows, created_at, updated_at, dedup_key)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, task.ID, nullStr(task.ParentTaskID), task.Title, nullStr(task.Description),
		inputJSON, string(task.State), string(metaJSON), task.OutstandingWorkflows,
		task.CreatedAt, task.UpdatedAt, nullStr(task.DedupKey))
	return err
}

// FindChildByDedupKey returns the child of parentTaskID whose dedup_key matches,
// or (nil, nil) when none exists. It backs the spawner's idempotency check: a
// re-run of the same decomposition resolves to the already-created child instead
// of spawning a duplicate. An empty dedupKey never matches (returns nil, nil) —
// only spawned tasks carry one. Backed by idx_internal_tasks_dedup.
func (s *InternalTaskStore) FindChildByDedupKey(ctx context.Context, parentTaskID, dedupKey string) (*model.InternalTask, error) {
	if dedupKey == "" {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, COALESCE(parent_task_id,''), title, COALESCE(description,''),
		       COALESCE(input,''), state, COALESCE(blocked_reason,''), COALESCE(metadata,''),
		       COALESCE(outstanding_workflows,0), created_at, updated_at
		FROM internal_tasks
		WHERE parent_task_id = ? AND dedup_key = ?
	`, parentTaskID, dedupKey)
	task, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task.DedupKey = dedupKey
	return task, nil
}

// GetTask fetches a task by ID, or (nil, nil) if not found.
func (s *InternalTaskStore) GetTask(ctx context.Context, id string) (*model.InternalTask, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, COALESCE(parent_task_id,''), title, COALESCE(description,''),
		       COALESCE(input,''), state, COALESCE(blocked_reason,''), COALESCE(metadata,''),
		       COALESCE(outstanding_workflows,0), created_at, updated_at
		FROM internal_tasks WHERE id = ?
	`, id)
	task, err := scanTask(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return task, err
}

// UpdateTaskState transitions a task to a new state.
func (s *InternalTaskStore) UpdateTaskState(ctx context.Context, id string, st model.TaskState) error {
	return s.UpdateTaskStateReason(ctx, id, st, "")
}

// UpdateTaskStateReason transitions a task, recording why when the state is
// 'blocked'. A task blocked on an approval and one blocked because its last
// attempt failed and another is due are the same state and differ only here
// (#465).
func (s *InternalTaskStore) UpdateTaskStateReason(ctx context.Context, id string, st model.TaskState, reason string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE internal_tasks SET state = ?, blocked_reason = ?, updated_at = ? WHERE id = ?
	`, string(st), nullStr(reason), time.Now(), id)
	return err
}

// UpdateTaskMetadata refreshes a source-bound task's title, description, and
// routing metadata (labels, state, source, type, priority) from the live source
// item. The SourceBinder calls it on every poll so Router.RouteAll matches the
// current source state — the apiary handoff flow advances a task by mutating its
// source item's labels, and routing must observe those changes. It does not touch
// state, input, or the outstanding-workflow counter.
func (s *InternalTaskStore) UpdateTaskMetadata(ctx context.Context, id, title, description string, meta model.TaskMetadata) error {
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("marshal task metadata: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE internal_tasks
		SET title = ?, description = ?, metadata = ?, updated_at = ?
		WHERE id = ?
	`, title, nullStr(description), string(metaJSON), time.Now(), id)
	return err
}

// IncrementOutstanding adds delta to a task's outstanding workflow counter and
// returns the new count. The dispatcher uses this at fan-out time (delta = N).
//
// A re-dispatch also reopens a finished task: when delta > 0 and the task sits in
// a terminal state ('done'/'failed'), the same UPDATE flips it back to 'running'.
// Multi-stage pipelines fan out across separate poll cycles (e.g. triage labels an
// issue, then a later poll matches the implementation workflow), so the counter
// drains to zero and completeTask marks the task terminal *between* stages. Without
// this reopen the task would read 'done' in the list while the next stage's
// instance is still running/waiting in the detail view. completeTask sets the real
// terminal state again once the new stage settles. The literals mirror
// model.TaskState ('done'/'failed'/'running').
//
// Reopening also bumps the task's generation: instances dispatched from here on
// belong to a new round, so HasFailedInstance stops counting earlier rounds'
// failures and a successful re-dispatch/escalation can settle the task as done.
// Both CASEs read the pre-update state, so the bump and the flip agree.
// taskReopenable matches a task that a new dispatch should reopen: one that has
// settled, or one waiting out a retry backoff. A task blocked on an approval or
// a CI wait must NOT match — it is alive, and reopening it would bump the
// generation underneath a run that is still going (#465).
const taskReopenable = `(
	state IN ('done','failed','canceled')
	OR (state = 'blocked' AND COALESCE(blocked_reason,'') = 'retry_backoff')
)`

func (s *InternalTaskStore) IncrementOutstanding(ctx context.Context, id string, delta int) (int, error) {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE internal_tasks
		SET outstanding_workflows = outstanding_workflows + ?,
		    generation = CASE WHEN ? > 0 AND `+taskReopenable+` THEN generation + 1 ELSE generation END,
		    state = CASE WHEN ? > 0 AND `+taskReopenable+` THEN 'running' ELSE state END,
		    blocked_reason = CASE WHEN ? > 0 AND `+taskReopenable+` THEN NULL ELSE blocked_reason END,
		    updated_at = ?
		WHERE id = ?
	`, delta, delta, delta, delta, time.Now(), id); err != nil {
		return 0, err
	}
	return s.outstanding(ctx, id)
}

// DecrementOutstanding subtracts one from a task's outstanding workflow counter
// (clamped at zero) and returns the new count. Called when a workflow instance
// reaches a terminal state. The UPDATE ... RETURNING runs as a single atomic
// statement so two sibling instances of the same task settling concurrently each
// observe a distinct post-decrement count — exactly one of them sees zero — which
// the engine relies on to fire the task completion hook exactly once.
func (s *InternalTaskStore) DecrementOutstanding(ctx context.Context, id string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		UPDATE internal_tasks
		SET outstanding_workflows = MAX(outstanding_workflows - 1, 0), updated_at = ?
		WHERE id = ?
		RETURNING outstanding_workflows
	`, time.Now(), id).Scan(&n)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return n, err
}

func (s *InternalTaskStore) outstanding(ctx context.Context, id string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(outstanding_workflows,0) FROM internal_tasks WHERE id = ?`, id).Scan(&n)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return n, err
}

// Generation returns the task's current dispatch generation. Queue
// idempotency keys include it so re-polls deduplicate one active round while a
// later explicit re-dispatch can enqueue a fresh job.
func (s *InternalTaskStore) Generation(ctx context.Context, id string) (int, error) {
	var generation int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(generation,0) FROM internal_tasks WHERE id=?`, id).Scan(&generation)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return generation, err
}

// BumpGeneration advances a task's dispatch generation by one and returns the new
// value. IncrementOutstanding bumps the generation implicitly, but only for a task
// sitting in done/failed — which a force-restarted task is not: it is typically
// still running, so its generation never moved and the queue's
// taskID:generation:routeID idempotency key stayed pinned to the terminal jobs of
// the round being restarted. Every re-dispatch then collapsed into "key already
// belongs to a terminal job" and no new run was ever created. An explicit restart
// is a new round by definition, so it bumps the generation unconditionally.
func (s *InternalTaskStore) BumpGeneration(ctx context.Context, id string) (int, error) {
	var generation int
	err := s.db.QueryRowContext(ctx, `
		UPDATE internal_tasks SET generation = COALESCE(generation,0) + 1, updated_at = ?
		WHERE id = ?
		RETURNING generation
	`, time.Now(), id).Scan(&generation)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return generation, err
}

// AdvanceGenerationForNewRound advances a task's dispatch generation by one and
// returns the new value.
//
// IncrementOutstanding bumps the generation implicitly, but only for a task
// that is reopenable — one that has settled, or one waiting out a retry
// backoff. A task blocked on *interrupted* is not in that set, and that left a
// hole: an interrupted task's round is over (its instance was interrupted), so
// the next poll's re-dispatch is a new round — but its generation never moved,
// so the queue's taskID:generation:routeID idempotency key stayed pinned to
// the terminal job of the interrupted round. Every re-dispatch then collapsed
// into "key already belongs to a terminal job" and no new run was ever
// created: the daemon retried the same dead key once a minute, forever.
//
// This is deliberately a separate call rather than a widening of
// taskReopenable: reopening a task also flips its state back to 'running' and
// clears its blocked reason, and an interrupted task must not be reopened
// that way — the instance that was interrupted is still on record, and the
// engine's own resume path decides what happens to it.
//
// The bump is unconditional, like BumpGeneration: the caller has already
// decided that this is a new round.
func (s *InternalTaskStore) AdvanceGenerationForNewRound(ctx context.Context, id string) (int, error) {
	var generation int
	err := s.db.QueryRowContext(ctx, `
		UPDATE internal_tasks SET generation = COALESCE(generation,0) + 1, updated_at = ?
		WHERE id = ?
		RETURNING generation
	`, time.Now(), id).Scan(&generation)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return generation, err
}

// DeleteTask removes a task row by ID. Workflow instances, bindings, and logs are
// removed by their own stores; this only drops the internal_tasks row. Deleting a
// non-existent id is a no-op (no error), so it is safe to call for orphaned cells.
func (s *InternalTaskStore) DeleteTask(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM internal_tasks WHERE id = ?`, id)
	return err
}

// ListTasksByState returns all tasks in the given state, oldest first.
func (s *InternalTaskStore) ListTasksByState(ctx context.Context, state model.TaskState) ([]model.InternalTask, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, COALESCE(parent_task_id,''), title, COALESCE(description,''),
		       COALESCE(input,''), state, COALESCE(blocked_reason,''), COALESCE(metadata,''),
		       COALESCE(outstanding_workflows,0), created_at, updated_at
		FROM internal_tasks WHERE state = ? ORDER BY created_at ASC
	`, string(state))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.InternalTask
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *task)
	}
	return out, rows.Err()
}

// TaskListFilter narrows a task listing. The zero value matches every task.
// It is evaluated in SQL so the dashboard's filters see the whole table, not
// only the page it has loaded.
type TaskListFilter struct {
	// Text is a case-insensitive substring matched against the task title, id
	// and state, and against the source item id / number of any binding.
	Text string
	// ApprovalsOnly keeps only tasks parked on a human approval gate.
	ApprovalsOnly bool
	// TicketsOnly keeps only tasks bound to a ticket-tracker source item.
	// NonTicketSources lists the configured source ids that are NOT ticket
	// trackers (routines, monitoring...); a binding to any other source counts
	// as a ticket, matching the dashboard's isTicketSource fallback for sources
	// the config does not know.
	TicketsOnly      bool
	NonTicketSources []string
	// Status keeps only tasks whose displayed status is exactly this value:
	// the bound source item's own state (metadata.State) when the task has one,
	// otherwise the lifecycle state. It is the same precedence the dashboard's
	// STATUS column renders with, so a status filter can never keep a row the
	// column disagrees with. Empty means no status filter.
	Status string
}

// TaskCursor marks the last row of a page so the next page can continue after
// it. The zero value means "from the newest row".
type TaskCursor struct {
	CreatedAt time.Time
	ID        string
}

// ListTasks returns the most recent internal tasks across all states, newest
// first. limit <= 0 defaults to 100. It backs the dashboard Tasks tab, which
// surfaces the InternalTask as the primary unit (not per-execution rows).
func (s *InternalTaskStore) ListTasks(ctx context.Context, limit int) ([]model.InternalTask, error) {
	return s.ListTasksPage(ctx, TaskListFilter{}, TaskCursor{}, limit)
}

// ListTasksPage returns one page of internal tasks matching filter, newest
// first, starting immediately after cursor (or from the newest row for the zero
// cursor). limit <= 0 defaults to 100.
//
// Rows order by (created_at DESC, id DESC): ties break on id (a ULID, so also
// time-ordered), which makes the order total so consecutive pages neither skip
// nor repeat a row while new tasks keep arriving at the head of the list.
func (s *InternalTaskStore) ListTasksPage(ctx context.Context, filter TaskListFilter, cursor TaskCursor, limit int) ([]model.InternalTask, error) {
	if limit <= 0 {
		limit = 100
	}
	where := []string{"1=1"}
	var args []any
	if cursor.ID != "" {
		where = append(where, "(t.created_at < ? OR (t.created_at = ? AND t.id < ?))")
		args = append(args, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
	}
	if filter.ApprovalsOnly {
		where = append(where, "(t.state = 'approval_waiting' OR (t.state = 'blocked' AND t.blocked_reason = 'approval'))")
	}
	if filter.TicketsOnly {
		clause := "EXISTS (SELECT 1 FROM source_bindings b WHERE b.task_id = t.id"
		if len(filter.NonTicketSources) > 0 {
			clause += " AND b.source_id NOT IN (" + placeholders(len(filter.NonTicketSources)) + ")"
			for _, id := range filter.NonTicketSources {
				args = append(args, id)
			}
		}
		where = append(where, clause+")")
	}
	if filter.Text != "" {
		pat := "%" + escapeLike(strings.ToLower(filter.Text)) + "%"
		where = append(where, `(LOWER(t.title) LIKE ? ESCAPE '\' OR LOWER(t.id) LIKE ? ESCAPE '\' OR LOWER(t.state) LIKE ? ESCAPE '\'
		   OR EXISTS (SELECT 1 FROM source_bindings b WHERE b.task_id = t.id
		              AND (LOWER(b.source_item_id) LIKE ? ESCAPE '\' OR LOWER(COALESCE(b.source_item_number,'')) LIKE ? ESCAPE '\')))`)
		args = append(args, pat, pat, pat, pat, pat)
	}
	if filter.Status != "" {
		// The source state lives in a JSON column, so it is read with
		// json_extract rather than compared as text. json_valid guards the read:
		// a row whose metadata is not JSON (or is NULL) must fall back to the
		// lifecycle state rather than abort the whole query, and SQLite evaluates
		// CASE branches lazily so the guarded json_extract never runs on it.
		where = append(where, `COALESCE(NULLIF(CASE WHEN json_valid(t.metadata)
		                                              THEN json_extract(t.metadata, '$.State') END, ''), t.state) = ?`)
		args = append(args, filter.Status)
	}
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, `
		SELECT t.id, COALESCE(t.parent_task_id,''), t.title, COALESCE(t.description,''),
		       COALESCE(t.input,''), t.state, COALESCE(t.blocked_reason,''), COALESCE(t.metadata,''),
		       COALESCE(t.outstanding_workflows,0), t.created_at, t.updated_at
		FROM internal_tasks t
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY t.created_at DESC, t.id DESC LIMIT ?
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectTasks(rows)
}

// placeholders returns n comma-separated SQL placeholders.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// escapeLike escapes the LIKE wildcards in a literal so it matches itself
// under ESCAPE '\'.
func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// collectTasks scans every remaining row of a task query.
func collectTasks(rows *sql.Rows) ([]model.InternalTask, error) {
	var out []model.InternalTask
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *task)
	}
	return out, rows.Err()
}

// ListChildTasks returns a task's direct children (spawned tasks), oldest first.
// Backed by idx_internal_tasks_parent.
func (s *InternalTaskStore) ListChildTasks(ctx context.Context, parentTaskID string) ([]model.InternalTask, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, COALESCE(parent_task_id,''), title, COALESCE(description,''),
		       COALESCE(input,''), state, COALESCE(blocked_reason,''), COALESCE(metadata,''),
		       COALESCE(outstanding_workflows,0), created_at, updated_at
		FROM internal_tasks WHERE parent_task_id = ? ORDER BY created_at ASC
	`, parentTaskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.InternalTask
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *task)
	}
	return out, rows.Err()
}

// GetTaskAncestors is a Client-level convenience so the workflow engine can
// resolve a task's lineage (for task-memory recall) through the same Store it
// already holds, mirroring ListBindingsByTask.
func (c *Client) GetTaskAncestors(ctx context.Context, id string) ([]model.InternalTask, error) {
	return c.InternalTasks().GetTaskAncestors(ctx, id)
}

// GetTaskAncestors returns the task's lineage from root to the task itself
// (root first, the task last), walking parent_task_id via a recursive CTE. The
// depth cap (32) is cheap insurance against an accidental cycle. For a root task
// the slice has a single element (the task). Empty if the id is unknown.
func (s *InternalTaskStore) GetTaskAncestors(ctx context.Context, id string) ([]model.InternalTask, error) {
	rows, err := s.db.QueryContext(ctx, `
		WITH RECURSIVE anc(id, parent_task_id, title, description, input, state, blocked_reason,
		                    metadata, outstanding_workflows, created_at, updated_at, depth) AS (
			SELECT id, parent_task_id, title, description, input, state, blocked_reason,
			       metadata, outstanding_workflows, created_at, updated_at, 0
			FROM internal_tasks WHERE id = ?
			UNION ALL
			SELECT t.id, t.parent_task_id, t.title, t.description, t.input, t.state, t.blocked_reason,
			       t.metadata, t.outstanding_workflows, t.created_at, t.updated_at, anc.depth + 1
			FROM internal_tasks t
			JOIN anc ON t.id = anc.parent_task_id
			WHERE anc.depth < 32
		)
		SELECT id, COALESCE(parent_task_id,''), title, COALESCE(description,''),
		       COALESCE(input,''), state, COALESCE(blocked_reason,''), COALESCE(metadata,''),
		       COALESCE(outstanding_workflows,0), created_at, updated_at
		FROM anc ORDER BY depth DESC
	`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.InternalTask
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *task)
	}
	return out, rows.Err()
}

func scanTask(s scanner) (*model.InternalTask, error) {
	var (
		task      model.InternalTask
		inputJSON string
		metaJSON  string
		state     string
	)
	if err := s.Scan(&task.ID, &task.ParentTaskID, &task.Title, &task.Description,
		&inputJSON, &state, &task.BlockedReason, &metaJSON, &task.OutstandingWorkflows,
		&task.CreatedAt, &task.UpdatedAt); err != nil {
		return nil, err
	}
	task.State = model.TaskState(state)
	if metaJSON != "" {
		if err := json.Unmarshal([]byte(metaJSON), &task.Metadata); err != nil {
			return nil, fmt.Errorf("unmarshal task metadata: %w", err)
		}
	}
	if inputJSON != "" {
		if err := json.Unmarshal([]byte(inputJSON), &task.Input); err != nil {
			return nil, fmt.Errorf("unmarshal task input: %w", err)
		}
	}
	return &task, nil
}
