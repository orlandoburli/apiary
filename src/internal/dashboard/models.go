package dashboard

import (
	"time"

	"github.com/orlandoburli/apiary/internal/db"
)

// Model holds the state for the dashboard TUI.
type Model struct {
	activeTab      int
	tabs           []string
	overviewTab    *OverviewTab
	tasksTab       *TasksTab
	agentsTab      *AgentsTab
	runningTab     *RunningTab
	usageTab       *UsageTab
	logsTab        *LogsTab
	workflowsTab   *WorkflowsTab
	width          int
	height         int
	lastRefresh    time.Time
	lastTabRefresh map[int]time.Time // Track refresh per tab
	loading        bool              // Show loading state
	tickCount      int               // refresh ticks elapsed; throttles the heavier logs refresh
	spinnerFrame   int               // advances on the fast spinner tick; animates loading indicators

	confirmAction string // "restart" or "clear" or "stop" when awaiting confirmation
	confirmTaskID string

	// metricsWindow is how far back the Overview and Workflows figures look.
	// One value for both tabs: they are read side by side ("are we busy" and
	// "what is the work"), and a window that differed between them would make
	// the same history look different depending on which tab was open.
	metricsWindow MetricsWindow

	// Manual workflow picker (W). Unlike confirmAction's yes/no prompt this one
	// selects among the configured workflows, then starts the chosen one on the
	// task that was focused when it opened — or standalone, with no source item.
	pickerActive     bool
	pickerIdx        int
	pickerTaskID     string // focused task at open time; empty means nothing was focused
	pickerStandalone bool   // run with no source item even though one is focused

	// Status filter picker (Shift+F on the Tasks list). Same dialog treatment as
	// the workflow picker, over the statuses the list can actually show.
	statusPickerActive bool
	statusPickerIdx    int
	statusPickerOpts   []string // row 0 is "all statuses"; the rest are TasksTab.StatusChoices

	// Approval sheet (a, y, or n on a parked request). Renders the request's
	// declared outcomes and fields, takes an optional reason, and posts decision
	// + outcome + values + feedback in one response. See approval_form.go.
	approvalActive   bool
	approvalReq      *db.ApprovalRequest
	approvalOutcomes []db.ApprovalOutcome // the gate's answers; the implicit pair when undeclared
	approvalOutcome  int                  // the radio selection, which is what gets submitted
	approvalCursor   int                  // the ▶ row; space moves it into approvalOutcome
	approvalFocus    int                  // which section owns the cursor (approvalFocus*)
	approvalIdx      int                  // cursor over the field rows
	approvalVals     map[string]any       // committed values, by field name
	approvalDraft    map[string]string    // in-progress text for typed fields
	approvalReason   string               // the optional free-text reason, sent as feedback
	approvalErr      string               // local validation message, cleared on edit
	approvalMsg      []string             // the request's message, markdown-rendered once on open

	// Question sheet (an ask_human question from a running agent). Same shell as
	// the approval sheet, and auto-opened when it will not interrupt an overlay.
	// See question_sheet.go.
	pendingQuestions []db.AgentQuestion // newest first, as the store returns them
	questionActive   bool
	question         *db.AgentQuestion
	questionMsg      []string // the agent's question, markdown-rendered once on open
	questionFocus    int      // which section owns the cursor (questionFocus*)
	questionCursor   int      // ▶ over the option rows; equals the selection
	questionOption   int      // chosen option, or -1 when the answer is typed text
	questionAnswer   string
	questionNote     string
	questionErr      string // daemon's message when a submit failed
	// questionSnoozed holds the questions the operator explicitly put aside.
	// Without it, `esc` would be undone by the very next two-second poll: "later"
	// would mean "immediately", and a modal that reopens every tick is impossible
	// to work around. A question is un-snoozed by pressing `?`, and a new question
	// (an id that is not in here) still auto-opens.
	questionSnoozed map[string]bool

	// Metrics help overlay (H) on the two tabs that print duration figures.
	// metricsHelpScroll is its first visible body line; the copy is longer than
	// a short terminal, so the rest is reached by scrolling rather than clipped.
	// See metrics_help.go.
	metricsHelpActive bool
	metricsHelpScroll int

	notice      string    // one-line result banner for the last IPC action
	noticeIsErr bool      // render the banner as an error
	noticeUntil time.Time // banner expiry; zero means no banner

	// LatestVersion is the newest release the CLI's once-a-day update check has
	// already cached, or "" when nothing is known. It is read once at startup
	// (see cachedLatestVersion) and never fetched from here, so the footer
	// notice can only appear once some CLI invocation has refreshed the cache.
	LatestVersion string
}

// MetricsWindow is the look-back over which the Overview and Workflows tabs
// measure their figures.
//
// The choices are deliberately long. These tabs answer "how is the hive doing",
// and a single day is too short to answer it: one quiet morning is not a trend,
// and a workflow that runs weekly is invisible in a 24-hour window. The store
// holds weeks of history precisely so the window can be wide.
type MetricsWindow int

const (
	// MetricsWindowLast7Days is the default, and the zero value, so a model
	// built without NewModel still starts on a sensible window. A week is the
	// narrowest window that can show a daily rhythm at all.
	MetricsWindowLast7Days MetricsWindow = iota
	MetricsWindowLast30Days
	MetricsWindowLast90Days
	// MetricsWindowAllTime has no lower bound: everything the store holds. The
	// store resolves its rate denominator to the first execution, so an
	// all-time rate is not divided by two thousand years.
	MetricsWindowAllTime
)

// Label names the window mid-sentence, as the headers print it:
// "Tasks (last 30 days)", "Runs (all time)".
func (w MetricsWindow) Label() string {
	switch w {
	case MetricsWindowLast30Days:
		return "last 30 days"
	case MetricsWindowLast90Days:
		return "last 90 days"
	case MetricsWindowAllTime:
		return "all time"
	default:
		return "last 7 days"
	}
}

// ShortLabel is the window in the fewest columns, for a box title that would
// otherwise overrun a narrow terminal. The body headers still spell the window
// out, so a figure is never left with its window unstated.
func (w MetricsWindow) ShortLabel() string {
	switch w {
	case MetricsWindowLast30Days:
		return "30d"
	case MetricsWindowLast90Days:
		return "90d"
	case MetricsWindowAllTime:
		return "all"
	default:
		return "7d"
	}
}

// Start resolves the window to the lower bound the store queries are given, as
// seen from now. Both metric fetches call this one helper: duplicated date math
// is how a header and the figures under it start disagreeing.
//
// All time is the zero time, which the store reads as "no lower bound". The
// trailing windows are exact hour counts rather than calendar days: "last 7
// days" should mean 168 hours whatever the time zone does with a month
// boundary.
func (w MetricsWindow) Start(now time.Time) time.Time {
	switch w {
	case MetricsWindowLast30Days:
		return now.Add(-30 * 24 * time.Hour)
	case MetricsWindowLast90Days:
		return now.Add(-90 * 24 * time.Hour)
	case MetricsWindowAllTime:
		return time.Time{}
	default:
		return now.Add(-7 * 24 * time.Hour)
	}
}

// Next is the window one press of `w` moves to. The ring widens in the order
// the docs list, then starts again at the week; an unrecognised value lands on
// the default rather than stranding the key.
func (w MetricsWindow) Next() MetricsWindow {
	switch w {
	case MetricsWindowLast7Days:
		return MetricsWindowLast30Days
	case MetricsWindowLast30Days:
		return MetricsWindowLast90Days
	case MetricsWindowLast90Days:
		return MetricsWindowAllTime
	default:
		return MetricsWindowLast7Days
	}
}

// AgentCount is one agent's live worker usage in the Overview's agent list.
type AgentCount struct {
	ID         string
	Running    int
	MaxWorkers int
}

// OverviewTab shows dispatcher status, live activity, and how long work took in
// the selected metrics window (see MetricsWindow).
//
// The windowed part is a set of duration distributions, not a tally: "how long
// does a run take" is the question the hive has to answer, and counting tasks
// says nothing about it. Counts survive only as sample sizes, because a
// percentile without its N is not interpretable.
type OverviewTab struct {
	Status       string
	Uptime       string
	Concurrency  int
	ActiveAgents int
	ActiveRuns   int
	QueuedTasks  int
	// PendingApprovals counts approval requests nobody has answered yet. It is
	// the only Overview number that is a to-do rather than a measurement: a gate
	// with no timeout waits forever, and until now nothing outside the Tasks tab
	// said one was waiting.
	PendingApprovals int

	// TasksDone and TasksFailed are task outcomes in the window. They are no
	// longer the headline — the durations below are — but a failure is still
	// the thing an operator must notice, and the counts state the sample size
	// behind the workflow distributions.
	TasksDone   int
	TasksFailed int

	// Durations is the window's wall and active workflow distributions plus the
	// agent-run distribution, or nil when the query failed. Nil means unknown,
	// which is not the same claim as "nothing finished".
	Durations *db.ActivityDurations

	AgentBreakdown    []AgentCount
	TodayCostUSD      float64
	TodayTokens       int
	TodayInputTokens  int
	TodayOutputTokens int
}

// TaskView is which sub-screen the Tasks tab is showing.
type TaskView int

const (
	TaskViewList TaskView = iota
	TaskViewDetail
	TaskViewLogs
	TaskViewWorkflow   // live workflow instance monitor
	TaskViewTranscript // rendered markdown transcript of an agent session
	TaskViewBoard      // tasks grouped into columns by canonical state
)

// TasksTab shows task history with detail and log sub-views.
type TasksTab struct {
	History     []TaskItem // running + past tasks, newest first
	SelectedIdx int

	// List pagination: the tab loads the newest taskPageSize tasks and appends
	// an older page when the cursor is pushed past the last row. The periodic
	// refresh re-queries the whole loaded window so appended pages survive it.
	ListWindow      int       // rows the refresh re-queries (0 = taskPageSize)
	ListOldestAt    time.Time // created_at of the oldest loaded task (older-page cursor)
	ListOldestID    string    // id of the oldest loaded task (cursor tie-breaker)
	ListHasMore     bool      // an older page may exist (last load filled the page)
	ListLoadingMore bool      // an older-page fetch is in flight (de-dupe guard)

	View TaskView
	// Board cursor (View == TaskViewBoard): column index within the *visible*
	// columns, and row within that column. Both are clamped on every render,
	// since columns resize as work moves between them.
	BoardCol        int
	BoardRow        int
	Detail          *TaskItem                // populated when View == TaskViewDetail
	DetailInstance  *WorkflowInstanceItem    // workflow instance for Detail, if any
	DetailScroll    int                      // first visible content line in the detail view
	Logs            []LogEntry               // legacy flat stream (TaskViewLogs, legacy rows)
	InstanceHistory []TaskHistorySegmentItem // per-instance history (TaskViewLogs, InternalTask rows)
	LogScroll       int
	LogFollow       bool // pin the logs viewport to the tail; cleared by scrolling up

	// Flat-log tail pagination (Logs path only): the view loads the most recent
	// taskLogTailLimit lines, then fetches older pages on scroll-to-top.
	LogTaskID      string // task whose flat logs are loaded (cursor scope)
	LogOldestID    int64  // row id of the oldest loaded line (the older-page cursor)
	LogNewestID    int64  // row id of the newest loaded line (the live-tail cursor)
	LogHasMore     bool   // an older page may exist (last load filled the limit)
	LogLoadingMore bool   // an older-page fetch is in flight (de-dupe guard)

	// Identifiers kept so the open Logs view can re-fetch itself by id on each
	// tick (live-tail). The detail header (Detail) does not carry the internal id.
	LogInternalTaskID string // canonical InternalTask id (history-mode refresh), "" for flat mode
	LogDrillKey       string // legacy cell id used to hydrate the detail header

	// Workflow monitor sub-view (View == TaskViewWorkflow).
	WorkflowTaskID    string // task the monitor is showing (scopes list refreshes)
	WorkflowTaskLabel string // human label for that task ("#42 — Fix the thing")
	// WorkflowAwaitTicks counts down the refresh ticks that still re-list the
	// task's instances while a manually started workflow (Shift+W) has not
	// appeared yet. Dispatch is asynchronous, so the instance shows up a moment
	// after the run is accepted; the monitor jumps to it as soon as it exists.
	WorkflowAwaitTicks int

	WorkflowInstances   []*WorkflowInstanceItem // all instances for the task, newest-first
	WorkflowInstanceIdx int                     // index into WorkflowInstances of the one being shown
	WorkflowInstance    *WorkflowInstanceItem   // instance being monitored (== WorkflowInstances[WorkflowInstanceIdx])
	WorkflowStepIdx     int                     // selected step index in monitor
	WorkflowLogs        []LogEntry              // logs for the selected step
	WorkflowLogScroll   int
	WorkflowLogFollow   bool   // pin the step-log panel to the tail; cleared by scrolling up
	WorkflowLogStepID   string // step whose logs fill the panel (scopes live-tail refreshes)
	WorkflowShowLogs    bool   // true when the log panel is expanded
	// WorkflowSplitPct is the step-list panel's share of the monitor width, as a
	// percentage, adjustable with -/+ so a long log line can be given more room
	// while watching a run. Zero means "unset" and falls back to
	// wfMonitorDefaultSplitPct; see wfMonitorPanelWidths.
	WorkflowSplitPct int

	// Transcript sub-view (View == TaskViewTranscript): a markdown transcript
	// file rendered in-app with glamour, live-tailed while the run continues.
	TranscriptPath    string
	TranscriptContent string
	TranscriptErr     string
	TranscriptScroll  int      // vertical scroll (visual lines)
	TranscriptRaw     bool     // show raw markdown instead of rendered (toggle)
	TranscriptFollow  bool     // pin viewport to the tail; cleared by scrolling up
	TranscriptReturn  TaskView // view to restore on esc
	// transcriptLines memoizes the display lines (glamour is too slow for the
	// render path); valid for the recorded width/raw-mode/content generation.
	transcriptLines      []string
	transcriptLinesValid bool
	transcriptLinesWidth int
	transcriptLinesRaw   bool

	// Scroll / filter / sort
	ScrollOffset int    // first visible row index
	FilterText   string // current filter query
	FilterActive bool   // true while typing a filter
	// SortField is "time" (default), "status", "step", "number", "title" or
	// "updated". "status" sorts on the value the STATUS column shows — the
	// source item's own status, or the lifecycle state when there is none — not
	// on the lifecycle state alone, so the ordering matches the column.
	// "step" sorts on the step the STEP column shows; the older name for it
	// ("agent", from when the column named the agent) is still accepted and
	// sorts the same way.
	SortField string
	SortAsc   bool

	// TicketsOnly hides rows with no real ticket behind them — scheduled
	// routine runs and other plugin-sourced work items — keeping only tasks
	// bound to a source item from a ticket-tracker source (issue #475).
	// Toggled in place; default off keeps today's unfiltered list.
	TicketsOnly bool

	// ApprovalsOnly narrows the list to tasks parked on a human approval gate
	// (blockedOnApproval), so "what needs my approval" does not require hunting
	// through routine/scheduled noise. Toggled with Shift+A; jumping here from
	// the Overview badge (also Shift+A) turns it on (#476).
	ApprovalsOnly bool

	// StatusFilter keeps only tasks whose displayed status — the STATUS column's
	// value, see displayedTaskStatus — is exactly this string. Empty means no
	// status filter. It is set from the Shift+F picker rather than typed, because
	// a source status is arbitrary third-party text ("In Review") and an operator
	// cannot be expected to spell it.
	StatusFilter string

	// StatusChoices are the displayed statuses the Shift+F picker offers: every
	// one seen in a page that has landed, kept as a union. They have to outlive
	// the query they came from — once a status filter is on, the query returns
	// only matching rows, so deriving the choices from the loaded history alone
	// would leave the picker offering nothing but the status already chosen.
	StatusChoices []string
}

// WorkflowInstanceItem is a workflow instance bound to a task, with its steps,
// shown in the Task Detail and workflow monitor views.
type WorkflowInstanceItem struct {
	ID               string
	Workflow         string
	State            string // queued, running, blocked, done, failed, canceled
	BlockedReason    string // approval, ci, dependency, interrupted — when State == blocked
	Message          string // approval message when blocked on an approval gate
	CellID           string // the task/cell this instance is bound to
	ParentInstanceID string // set for sub-workflow instances
	ResumedFrom      string // set when this instance resumed a prior one
	CreatedAt        time.Time
	Steps            []WorkflowStepItem
	CIPolls          []CIPollItem // recorded wait_for CI poll history (oldest first)
	Approval         *db.ApprovalRequest

	// Span and token totals aggregated across this instance's steps (StartedAt =
	// earliest step start, FinishedAt = latest step finish). Used for the per-
	// workflow timing/usage line and to roll up the whole-task header, so the
	// detail no longer reflects only the last execution row.
	StartedAt           *time.Time
	FinishedAt          *time.Time
	InputTokens         int
	OutputTokens        int
	TotalTokens         int
	CacheCreationTokens int
	CacheReadTokens     int
	CostUSD             float64
}

// CIPollItem is one recorded poll of a wait_for step's CI status, shown in the
// Task Detail / monitor so a parked CI wait reports how many times it polled,
// when, and what each poll returned.
type CIPollItem struct {
	StepID    string
	Status    string // passed|failed|pending|no_checks|timeout|error|unknown
	PRURL     string
	Detail    string // JSON of per-check states, or an error message
	CheckedAt time.Time
}

// TaskHistorySegmentItem is one workflow instance's slice of a task's history in
// the Tasks tab: the instance (with its steps) plus the log lines scoped to that
// instance's time window. Rendered as a labeled section in the repurposed logs
// view so a multi-workflow task (e.g. investigator → implementation) reads
// top-to-bottom as a chronological story.
type TaskHistorySegmentItem struct {
	Instance WorkflowInstanceItem
	Logs     []LogEntry
}

// SourceBindingItem is a task's link to one source item (e.g. a GitHub issue or
// a Plane work item), shown in the Task Detail. A task may have several bindings;
// spawned tasks have none.
type SourceBindingItem struct {
	SourceID   string // "github", "plane"
	ItemNumber string // human ref, e.g. "#42", "ERP-42"
	ItemURL    string // deep link to the item in its source UI
	ItemID     string // source-native id
}

// TaskLineageItem is one node in a task's lineage: an ancestor on the breadcrumb
// to root, or a direct child (spawned task). It carries enough to render a tree
// node (title, state badge, whether it has a source binding, instance count).
type TaskLineageItem struct {
	TaskID        string
	Title         string
	State         string // InternalTask state: registered|running|approval_waiting|done|failed
	HasBinding    bool
	InstanceCount int
}

// WorkflowStepItem is one step row within a WorkflowInstanceItem.
type WorkflowStepItem struct {
	StepID              string
	Agent               string
	State               string // queued, running, blocked, done, failed, skipped
	BlockedReason       string // approval, ci, dependency, interrupted — when State == blocked
	SkippedReason       string // cached — when State == skipped
	Duration            string
	Cached              bool
	Output              string
	Summary             string
	InputTokens         int
	OutputTokens        int
	TotalTokens         int
	CacheCreationTokens int
	CacheReadTokens     int
	CostUSD             float64
	NumTurns            int
	NumToolCalls        int
	StartedAt           *time.Time
	FinishedAt          *time.Time
}

// TaskItem is one row in the Tasks tab. Since Phase 9 the list is keyed on the
// canonical InternalTask (InternalTaskID), with the legacy execution fields
// (Agent/Model/tokens/duration) hydrated on drill-down via DrillKey, which keys
// the legacy task_executions/task_logs/workflow_instances-by-cell machinery.
// It is also reused by the Agents tab, where it is built from a TaskHistoryItem
// (taskItemFromHistory) and the InternalTask fields are left zero.
type TaskItem struct {
	TaskID string
	Number string // human reference, e.g. "ERP-42"
	URL    string // link to the task in its source UI
	Title  string
	Agent  string
	Model  string
	Runner string
	Status string // execution status (running/success/failed) or InternalTask state
	// BlockedReason explains a blocked Status: approval, ci, dependency,
	// retry_backoff, interrupted. Empty otherwise.
	BlockedReason string
	Attempt       int
	Duration      time.Duration
	StartedAt     *time.Time
	CompletedAt   *time.Time
	Error         string
	InputTokens   int
	OutputTokens  int
	TotalTokens   int
	NumTurns      int
	NumToolCalls  int
	CostUSD       float64

	// Internal task model (Phase 9). Populated when the row/detail comes from an
	// InternalTask; zero-valued for legacy/Agents-tab rows.
	InternalTaskID       string // canonical internal_tasks.id (primary identity)
	DrillKey             string // legacy cell_id for executions/logs/monitor
	ParentTaskID         string // empty for root tasks
	ParentTitle          string // resolved parent title, for the breadcrumb
	OutstandingWorkflows int    // workflows still running for this task
	// Step progress across the task's live instances, resolved by one batched
	// query per visible page (see progress.go). Zero for legacy Agents-tab rows.
	StepID        string // current step id; empty when not resolvable
	StepPosition  int    // 1-based position in the workflow; 0 when unknown
	StepTotal     int    // steps in the workflow; 0 when unknown
	LiveInstances int    // live instances; >1 renders a fan-out marker

	// SourceStatus is the bound source item's own status — GitHub's open/closed,
	// a Jira status name, a Plane state name — mirrored onto the task by the
	// binder and rewritten on every poll, so it is already as fresh as the
	// source is. It takes the Tasks list's STATUS column because "is this still
	// live work" is the question the list exists to answer; Apiary's own
	// lifecycle state stays on the detail panel, where both can be labelled.
	// Empty for a task with no source binding, or whose source exposes no
	// status — there the column falls back to the lifecycle badge.
	SourceStatus string

	Bindings     []SourceBindingItem    // source items bound to this task
	Lineage      []TaskLineageItem      // ancestors root-first incl. self (detail only)
	Children     []TaskLineageItem      // direct children / spawned tasks (detail only)
	Instances    []WorkflowInstanceItem // all workflow instances for this task (detail only)
	PullRequests []PullRequestItem      // persisted PRs, oldest first; last = most recent
	Events       []db.ExecutionEvent    // structured task timeline, oldest first
}

// PullRequestItem is one pull request linked to a task, persisted by the daemon
// (discovered from the source on detail open) and read back from the local DB so
// the dashboard can open the latest PR with the (p) key.
type PullRequestItem struct {
	Number int
	URL    string
	State  string
}

// AgentView is which sub-screen the Agents tab is showing.
type AgentView int

const (
	AgentViewList AgentView = iota
	AgentViewDetail
	AgentViewActivity
	AgentViewTaskLogs
	AgentViewFiles       // list of files related to the agent (soul + skills)
	AgentViewFileContent // viewer for one selected related file
)

// AgentFileItem is one file related to an agent — its soul prompt or one of its
// skills — shown in the agent's Files sub-view. Path is resolved relative to the
// working directory; Missing marks a configured file that could not be found.
type AgentFileItem struct {
	Kind    string // "soul" or "skill"
	Name    string // display name (skill id, or the soul file's base name)
	Path    string // resolved filesystem path
	Missing bool   // true when the file does not exist / is unreadable
}

// AgentsTab shows agent status and performance with detail/activity sub-views.
type AgentsTab struct {
	Agents      []AgentStatus
	SelectedIdx int

	View        AgentView
	Detail      *AgentStatus // populated when View == AgentViewDetail
	Activity    []TaskItem   // populated when View == AgentViewActivity
	ActivityIdx int          // cursor within Activity

	// Drill-down: logs of the task selected in the activity list.
	LogsTaskID    string
	LogsTask      *TaskItem // task detail for the logs header
	TaskLogs      []LogEntry
	TaskLogIdx    int  // vertical scroll within TaskLogs (visual lines)
	TaskLogFollow bool // pin the task-log viewport to the tail; cleared by scrolling up

	// Related files (soul + skills) for the agent in Detail.
	Files       []AgentFileItem // populated when View == AgentViewFiles
	FilesIdx    int             // cursor within Files
	FileName    string          // display name of the file open in AgentViewFileContent
	FilePath    string          // resolved path of the open file
	FileContent string          // raw contents of the open file ("" until loaded)
	FileErr     string          // read error message, if any
	FileScroll  int             // vertical scroll within the open file (visual lines)
	FileRaw     bool            // show raw text instead of rendered markdown (toggle)
	FileReturn  AgentView       // view esc restores (files list, or activity for transcripts)

	// Memoized display lines for the open file, so glamour rendering happens once
	// per (width, mode) rather than on every keystroke. Invalidated by comparing
	// fileLinesWidth/fileLinesRaw against the current width and FileRaw.
	fileLines      []string
	fileLinesWidth int
	fileLinesRaw   bool
	fileLinesValid bool
}

// RunningAgent is one live agent process shown in the Running tab.
//
// Unlike AgentStatus — which aggregates every execution an agent ever ran —
// this describes a single in-flight process: which agent it is, what task it
// is working on, and whether the process is still alive.
type RunningAgent struct {
	ExecID      int64
	TaskID      string
	Number      string // human reference, e.g. "ERP-42"
	Title       string
	TaskURL     string // link to the task in its source UI
	AgentID     string
	Model       string
	Runner      string
	Attempt     int
	PID         int
	HeartbeatAt *time.Time
	StartedAt   *time.Time

	// Alive is false when the process is stale or a zombie: the execution row
	// still says 'running' but nothing proves the process is still working.
	// A heartbeat within 60s is the only proof of life the dashboard has.
	Alive bool
}

// RunningTab lists the agent processes running right now, one row each.
type RunningTab struct {
	Agents []RunningAgent

	// SelectedIdx indexes the row under the cursor across the tab's single
	// selection order: the running agents first, then the waiting instances in
	// the order the tab draws them. One cursor over both sections is what lets
	// ↑/↓ walk from a running process onto the parked workflow below it,
	// instead of stopping dead at the section boundary.
	SelectedIdx int

	// Waiting holds the workflow instances that have not reached a terminal
	// state — the ones running an agent, and the ones parked on something
	// (an approval, a CI run, a blocker issue). They are shown in a second
	// section: work the hive is holding but cannot advance yet is worth seeing
	// next to work it is actively doing.
	Waiting []WaitingInstance

	// LoadErr is set when the query failed. The tab then says so instead of
	// rendering "no agents running": an empty list is a claim about the hive,
	// and a query that timed out says nothing about it.
	LoadErr error
}

// WaitingInstance is one workflow instance in the Running tab's waiting
// section.
type WaitingInstance struct {
	WorkflowID string
	TaskID     string
	CellID     string
	// TaskURL is the task's deep link in its source UI, when it has one. It is
	// what makes `o` work on a waiting row: unlike a running agent, a parked
	// workflow has no execution row to carry the link.
	TaskURL string
	Title   string
	// State is the instance state: running, queued, blocked, interrupted.
	State string
	// WaitReason names what the instance is waiting on: approval | ci |
	// dependency | retry_backoff | interrupted. Empty when it is not blocked.
	WaitReason string
	// AgentID is the agent of the open step, when the instance has one.
	AgentID string
	StepID  string
	// Age is how long the instance has been in its current state.
	Age time.Duration
}

// AgentStatus describes an agent's configuration and aggregate performance.
type AgentStatus struct {
	ID              string
	Status          string // active, stale, zombie, idle
	RunningCount    int
	CurrentTask     string
	QueuedCount     int
	CompletedCount  int
	AvgDurationMs   int64
	SuccessRate     float64
	LastTaskEndedAt *time.Time
	PID             int
	HeartbeatAt     *time.Time
	HeartbeatCount  int

	// Config fields (enriched from apiary.yaml)
	MaxWorkers   int
	RunnerType   string
	Model        string
	SoulFile     string
	Skills       []string // skill ids declared on the agent config
	Description  string
	SourceName   string   // git author name from agent config
	SourceEmail  string   // git author email from agent config
	Runners      []string // all available runner IDs for cycling
	RunnerModels []string // models declared on the current runner config
	TotalCostUSD float64
	TotalTokens  int
}

// UsageTab shows token/cost charts over time and per agent.
type UsageTab struct {
	Daily  []db.DailyUsage
	Agents []db.AgentUsage
}

// LogsTab shows service logs with filtering.
type LogsTab struct {
	Logs        []LogEntry
	FilterLevel string // All, INFO, WARN, ERROR
	SearchText  string
	SelectedIdx int
	Scrolled    int  // vertical scroll offset (in display lines)
	Follow      bool // pin the viewport to the tail; cleared by scrolling up
	Wrap        bool // break long messages onto multiple lines
	HScroll     int  // horizontal scroll offset (columns) when not wrapping
}

type LogEntry struct {
	Timestamp time.Time
	Level     string
	Component string
	Message   string
}

// WorkflowStepDef is one step definition shown in the Workflows config tab.
type WorkflowStepDef struct {
	ID        string
	Type      string
	Agent     string
	Condition string
	Prompt    string
	// Durations is this step's distribution in the selected window, or nil
	// when it did not run in it. A step's duration is its own wall interval —
	// started → finished — so there is no active/wall split to show here.
	Durations *db.StepDurations
}

// WorkflowConfigItem is one workflow shown in the Workflows config tab.
type WorkflowConfigItem struct {
	ID          string
	Description string
	Steps       []WorkflowStepDef
	// Durations is this workflow's wall and active distribution in the selected
	// window, or nil when no run finished in it. The two are kept side by side
	// because their gap is the answer: wall includes the waits, active is the
	// time something was actually executing.
	Durations *db.WorkflowDurations
}

// WorkflowsView is which panel the Workflows tab has focus on.
type WorkflowsView int

const (
	WorkflowsViewList WorkflowsView = iota
	WorkflowsViewSteps
)

// WorkflowsTab shows the workflow config definitions (read-only) and how long
// their runs took in the selected window, per workflow and per step.
type WorkflowsTab struct {
	Workflows   []WorkflowConfigItem
	SelectedIdx int // selected workflow in the left panel
	StepIdx     int // selected step in the right panel
	StepScroll  int // scroll offset in the step list
	Focus       WorkflowsView
	// MetricsUnavailable records that the durations query failed. The config
	// definitions are still worth showing, but their figures are unknown rather
	// than zero, and the tab says so instead of implying nothing ran.
	MetricsUnavailable bool
}

// NewModel creates a new dashboard model.
func NewModel() *Model {
	return &Model{
		activeTab:       0,
		tabs:            []string{"Overview", "Tasks", "Running", "Agents", "Usage", "Logs", "Workflows"},
		questionSnoozed: map[string]bool{},
		overviewTab: &OverviewTab{
			Status:      "Loading...",
			Uptime:      "0s",
			Concurrency: 4,
		},
		tasksTab: &TasksTab{
			History: []TaskItem{},
			View:    TaskViewList,
		},
		agentsTab: &AgentsTab{
			Agents: []AgentStatus{},
		},
		runningTab: &RunningTab{
			Agents: []RunningAgent{},
		},
		usageTab: &UsageTab{},
		logsTab: &LogsTab{
			Logs:        []LogEntry{},
			FilterLevel: "All",
			Follow:      true,
			Wrap:        true,
		},
		workflowsTab:   &WorkflowsTab{},
		lastTabRefresh: make(map[int]time.Time),
		metricsWindow:  MetricsWindowLast7Days,
		loading:        true,
	}
}

// ActiveTab returns the currently selected tab.
func (m *Model) ActiveTab() string {
	if m.activeTab >= 0 && m.activeTab < len(m.tabs) {
		return m.tabs[m.activeTab]
	}
	return "Overview"
}

// NextTab moves to the next tab.
func (m *Model) NextTab() {
	m.activeTab = (m.activeTab + 1) % len(m.tabs)
}

// PrevTab moves to the previous tab.
func (m *Model) PrevTab() {
	m.activeTab--
	if m.activeTab < 0 {
		m.activeTab = len(m.tabs) - 1
	}
}

// SetActiveTab jumps directly to the named tab (e.g. from a cross-tab
// shortcut like the Overview approvals badge). Returns false, leaving the
// active tab unchanged, if name is not one of m.tabs.
func (m *Model) SetActiveTab(name string) bool {
	for i, t := range m.tabs {
		if t == name {
			m.activeTab = i
			return true
		}
	}
	return false
}

// resetListPages forgets the loaded pages and the older-page cursor so the
// next fetch starts again from the newest row (used when the filter changes).
func (t *TasksTab) resetListPages() {
	t.ListWindow = 0
	t.ListOldestAt = time.Time{}
	t.ListOldestID = ""
	t.ListHasMore = false
	t.ListLoadingMore = false
}
