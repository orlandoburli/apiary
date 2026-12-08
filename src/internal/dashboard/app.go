package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/glamour/styles"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"

	"github.com/orlandoburli/apiary/internal/config"
	"github.com/orlandoburli/apiary/internal/daemon"
	"github.com/orlandoburli/apiary/internal/db"
	"github.com/orlandoburli/apiary/internal/format"
	"github.com/orlandoburli/apiary/internal/model"
	"github.com/orlandoburli/apiary/internal/procstat"
	"github.com/orlandoburli/apiary/internal/skills"
	"github.com/orlandoburli/apiary/internal/state"
	"github.com/orlandoburli/apiary/internal/version"
)

// refreshInterval controls how often the active tab re-queries the database.
const refreshInterval = 2 * time.Second

// queryTimeout bounds each database query so a locked DB never blocks the UI.
const queryTimeout = 2 * time.Second

// runningQueryTimeout bounds the Running tab's query.
//
// It is more generous than queryTimeout because this query scans the
// task_executions table — which grows with every run a hive has ever done —
// while the common queryTimeout is tuned for the indexed lookups the other
// tabs do. On a hive with tens of thousands of executions and a large
// write-ahead log, the very first read of that table on a cold connection
// takes longer than queryTimeout allows, and the tab would report that no
// agent is running when in fact it had not managed to ask.
const runningQueryTimeout = 10 * time.Second

// noticeTTL is how long an action-result banner stays on screen. Long enough to
// read a dispatched-workflow list without hunting for it, short enough that it
// does not linger over the view it covers.
const noticeTTL = 8 * time.Second

// taskLogTailLimit caps how many of a task's most recent log lines are loaded
// when the logs view opens. task_logs rows are large (~10KB of agent stream), so
// loading the full history cold is the main cause of a slow first open; a tail of
// this size keeps it fast, and older lines load on scroll-to-top (see
// fetchOlderTaskLogs).
const taskLogTailLimit = 1000

// taskPageSize is how many tasks the Tasks tab loads per page: the newest page
// on open, then one more each time the cursor is pushed past the last row.
const taskPageSize = 100

// maxGlamourBytes caps which log messages get glamour-styled markdown. Above
// this, plain wrapping is used unconditionally: giant agent dumps gain little
// from styling and are exactly the messages that cost the most to render (#175).
const maxGlamourBytes = 8 * 1024

// logPrefixWidth is the fixed "15:04:05 LEVEL " prefix column of log lines.
const logPrefixWidth = 15

// App is the main dashboard application.
//
// It follows the Elm architecture used by Bubble Tea: commands run in
// goroutines and return *messages*; only Update (which runs on the single
// event-loop goroutine) is allowed to mutate the model. This is what keeps
// the data-fetching goroutines from racing with View.
type App struct {
	navigationID    uint64
	navigationLabel string
	model           *Model
	dbConn          *db.Client
	socketPath      string
	cfg             *config.Config
	// logDir is the daemon's log directory, used to locate per-task markdown
	// transcripts (logDir/transcripts/<task>/...).
	logDir string

	// logMDCache memoizes the display lines of multi-line log messages, keyed by
	// the message text: glamour-rendered markdown delivered by the async warm-up
	// (warmMarkdownCmd), and plain wraps of messages glamour will never touch
	// (oversized or non-markdown). glamour is too slow for the render path (#175),
	// so a markdown message shows plain-wrapped until its warmed lines land in the
	// cache. logMDPending tracks messages already handed to an in-flight warm-up so
	// periodic refreshes don't re-render them. Both maps are dropped whenever the
	// render width changes (logMDWidth).
	logMDCache   map[string][]string
	logMDPending map[string]bool
	logMDWidth   int

	// resourceSampler measures the process table over time, and resourceUsage
	// is its latest snapshot; daemonPID is the process whose whole tree the
	// Overview reports on.
	//
	// The dashboard reads the process table itself rather than having the
	// daemon report on itself. That is what makes the numbers include what the
	// daemon actually costs: the agent CLI it spawned plus the MCP servers and
	// node children under each of them, none of which the daemon tracks as its
	// own memory. It also lets the Running tab show a live figure per agent
	// from the pid the database already records.
	resourceSampler *procstat.Sampler
	resourceUsage   *procstat.Usage
	daemonPID       int
}

func New(dbConn *db.Client, socketPath string, cfg *config.Config, logDir string) *App {
	return NewWithView(dbConn, socketPath, cfg, logDir, "")
}

// NewWithView is New with an explicit starting view for the Tasks tab, so the
// board can be selected per invocation (--view=board) or per hive
// (settings.dashboard.default_view) rather than only by pressing `b`.
//
// An unrecognised value falls back to the list rather than erroring: a typo in a
// config file should not stop an operator opening the dashboard.
func NewWithView(dbConn *db.Client, socketPath string, cfg *config.Config, logDir, view string) *App {
	m := NewModel()
	// Read once, here: the CLI's daily cache is the only source, so a dashboard
	// that stays open for days simply keeps showing what was known when it
	// started rather than growing a poll loop of its own.
	m.LatestVersion = cachedLatestVersion()
	if view == "" && cfg != nil {
		view = cfg.Settings.Dashboard.DefaultView
	}
	if view == "board" && m.tasksTab != nil {
		m.tasksTab.View = TaskViewBoard
	}
	return &App{
		model:           m,
		dbConn:          dbConn,
		socketPath:      socketPath,
		cfg:             cfg,
		logDir:          logDir,
		resourceSampler: procstat.NewSampler(),
	}
}

// ── messages ────────────────────────────────────────────────────────────────

// tickMsg fires on the refresh timer.
type tickMsg time.Time

// spinnerTickMsg fires on the fast spinner timer to advance loading animations.
type spinnerTickMsg time.Time

// Each *DataMsg carries the result of a background query. They are produced by
// commands (goroutines) and consumed by Update (event loop), never sharing
// memory with the model directly.
type overviewDataMsg struct {
	data OverviewTab
	// window and since are the window the figures were measured over. Update
	// drops a result whose window the operator has already cycled away from,
	// so the figures on screen always belong to the window the header names.
	// since is the exact lower bound handed to the store, which is what makes
	// that agreement checkable rather than inferred.
	window MetricsWindow
	since  time.Time
}
type tasksDataMsg struct {
	items    []TaskItem
	filter   string    // key of the list filter the page was queried with
	limit    int       // rows asked for (the refresh window)
	oldestAt time.Time // created_at of the last row (older-page cursor)
	oldestID string    // id of the last row (cursor tie-breaker)
	hasMore  bool      // an older page may exist
}
type taskDetailMsg struct {
	taskID   string
	detail   *TaskItem
	instance *WorkflowInstanceItem
}

// taskPullsRefreshedMsg is emitted after the daemon has (re)discovered and
// persisted a task's pull requests, so the open detail can reload and pick them up.
type taskPullsRefreshedMsg struct {
	internalTaskID string
}

// olderTasksMsg carries an older page of the Tasks list, appended below the
// rows already loaded.
type olderTasksMsg struct {
	items    []TaskItem
	filter   string // key of the list filter the page was queried with
	oldestAt time.Time
	oldestID string
	hasMore  bool
}
type taskLogsMsg struct {
	taskID   string
	logs     []LogEntry
	detail   *TaskItem
	oldestID int64 // row id of the oldest loaded line (older-page cursor)
	newestID int64 // row id of the newest loaded line (live-tail cursor)
	hasMore  bool  // an older page may exist
}

// olderTaskLogsMsg carries an older page of flat task logs lazily loaded when the
// logs view is scrolled to the top.
type olderTaskLogsMsg struct {
	taskID   string
	logs     []LogEntry
	oldestID int64
	hasMore  bool
}
type taskHistoryMsg struct {
	taskID   string
	drillKey string // legacy cell id, kept so the open view can re-fetch itself
	segments []TaskHistorySegmentItem
	detail   *TaskItem
}

// Live-refresh messages for the open Detail/Logs sub-views. Mirroring
// workflowMonitorRefreshMsg, their handlers update data in place and never touch
// View or the scroll cursor, so a refresh that lands after the user has navigated
// away is harmless.
type taskDetailRefreshMsg struct {
	detail   *TaskItem
	instance *WorkflowInstanceItem
}
type tailTaskLogsMsg struct {
	taskID   string // must match LogTaskID for the append to apply
	logs     []LogEntry
	newestID int64
}
type taskHistoryRefreshMsg struct {
	segments []TaskHistorySegmentItem
	detail   *TaskItem
}
type agentsDataMsg struct{ agents []AgentStatus }
type runningDataMsg struct {
	agents  []RunningAgent
	waiting []WaitingInstance
	// err is set when the query failed. Without it the tab would render
	// "no agents running", which is a claim about the hive's state — and a
	// query that timed out says nothing about it.
	err error
}

// resourceDataMsg carries a process-table snapshot and the daemon pid it was
// taken for. The two travel together so the tree total and the per-agent
// figures are read from one snapshot and cannot disagree.
type resourceDataMsg struct {
	usage     *procstat.Usage
	daemonPID int
	err       error
}
type agentActivityMsg struct {
	agentID string
	items   []TaskItem
}
type agentTaskLogsMsg struct {
	taskID string
	logs   []LogEntry
	detail *TaskItem
}
type logsDataMsg struct{ logs []LogEntry }
type usageDataMsg struct{ data UsageTab }
type workflowsConfigMsg struct {
	workflows []WorkflowConfigItem
	// metricsUnavailable is set when the durations query failed. The rows
	// still render; only the figures are withheld.
	metricsUnavailable bool
	// window and since are the window the durations were measured over, so a
	// result for a window the operator has cycled past can be dropped and the
	// summary always describes the window the header names.
	window MetricsWindow
	since  time.Time
}
type workflowMonitorMsg struct {
	taskID    string
	instances []*WorkflowInstanceItem // all instances for the task, newest-first
}
type workflowStepLogsMsg struct {
	stepID string
	open   bool // user opened the panel (vs a live-tail refresh of an open panel)
	logs   []LogEntry
}

// mdWarmedMsg delivers glamour-rendered markdown log lines computed off the UI
// thread by warmMarkdownCmd. width is the wrap width the batch was rendered at;
// a batch that no longer matches the cache width (resize mid-flight) is dropped.
type mdWarmedMsg struct {
	width    int
	rendered map[string][]string
}

// noticeMsg carries a one-line result banner for an action the user triggered
// (restart, clear, stop). Those actions run against the daemon over IPC and used
// to report nothing at all, success or failure alike.
type noticeMsg struct {
	text  string
	isErr bool
}

// ── lifecycle ───────────────────────────────────────────────────────────────

// Init initializes the app: enter alt-screen, fetch the first tab, start timer.
// Workflows config is fetched eagerly so it is ready before the user navigates there.
func (a *App) Init() tea.Cmd {
	return tea.Batch(
		tea.EnterAltScreen,
		a.fetchActiveTab(),
		a.fetchWorkflowsConfig(),
		a.fetchQuestions(),
		tickCmd(),
		spinnerTickCmd(),
	)
}

// Update handles messages. This is the ONLY place the model is mutated.
func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if a == nil || a.model == nil {
		return a, nil
	}

	switch msg := msg.(type) {
	case navigationLoadedMsg:
		if a.navigationLabel == "" || msg.id != a.navigationID {
			return a, nil
		}
		a.navigationLabel = ""
		a.model.loading = false
		return a.Update(msg.result)

	case tea.KeyMsg:
		return a.handleKeyMsg(msg)

	case tea.WindowSizeMsg:
		a.model.width = msg.Width
		a.model.height = msg.Height
		// The resize drops the width-scoped markdown cache; re-warm whatever log
		// entries are currently loaded so styled output comes back. An open
		// transcript view re-renders at the new width the same way.
		return a, tea.Batch(a.warmOpenLogsCmd(), a.warmTranscriptCmd())

	case mdWarmedMsg:
		// Merge the off-thread glamour renders. A batch from before a resize no
		// longer matches the cache width and is dropped; pending is cleared either
		// way so the next refresh can re-dispatch.
		for m, lines := range msg.rendered {
			delete(a.logMDPending, m)
			if a.logMDCache != nil && a.logMDWidth == msg.width {
				a.logMDCache[m] = lines
			}
		}

	case boardApprovalMsg:
		// The card had no waiting approval, or the lookup failed: say so rather
		// than swallowing the keypress, so a mis-aimed y/n is visibly a no-op.
		if msg.req == nil {
			a.model.notice = msg.err
			a.model.noticeIsErr = true
			a.model.noticeUntil = time.Now().Add(noticeTTL)
			return a, nil
		}
		return a.answerApproval(msg.req, msg.key)

	case questionsMsg:
		return a.handleQuestionsMsg(msg)

	case questionAnsweredMsg:
		return a.handleQuestionAnswered(msg)

	case noticeMsg:
		// Show the banner and refresh straight away: a restart that dispatched
		// work has already created the instance the user is looking for.
		a.model.notice = msg.text
		a.model.noticeIsErr = msg.isErr
		a.model.noticeUntil = time.Now().Add(noticeTTL)
		return a, a.fetchActiveTab()

	case tickMsg:
		// Re-query the active tab, poll questions, and schedule the next tick.
		// Questions are polled on every tab: a blocked agent may be on a tab the
		// operator is not looking at.
		a.model.tickCount++
		return a, tea.Batch(a.fetchActiveTab(), a.fetchQuestions(), tickCmd())

	case spinnerTickMsg:
		// Advance the loading-spinner animation and keep the fast tick alive. The
		// frame only matters while a view is rendering a loading indicator, but the
		// loop runs continuously so the animation is ready the instant loading flips.
		a.model.spinnerFrame++
		return a, spinnerTickCmd()

	case overviewDataMsg:
		// A result for a window the operator has already cycled away from is
		// stale: applying it would print figures under a header naming another
		// stretch of time. The `w` press already asked for its own fetch, so
		// dropping this one costs nothing but a moment of old numbers.
		if msg.window != a.model.metricsWindow {
			break
		}
		if a.model.overviewTab != nil {
			*a.model.overviewTab = msg.data
		}
		a.model.loading = false
		a.model.lastRefresh = time.Now()

	case tasksDataMsg:
		if t := a.model.tasksTab; t != nil {
			// A refresh that started before an older page was appended asked for
			// a smaller window than what is now loaded; applying it would drop
			// the page again. Skip it — the next tick re-queries the full window.
			if msg.limit < t.ListWindow || msg.filter != a.taskListFilterKey(t) {
				break
			}
			t.History = msg.items
			t.ListWindow = msg.limit
			t.ListOldestAt, t.ListOldestID = msg.oldestAt, msg.oldestID
			t.ListHasMore = msg.hasMore
			a.noteTaskStatuses(msg.items)
			if t.SelectedIdx >= len(msg.items) {
				t.SelectedIdx = 0
			}
		}
		a.model.loading = false
		a.model.lastRefresh = time.Now()

	case olderTasksMsg:
		if t := a.model.tasksTab; t != nil {
			if msg.filter != a.taskListFilterKey(t) {
				break // the filter changed underneath the fetch; its page is moot
			}
			t.ListLoadingMore = false
			t.ListHasMore = msg.hasMore
			if len(msg.items) > 0 {
				t.History = append(t.History, msg.items...)
				t.ListWindow = len(t.History)
				t.ListOldestAt, t.ListOldestID = msg.oldestAt, msg.oldestID
				a.noteTaskStatuses(msg.items)
			}
		}

	case taskDetailMsg:
		if msg.detail == nil {
			a.model.loading = false
			a.model.notice = "Could not load task details. Press d to retry."
			a.model.noticeIsErr = true
			a.model.noticeUntil = time.Now().Add(noticeTTL)
			return a, nil
		}
		if a.model.tasksTab != nil {
			// A fresh open (d/enter/r) resets the scroll to the top; the in-place
			// live refresh (taskDetailRefreshMsg) preserves the reader's position.
			if a.model.tasksTab.Detail == nil || a.model.tasksTab.Detail.TaskID != msg.detail.TaskID {
				a.model.tasksTab.DetailScroll = 0
			}
			a.model.tasksTab.Detail = msg.detail
			a.model.tasksTab.DetailInstance = msg.instance
			a.model.tasksTab.View = TaskViewDetail
		}
		a.model.loading = false

	case taskPullsRefreshedMsg:
		// Daemon persisted fresh PRs; reload the open detail so they appear and the
		// (p) shortcut targets the latest one.
		if t := a.model.tasksTab; t != nil && t.View == TaskViewDetail && t.Detail != nil &&
			t.Detail.InternalTaskID == msg.internalTaskID && msg.internalTaskID != "" {
			return a, a.refreshTaskDetail(t.Detail.DrillKey, msg.internalTaskID)
		}

	case taskLogsMsg:
		if t := a.model.tasksTab; t != nil {
			t.Logs = msg.logs
			t.InstanceHistory = nil
			t.Detail = msg.detail
			t.LogScroll = 0
			t.LogFollow = true // open pinned to the tail; render anchors the viewport
			t.View = TaskViewLogs
			t.LogTaskID = msg.taskID
			t.LogOldestID = msg.oldestID
			t.LogNewestID = msg.newestID
			t.LogHasMore = msg.hasMore
			t.LogLoadingMore = false
			// Flat-log mode: refresh by drill key, not internal id.
			t.LogDrillKey = msg.taskID
			t.LogInternalTaskID = ""
		}
		a.model.loading = false
		return a, a.warmMarkdownCmd(msg.logs)

	case olderTaskLogsMsg:
		if t := a.model.tasksTab; t != nil && t.View == TaskViewLogs && msg.taskID == t.LogTaskID {
			t.LogLoadingMore = false
			if len(msg.logs) > 0 {
				// Prepend older lines and keep the viewport anchored: the prior top
				// line shifts down by the number of visual lines the new entries add.
				delta := len(a.logEntryLines(msg.logs))
				t.Logs = append(append([]LogEntry{}, msg.logs...), t.Logs...)
				t.LogScroll += delta
				t.LogOldestID = msg.oldestID
			}
			t.LogHasMore = msg.hasMore
			return a, a.warmMarkdownCmd(msg.logs)
		}

	case taskHistoryMsg:
		if t := a.model.tasksTab; t != nil {
			t.InstanceHistory = msg.segments
			t.Logs = nil
			t.Detail = msg.detail
			t.LogScroll = 0
			t.LogFollow = true // open pinned to the tail; render anchors the viewport
			t.View = TaskViewLogs
			// History (per-instance) path is segment-bounded — no flat-log cursor.
			t.LogTaskID = ""
			t.LogHasMore = false
			t.LogLoadingMore = false
			// History mode: refresh re-runs the full per-instance history by id.
			t.LogInternalTaskID = msg.taskID
			t.LogDrillKey = msg.drillKey
		}
		a.model.loading = false
		return a, a.warmMarkdownCmd(segmentLogs(msg.segments))

	case agentsDataMsg:
		if a.model.agentsTab != nil {
			a.model.agentsTab.Agents = msg.agents
			if a.model.agentsTab.SelectedIdx >= len(msg.agents) {
				a.model.agentsTab.SelectedIdx = 0
			}
			// Re-point detail pointer after refresh so changes persist.
			if a.model.agentsTab.Detail != nil {
				for i := range msg.agents {
					if msg.agents[i].ID == a.model.agentsTab.Detail.ID {
						a.model.agentsTab.Detail = &msg.agents[i]
						break
					}
				}
			}
		}
		a.model.loading = false
		a.model.lastRefresh = time.Now()

	case resourceDataMsg:
		// A failed sample leaves the previous one in place: stale numbers beat
		// a panel that blanks out whenever a ps call races the poll.
		if msg.usage != nil {
			a.resourceUsage = msg.usage
		}
		a.daemonPID = msg.daemonPID
		return a, nil

	case runningDataMsg:
		if a.model.runningTab != nil {
			a.model.runningTab.Agents = msg.agents
			a.model.runningTab.Waiting = msg.waiting
			a.model.runningTab.LoadErr = msg.err
			// The cursor spans both sections, so a refresh can shrink the list
			// from either end. Clamp rather than reset: resetting would yank the
			// user back to the top on every poll, which is exactly when they are
			// watching a row.
			a.model.runningTab.ClampCursor()
		}
		a.model.loading = false
		a.model.lastRefresh = time.Now()

	case agentActivityMsg:
		if a.model.agentsTab != nil {
			a.model.agentsTab.Activity = msg.items
			a.model.agentsTab.ActivityIdx = 0
			a.model.agentsTab.View = AgentViewActivity
		}
		a.model.loading = false

	case agentTaskLogsMsg:
		if ag := a.model.agentsTab; ag != nil {
			// A live-tail refresh of the already-open view swaps the data in place
			// and leaves the scroll cursor alone (render re-pins when following).
			refresh := ag.View == AgentViewTaskLogs && ag.LogsTaskID == msg.taskID
			ag.LogsTaskID = msg.taskID
			ag.LogsTask = msg.detail
			ag.TaskLogs = msg.logs
			if !refresh {
				ag.TaskLogIdx = 0
				ag.TaskLogFollow = true // open pinned to the tail
				ag.View = AgentViewTaskLogs
			}
		}
		a.model.loading = false
		return a, a.warmMarkdownCmd(msg.logs)

	case logsDataMsg:
		if a.model.logsTab != nil {
			a.model.logsTab.Logs = msg.logs
		}
		a.model.loading = false
		a.model.lastRefresh = time.Now()
		return a, a.warmMarkdownCmd(msg.logs)

	case usageDataMsg:
		if a.model.usageTab != nil {
			*a.model.usageTab = msg.data
		}
		a.model.loading = false
		a.model.lastRefresh = time.Now()

	case workflowsConfigMsg:
		// Same rule as the Overview: figures from a window the operator has
		// cycled past must not appear under the new window's summary.
		if msg.window != a.model.metricsWindow {
			break
		}
		if a.model.workflowsTab != nil {
			a.model.workflowsTab.Workflows = msg.workflows
			a.model.workflowsTab.MetricsUnavailable = msg.metricsUnavailable
		}
		a.model.loading = false
		a.model.lastRefresh = time.Now()

	case workflowMonitorMsg:
		if a.model.tasksTab != nil && len(msg.instances) > 0 {
			a.model.tasksTab.WorkflowTaskID = msg.taskID
			a.model.tasksTab.WorkflowTaskLabel = a.taskLabel(msg.taskID)
			a.model.tasksTab.WorkflowAwaitTicks = 0
			a.model.tasksTab.WorkflowInstances = msg.instances
			a.model.tasksTab.WorkflowInstanceIdx = 0
			a.model.tasksTab.WorkflowInstance = msg.instances[0]
			a.model.tasksTab.WorkflowStepIdx = 0
			a.model.tasksTab.WorkflowLogs = nil
			a.model.tasksTab.WorkflowLogScroll = 0
			a.model.tasksTab.WorkflowLogStepID = ""
			a.model.tasksTab.WorkflowShowLogs = false
			a.model.tasksTab.View = TaskViewWorkflow
			// The monitor lives in the Tasks tab. When it is opened from
			// elsewhere — the Running tab drills into the task a live agent is
			// working on — follow the view to its tab, or the user would be
			// left looking at the tab they came from.
			a.model.SetActiveTab("Tasks")
		}
		a.model.loading = false

	case workflowStepLogsMsg:
		if t := a.model.tasksTab; t != nil {
			if msg.open {
				t.WorkflowLogs = msg.logs
				t.WorkflowLogStepID = msg.stepID
				t.WorkflowLogScroll = 0
				t.WorkflowLogFollow = true // open pinned to the tail
				t.WorkflowShowLogs = true
			} else if t.WorkflowShowLogs && t.WorkflowLogStepID == msg.stepID {
				// Live-tail refresh: swap data only; a stale refresh for a closed
				// panel or another step is dropped.
				t.WorkflowLogs = msg.logs
			} else {
				a.model.loading = false
				return a, nil // dropped — don't warm what isn't shown
			}
		}
		a.model.loading = false
		return a, a.warmMarkdownCmd(msg.logs)

	case workflowMonitorRefreshMsg:
		if t := a.model.tasksTab; t != nil && msg.instance != nil {
			// Update step states without resetting the cursor position. Write the
			// refreshed instance back into the slice too, so switching away and
			// back keeps the live state.
			t.WorkflowInstance = msg.instance
			if t.WorkflowInstanceIdx >= 0 && t.WorkflowInstanceIdx < len(t.WorkflowInstances) {
				t.WorkflowInstances[t.WorkflowInstanceIdx] = msg.instance
			}
		}
		a.model.loading = false

	case workflowInstancesRefreshMsg:
		// Re-listed instances for the open monitor (a manual run was started and
		// its instance is being waited for). Keep showing the same instance unless
		// a newer one has appeared, which is exactly what the user asked to see.
		if t := a.model.tasksTab; t != nil && t.View == TaskViewWorkflow &&
			t.WorkflowTaskID == msg.taskID && len(msg.instances) > 0 {
			appeared := len(t.WorkflowInstances) == 0 || t.WorkflowInstances[0].ID != msg.instances[0].ID
			current := ""
			if t.WorkflowInstance != nil {
				current = t.WorkflowInstance.ID
			}
			t.WorkflowInstances = msg.instances
			if appeared {
				t.WorkflowAwaitTicks = 0
				a.selectWorkflowInstance(t, 0)
			} else {
				// Same set — re-point the cursor at the instance still on screen,
				// since a new row could have shifted its index.
				for i, inst := range msg.instances {
					if inst.ID == current {
						t.WorkflowInstanceIdx = i
						t.WorkflowInstance = inst
						break
					}
				}
			}
		}
		a.model.loading = false

	case taskDetailRefreshMsg:
		// Live-refresh the open detail panel in place. Skip a nil detail (a transient
		// query miss) so the panel keeps its last good content instead of blanking.
		if t := a.model.tasksTab; t != nil && t.View == TaskViewDetail && msg.detail != nil {
			t.Detail = msg.detail
			t.DetailInstance = msg.instance
		}

	case taskTranscriptMsg:
		if cmd := a.applyTranscriptMsg(msg); cmd != nil {
			return a, cmd
		}

	case transcriptWarmedMsg:
		a.applyTranscriptWarmed(msg)

	case tailTaskLogsMsg:
		// Append newly-arrived flat-log lines. While LogFollow is on, render keeps
		// the viewport pinned to the tail; otherwise the appended lines sit below
		// and the reader's position is left untouched.
		if t := a.model.tasksTab; t != nil && t.View == TaskViewLogs &&
			len(t.InstanceHistory) == 0 && msg.taskID == t.LogTaskID && len(msg.logs) > 0 {
			t.Logs = append(t.Logs, msg.logs...)
			t.LogNewestID = msg.newestID
			return a, a.warmMarkdownCmd(msg.logs)
		}

	case taskHistoryRefreshMsg:
		// Live-refresh the per-instance history view. Earlier (terminal) segments
		// keep a stable line count, so a scrolled-up reader's top-anchored position
		// holds; while LogFollow is on, render keeps the viewport on the tail.
		if t := a.model.tasksTab; t != nil && t.View == TaskViewLogs && len(t.InstanceHistory) > 0 {
			t.InstanceHistory = msg.segments
			if msg.detail != nil {
				t.Detail = msg.detail
			}
			return a, a.warmMarkdownCmd(segmentLogs(msg.segments))
		}
	}

	return a, nil
}

func (a *App) handleKeyMsg(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Ctrl+C is always available, even while typing a filter.
	if key == "ctrl+c" {
		return a, tea.Quit
	}

	if a.navigationLabel != "" {
		switch key {
		case "q":
			return a, tea.Quit
		case "esc", "backspace":
			a.navigationLabel = ""
			a.model.loading = false
		}
		return a, nil
	}

	// While the task filter is being typed it owns the keyboard: esc clears
	// and closes it, enter confirms it, backspace edits, printable chars
	// append. Every other binding (q, tab, r, ...) stays inert until then.
	if a.model.ActiveTab() == "Tasks" && a.model.tasksTab != nil && a.model.tasksTab.FilterActive {
		t := a.model.tasksTab
		before := t.FilterText
		switch key {
		case "esc":
			t.FilterActive = false
			t.FilterText = ""
			t.SelectedIdx = 0
		case "enter":
			t.FilterActive = false
			t.SelectedIdx = 0
		case "backspace":
			if len(t.FilterText) > 0 {
				t.FilterText = t.FilterText[:len(t.FilterText)-1]
				t.SelectedIdx = 0
			}
		default:
			if len(key) == 1 && key >= " " && key <= "~" {
				t.FilterText += key
				t.SelectedIdx = 0
			}
		}
		if t.FilterText != before {
			// The filter runs in the query, so the list is re-fetched from the
			// whole table on every edit rather than narrowed in memory.
			return a, a.resetTaskList(t)
		}
		return a, nil
	}

	// A question sheet owns every key while it is open, including `?` (which
	// cycles the queue). It sits above the picker so answering can interrupt a
	// half-finished picker; the picker resumes underneath when the sheet closes.
	if a.model.questionActive {
		return a.handleQuestionSheetKey(key)
	}

	// The metrics help overlay owns every key while it is open, above `?` and
	// the other overlays: a reading modal that let a keystroke through would
	// move the tab underneath it.
	if a.model.metricsHelpActive {
		return a.handleMetricsHelpKey(key)
	}

	// `?` opens the question queue when a badge is what auto-open left behind.
	// It is checked here, above the picker and approval guards, so the badge's
	// promise holds even while those overlays own the other keys — except where
	// `?` is legitimate text: a typed filter returns above, and the approval
	// sheet's text rows are left to take the keystroke themselves.
	if key == "?" && len(a.model.pendingQuestions) > 0 && !a.approvalCapturesText() {
		a.openNextQuestion()
		return a, nil
	}

	// The workflow picker owns every key while it is open, like the confirm modal.
	if a.model.pickerActive {
		return a.handleWorkflowPickerKey(key)
	}

	// So does the status filter picker: its rows are chosen with the same
	// navigation keys that move the task cursor underneath it.
	if a.model.statusPickerActive {
		return a.handleStatusPickerKey(key)
	}

	// So does the approval form — its text fields consume printable keys, so no
	// global shortcut may fire underneath it. Both guards sit above the global
	// single-letter bindings: below them, typing a note into a field ran q (quit
	// the dashboard), o (open the task in a browser), t, or p instead of typing.
	if a.model.approvalActive {
		return a.handleApprovalFormKey(key)
	}

	// `H` explains the duration figures on the two tabs that print them. It sits
	// below every overlay guard for the same reason the other single-letter
	// bindings do: a letter typed into a filter or a form field must never be
	// read as a shortcut. overlayOwnsKeys also covers the confirm modal, whose
	// guard is further down.
	if key == "H" && metricsHelpTab(a.model.ActiveTab()) && !a.overlayOwnsKeys() {
		a.openMetricsHelp()
		return a, nil
	}

	if key == "q" {
		return a, tea.Quit
	}

	// Open the focused task in the browser, from any task-oriented view.
	if key == "o" {
		if u, ok := a.focusedTaskURL(); ok {
			return a, openURLCmd(u)
		}
		return a, nil
	}

	// Show the focused task's markdown transcript (assistant messages,
	// thinking, tool calls) rendered inside the dashboard. Only consumes the
	// key when a task is focused and a transcript exists — other views (e.g.
	// the agent file viewer's raw/rendered toggle) keep their own "t" bindings.
	if key == "t" && a.model.tasksTab != nil && a.model.tasksTab.View != TaskViewTranscript {
		if handled, cmd := a.openTranscriptView(); handled {
			return a, cmd
		}
	}

	// Open the focused task's most recent pull request in the browser.
	if key == "p" {
		if u, ok := a.focusedTaskPRURL(); ok {
			return a, openURLCmd(u)
		}
		return a, nil
	}

	// Handle confirmation prompts.
	if a.model.confirmAction != "" {
		switch key {
		case "y", "Y":
			action := a.model.confirmAction
			id := a.model.confirmTaskID
			a.model.confirmAction = ""
			a.model.confirmTaskID = ""
			switch action {
			case "restart":
				return a, a.restartTaskCmd(id)
			case "clear":
				return a, a.clearLogsCmd(id)
			case "stop":
				return a, a.stopInstanceCmd(id)
			case "delete":
				return a, a.deleteTaskCmd(id)
			}
		default:
			a.model.confirmAction = ""
			a.model.confirmTaskID = ""
		}
		return a, nil
	}

	// Start a workflow manually (Shift+W): pick one, run it now regardless of
	// triggers, guards, or whether it is already running.
	if key == "W" {
		if len(a.pickerWorkflows()) == 0 {
			return a, noticeCmd("No workflows are configured", true)
		}
		a.model.pickerActive = true
		a.model.pickerIdx = 0
		a.model.pickerStandalone = false
		a.model.pickerTaskID, _ = a.focusedTaskID()
		return a, nil
	}

	// Force-restart the focused task: cancel and re-dispatch (Shift+R).
	if key == "R" {
		if id, ok := a.focusedTaskID(); ok {
			a.model.confirmAction = "restart"
			a.model.confirmTaskID = id
			return a, nil
		}
		return a, nil
	}

	// Clear logs for the focused task.
	if key == "c" || key == "C" {
		if id, ok := a.focusedTaskID(); ok {
			a.model.confirmAction = "clear"
			a.model.confirmTaskID = id
			return a, nil
		}
		return a, nil
	}

	// Permanently delete the focused task (Shift+D): the task, its workflow
	// instances, its steps and its logs. Shift+D rather than a plain letter
	// because it cannot be undone, and the other destructive key in this
	// dashboard — clear logs — is already Shift+C.
	if key == "D" {
		if id, ok := a.focusedTaskID(); ok {
			a.model.confirmAction = "delete"
			a.model.confirmTaskID = id
			return a, nil
		}
		return a, nil
	}

	// Jump to (or toggle) the approvals-only Tasks filter (Shift+A): from
	// anywhere it switches to the Tasks list showing only instances parked on
	// a human approval gate (blockedOnApproval), so "what needs my approval"
	// does not require scanning the whole — possibly routine-noisy — task
	// list by hand (#476). Pressed again from that filtered list, it turns
	// the filter back off.
	if key == "A" {
		if t := a.model.tasksTab; t != nil {
			alreadyThere := a.model.ActiveTab() == "Tasks" && t.View == TaskViewList
			if alreadyThere {
				t.ApprovalsOnly = !t.ApprovalsOnly
			} else {
				t.View = TaskViewList
				t.ApprovalsOnly = true
			}
			t.SelectedIdx = 0
			t.ScrollOffset = 0
			t.resetListPages() // the toggle changes the query: start over from page one
			a.model.SetActiveTab("Tasks")
			a.model.loading = true
			return a, a.fetchActiveTab()
		}
		return a, nil
	}

	// While a Tasks sub-view (detail/logs/workflow/board) is open, keys are
	// scoped to it. The board is a grid over the same task list rather than a
	// separate screen, but it still has its own cursor keys (see
	// handleTaskSubViewKey).
	if a.model.ActiveTab() == "Tasks" && a.model.tasksTab != nil && a.model.tasksTab.View != TaskViewList {
		return a.handleTaskSubViewKey(key)
	}

	// Workflow config tab: scope navigation keys when the step panel is focused.
	if a.model.ActiveTab() == "Workflows" && a.model.workflowsTab != nil {
		switch key {
		case "up", "down", "k", "j", "enter", "right", "l", "esc", "left", "h", "backspace":
			return a.handleWorkflowsKey(key)
		}
	}
	// While an Agents sub-view (detail/activity) is open, keys are scoped to it.
	if a.model.ActiveTab() == "Agents" && a.model.agentsTab != nil && a.model.agentsTab.View != AgentViewList {
		return a.handleAgentSubViewKey(key)
	}

	const hStep = 8

	switch key {
	case "tab":
		a.model.NextTab()
		a.model.loading = true
		return a, a.fetchActiveTab()
	case "shift+tab":
		a.model.PrevTab()
		a.model.loading = true
		return a, a.fetchActiveTab()
	case "right":
		// In the Logs tab (unwrapped), → scrolls the message horizontally.
		if a.model.ActiveTab() == "Logs" && a.model.logsTab != nil && !a.model.logsTab.Wrap {
			a.model.logsTab.HScroll += hStep
			return a, nil
		}
		// The board's own ← / → are handled in handleTaskSubViewKey, which the
		// board is routed to before this switch is reached.
		a.model.NextTab()
		a.model.loading = true
		return a, a.fetchActiveTab()
	case "left":
		if a.model.ActiveTab() == "Logs" && a.model.logsTab != nil && !a.model.logsTab.Wrap {
			a.model.logsTab.HScroll -= hStep
			if a.model.logsTab.HScroll < 0 {
				a.model.logsTab.HScroll = 0
			}
			return a, nil
		}
		// The board's own ← is handled in handleTaskSubViewKey, which the board
		// is routed to before this switch is reached.
		a.model.PrevTab()
		a.model.loading = true
		return a, a.fetchActiveTab()
	case "w":
		switch a.model.ActiveTab() {
		case "Logs":
			// Toggle line-wrap in the Logs tab.
			if a.model.logsTab != nil {
				a.model.logsTab.Wrap = !a.model.logsTab.Wrap
				a.model.logsTab.HScroll = 0
				a.model.logsTab.Scrolled = 0
			}
		case "Overview", "Workflows":
			// Cycle the metrics look-back and refetch the tab on screen. Both
			// tabs read one window, so the choice follows you across them.
			//
			// The key is free here: `w` is line-wrap only on Logs, and
			// max_workers only in the Agents detail view — both of which claim
			// it before this switch (Logs in this branch, Agents in
			// handleAgentSubViewKey). Every overlay — filter, picker, confirm,
			// approval, question — returns even earlier, so a `w` typed into a
			// form or filter never lands here.
			a.model.metricsWindow = a.model.metricsWindow.Next()
			a.model.loading = true
			return a, a.fetchActiveTab()
		}
	case "b":
		// Toggle the board. Only the list→board direction reaches this switch;
		// board→list is handled in handleTaskSubViewKey, which the board is
		// routed to before this switch is reached. Scoped to the two views it
		// moves between, so it does not fire from a detail/logs/monitor screen
		// where it would be a surprising jump.
		if a.model.ActiveTab() == "Tasks" && a.model.tasksTab != nil {
			switch a.model.tasksTab.View {
			case TaskViewList:
				a.model.tasksTab.View = TaskViewBoard
				a.model.tasksTab.BoardCol, a.model.tasksTab.BoardRow = 0, 0
			}
		}
	case "T":
		// Toggle hiding routine/plugin-sourced runs with no real ticket behind
		// them, keeping only tasks bound to a ticket-tracker source item
		// (issue #475). Off by default, so the unfiltered list is unchanged.
		if a.model.ActiveTab() == "Tasks" && a.model.tasksTab != nil && a.model.tasksTab.View == TaskViewList {
			t := a.model.tasksTab
			t.TicketsOnly = !t.TicketsOnly
			t.SelectedIdx = 0
			return a, a.resetTaskList(t)
		}
	case "F":
		// Choose the status to filter the list by. A picker rather than a typed
		// filter because the column shows a source's own vocabulary — "In
		// Review", "open" — which an operator cannot be expected to spell, and
		// because only the statuses actually present are worth offering.
		if a.model.ActiveTab() == "Tasks" && a.model.tasksTab != nil && a.model.tasksTab.View == TaskViewList {
			if !a.openStatusPicker() {
				return a, noticeCmd("No statuses to filter by yet — no tasks loaded", false)
			}
		}
	case "r":
		a.model.loading = true
		return a, a.fetchActiveTab()
	case "/":
		if t := a.model.tasksTab; a.model.ActiveTab() == "Tasks" && t != nil && t.View == TaskViewList {
			t.FilterActive = true
			if t.FilterText != "" {
				t.FilterText = ""
				return a, a.resetTaskList(t)
			}
		}
	case "s":
		if a.model.ActiveTab() == "Tasks" && a.model.tasksTab != nil && a.model.tasksTab.View == TaskViewList {
			t := a.model.tasksTab
			if t.SortField == "" || t.SortField == "time" {
				t.SortField = "status"
				t.SortAsc = true
			} else {
				t.SortAsc = !t.SortAsc
			}
		}
	case "S":
		if a.model.ActiveTab() == "Tasks" && a.model.tasksTab != nil && a.model.tasksTab.View == TaskViewList {
			t := a.model.tasksTab
			switch t.SortField {
			case "", "time":
				t.SortField = "status"
				t.SortAsc = true
			case "status":
				t.SortField = "step"
				t.SortAsc = true
			case "agent":
				// A list loaded before the field was renamed still carries the
				// old name; step it forward rather than stranding the sort.
				t.SortField = "step"
				t.SortAsc = true
			case "step":
				t.SortField = "number"
				t.SortAsc = true
			case "number":
				t.SortField = "title"
				t.SortAsc = true
			case "title":
				t.SortField = "updated"
				t.SortAsc = false
			case "updated":
				t.SortField = "time"
				t.SortAsc = false
			}
		}
	case "esc":
		// Clear a confirmed filter (typing-mode esc is handled up top). The
		// status filter is cleared with the text one: both narrow the same list,
		// and an operator who wants the list back should not have to work out
		// which of them is hiding their rows.
		if t := a.model.tasksTab; a.model.ActiveTab() == "Tasks" && t != nil &&
			(t.FilterText != "" || t.StatusFilter != "") {
			t.FilterText = ""
			t.StatusFilter = ""
			t.SelectedIdx = 0
			return a, a.resetTaskList(t)
		}
	case "up":
		switch a.model.ActiveTab() {
		case "Tasks":
			// The board's own ↑ is handled in handleTaskSubViewKey, which the
			// board is routed to before this switch is reached.
			if a.model.tasksTab != nil && a.model.tasksTab.SelectedIdx > 0 {
				a.model.tasksTab.SelectedIdx--
			}
		case "Agents":
			if a.model.agentsTab != nil && a.model.agentsTab.SelectedIdx > 0 {
				a.model.agentsTab.SelectedIdx--
			}
		case "Running":
			// One cursor over both sections: ↓ from the last running agent
			// steps onto the first waiting workflow, which is the whole point of
			// the tab — work in flight and work parked are both the hive's.
			if a.model.runningTab != nil {
				a.model.runningTab.MoveCursor(-1)
			}
		case "Logs":
			if a.model.logsTab != nil && a.model.logsTab.Scrolled > 0 {
				a.model.logsTab.Scrolled--
				a.model.logsTab.Follow = false
			}
		}
	case "down":
		switch a.model.ActiveTab() {
		case "Tasks":
			// The board's own ↓ is handled in handleTaskSubViewKey, which the
			// board is routed to before this switch is reached.
			if t := a.model.tasksTab; t != nil {
				maxIdx := len(a.filteredTasks(t)) - 1
				if t.SelectedIdx < maxIdx {
					t.SelectedIdx++
				} else if cmd := a.loadOlderTasksCmd(t); cmd != nil {
					return a, cmd // pushed past the last row: fetch the next page
				}
			}
		case "Agents":
			if a.model.agentsTab != nil && a.model.agentsTab.SelectedIdx < len(a.model.agentsTab.Agents)-1 {
				a.model.agentsTab.SelectedIdx++
			}
		case "Running":
			if a.model.runningTab != nil {
				a.model.runningTab.MoveCursor(1)
			}
		case "Logs":
			if a.model.logsTab != nil && a.model.logsTab.Scrolled < len(a.logVisualLines())-1 {
				a.model.logsTab.Scrolled++
			}
		}
	case "home":
		switch a.model.ActiveTab() {
		case "Tasks":
			if a.model.tasksTab != nil {
				a.model.tasksTab.SelectedIdx = 0
			}
		case "Agents":
			if a.model.agentsTab != nil {
				a.model.agentsTab.SelectedIdx = 0
			}
		case "Running":
			if a.model.runningTab != nil {
				a.model.runningTab.SelectedIdx = 0
			}
		case "Logs":
			if a.model.logsTab != nil {
				a.model.logsTab.Scrolled = 0
				a.model.logsTab.Follow = false
			}
		}
	case "end":
		switch a.model.ActiveTab() {
		case "Tasks":
			if t := a.model.tasksTab; t != nil {
				maxIdx := len(a.filteredTasks(t)) - 1
				if t.SelectedIdx == maxIdx {
					if cmd := a.loadOlderTasksCmd(t); cmd != nil {
						return a, cmd // already at the end: fetch the next page
					}
				}
				t.SelectedIdx = maxIdx
			}
		case "Agents":
			if a.model.agentsTab != nil {
				a.model.agentsTab.SelectedIdx = len(a.model.agentsTab.Agents) - 1
			}
		case "Running":
			if a.model.runningTab != nil {
				a.model.runningTab.SelectedIdx = lastIndex(a.model.runningTab.RowCount())
			}
		case "Logs":
			if a.model.logsTab != nil {
				a.model.logsTab.Scrolled = lastIndex(len(a.logVisualLines()))
				a.model.logsTab.Follow = true
			}
		}
	case "pgup", "ctrl+u":
		switch a.model.ActiveTab() {
		case "Tasks":
			if a.model.tasksTab != nil {
				a.model.tasksTab.SelectedIdx -= a.pageSize()
				if a.model.tasksTab.SelectedIdx < 0 {
					a.model.tasksTab.SelectedIdx = 0
				}
			}
		case "Agents":
			if a.model.agentsTab != nil {
				a.model.agentsTab.SelectedIdx -= a.pageSize()
				if a.model.agentsTab.SelectedIdx < 0 {
					a.model.agentsTab.SelectedIdx = 0
				}
			}
		case "Running":
			if a.model.runningTab != nil {
				a.model.runningTab.MoveCursor(-a.pageSize())
			}
		case "Logs":
			if a.model.logsTab != nil {
				a.model.logsTab.Scrolled = clampScroll(a.model.logsTab.Scrolled-a.pageSize(), len(a.logVisualLines()))
				a.model.logsTab.Follow = false
			}
		}
	case "pgdown", "ctrl+d", " ":
		switch a.model.ActiveTab() {
		case "Tasks":
			if t := a.model.tasksTab; t != nil {
				maxIdx := len(a.filteredTasks(t)) - 1
				if t.SelectedIdx == maxIdx {
					if cmd := a.loadOlderTasksCmd(t); cmd != nil {
						return a, cmd // already at the end: fetch the next page
					}
				}
				t.SelectedIdx += a.pageSize()
				if t.SelectedIdx > maxIdx {
					t.SelectedIdx = maxIdx
				}
			}
		case "Agents":
			if a.model.agentsTab != nil {
				a.model.agentsTab.SelectedIdx += a.pageSize()
				maxIdx := len(a.model.agentsTab.Agents) - 1
				if a.model.agentsTab.SelectedIdx > maxIdx {
					a.model.agentsTab.SelectedIdx = maxIdx
				}
			}
		case "Running":
			// pgdown used to have no Running case at all, so paging down in the
			// tab did nothing while paging up worked.
			if a.model.runningTab != nil {
				a.model.runningTab.MoveCursor(a.pageSize())
			}
		case "Logs":
			if a.model.logsTab != nil {
				a.model.logsTab.Scrolled = clampScroll(a.model.logsTab.Scrolled+a.pageSize(), len(a.logVisualLines()))
			}
		}
	case "enter", "l":
		switch a.model.ActiveTab() {
		case "Tasks":
			if id, ok := a.selectedTaskID(); ok {
				a.model.loading = true
				// Open the workflow monitor if this task has a workflow instance,
				// otherwise fall back to the task logs view.
				return a, a.beginNavigation("Loading task workflows…", a.openWorkflowMonitorOrLogs(id))
			}
		case "Agents":
			if id, ok := a.selectedAgentID(); ok {
				a.model.loading = true
				return a, a.fetchAgentActivity(id)
			}
		case "Running":
			// Open the workflow monitor for the task this agent is working on,
			// so the user lands on the live step list rather than a summary.
			if id, ok := a.selectedRunningTaskID(); ok {
				a.model.loading = true
				return a, a.beginNavigation("Loading task workflows…", a.openWorkflowMonitorOrLogs(id))
			}
		}
	case "d":
		switch a.model.ActiveTab() {
		case "Tasks":
			if row, ok := a.selectedTask(); ok {
				a.model.loading = true
				return a, tea.Batch(a.beginNavigation("Loading task details…", a.fetchTaskDetail(row.TaskID, row.InternalTaskID)), a.refreshTaskPullsCmd(row.InternalTaskID))
			}
		case "Agents":
			// Detail uses the already-loaded stats — no DB round-trip needed.
			if ag, ok := a.selectedAgent(); ok {
				a.model.agentsTab.Detail = ag
				a.model.agentsTab.View = AgentViewDetail
			}
		}
	}
	return a, nil
}

// selectedAgent returns the agent under the cursor in the Agents list.
func (a *App) selectedAgent() (*AgentStatus, bool) {
	ag := a.model.agentsTab
	if ag == nil || ag.SelectedIdx < 0 || ag.SelectedIdx >= len(ag.Agents) {
		return nil, false
	}
	sel := ag.Agents[ag.SelectedIdx]
	return &sel, true
}

func (a *App) selectedAgentID() (string, bool) {
	if ag, ok := a.selectedAgent(); ok {
		return ag.ID, true
	}
	return "", false
}

// selectedRunningTaskID returns the id of the row under the cursor, in the id
// space the task actions use: the running agent's task reference, or the
// waiting workflow's cell.
//
// The running agents carry a cell reference (task_executions.task_id is the
// routed id), and every action that takes this id — enter, D, R, t, o —
// resolves through that same space. The waiting row has both ids, and they are
// not interchangeable: workflow_instances.task_id is the internal ulid, while
// the monitor looks instances up by cell_id. Returning the ulid here opened an
// empty logs view, which is why enter looked dead on a waiting row.
func (a *App) selectedRunningTaskID() (string, bool) {
	rt := a.model.runningTab
	if rt == nil || rt.SelectedIdx < 0 {
		return "", false
	}
	if rt.SelectedIdx < len(rt.Agents) {
		id := rt.Agents[rt.SelectedIdx].TaskID
		return id, id != ""
	}
	w, ok := rt.selectedWaiting()
	if !ok {
		return "", false
	}
	if w.CellID != "" {
		return w.CellID, true
	}
	return w.TaskID, w.TaskID != ""
}

// RowCount is the number of selectable rows: the running agents, then the
// waiting instances.
func (rt *RunningTab) RowCount() int {
	return len(rt.Agents) + len(rt.Waiting)
}

// ClampCursor keeps the cursor on a real row after the lists change size.
//
// The wait list is rebuilt from the database on every poll, so an instance
// reaching a terminal state removes a row under the cursor. Leaving the cursor
// past the end would make the next key press a no-op and the highlight vanish.
func (rt *RunningTab) ClampCursor() {
	if rt.SelectedIdx >= rt.RowCount() {
		rt.SelectedIdx = lastIndex(rt.RowCount())
	}
	if rt.SelectedIdx < 0 {
		rt.SelectedIdx = 0
	}
}

// MoveCursor moves the cursor by delta rows, stopping at either end.
func (rt *RunningTab) MoveCursor(delta int) {
	rt.SelectedIdx += delta
	rt.ClampCursor()
}

// selectedWaiting returns the waiting instance under the cursor, if the cursor
// is in the waiting section.
//
// The index is into waitingOrder, not into rt.Waiting: the section is drawn
// ranked, and the cursor must follow what is drawn.
func (rt *RunningTab) selectedWaiting() (WaitingInstance, bool) {
	i := rt.SelectedIdx - len(rt.Agents)
	ordered := waitingOrder(rt.Waiting)
	if i < 0 || i >= len(ordered) {
		return WaitingInstance{}, false
	}
	return ordered[i], true
}

// waitingOrder returns the waiting instances in the order the tab draws them:
// the ones a person can act on first, the debris of dead runs last.
//
// The cursor indexes this same order, so the highlighted row is the row the
// user sees. Rendering and selection share the ordering for that reason.
func waitingOrder(waiting []WaitingInstance) []WaitingInstance {
	ordered := make([]WaitingInstance, len(waiting))
	copy(ordered, waiting)
	sort.SliceStable(ordered, func(i, j int) bool {
		return waitingRank(ordered[i]) < waitingRank(ordered[j])
	})
	return ordered
}

// handleAgentSubViewKey handles keys while an agent detail/activity/task-logs
// view is open. The activity view mirrors the Tasks tab: ↑/↓ move a cursor and
// enter/l drills into the selected task's logs.
// In detail view: m cycles model, w cycles max_workers, both persist via IPC.
func (a *App) handleAgentSubViewKey(key string) (tea.Model, tea.Cmd) {
	ag := a.model.agentsTab

	// Task-logs drill-down has its own key map.
	if ag.View == AgentViewTaskLogs {
		switch key {
		case "esc", "backspace", "h", "left":
			ag.View = AgentViewActivity
			ag.TaskLogs = nil
			ag.LogsTaskID = ""
			ag.TaskLogIdx = 0
		case "up":
			ag.TaskLogFollow = false
			if ag.TaskLogIdx > 0 {
				ag.TaskLogIdx--
			}
		case "down":
			if ag.TaskLogIdx < lastIndex(len(a.agentTaskLogLines())) {
				ag.TaskLogIdx++
			}
		case "g", "home":
			ag.TaskLogIdx = 0
			ag.TaskLogFollow = false
		case "G", "end":
			ag.TaskLogIdx = lastIndex(len(a.agentTaskLogLines()))
			ag.TaskLogFollow = true
		case "pgup", "ctrl+u":
			ag.TaskLogIdx = clampScroll(ag.TaskLogIdx-a.pageSize(), len(a.agentTaskLogLines()))
			ag.TaskLogFollow = false
		case "pgdown", "ctrl+d", " ":
			ag.TaskLogIdx = clampScroll(ag.TaskLogIdx+a.pageSize(), len(a.agentTaskLogLines()))
		case "r":
			if ag.LogsTaskID != "" {
				a.model.loading = true
				return a, a.fetchAgentTaskLogs(ag.LogsTaskID)
			}
		}
		return a, nil
	}

	// File content viewer has its own scroll key map.
	if ag.View == AgentViewFileContent {
		lines := a.agentFileLines()
		switch key {
		case "esc", "backspace", "h", "left":
			if ag.FileReturn != AgentViewList {
				ag.View = ag.FileReturn
			} else {
				ag.View = AgentViewFiles
			}
			ag.FileReturn = AgentViewList
			ag.FileContent = ""
			ag.FileErr = ""
			ag.FileScroll = 0
			ag.invalidateFileLines()
		case "t":
			// Toggle between rendered markdown and raw text. Reset scroll since
			// the line count changes between modes.
			ag.FileRaw = !ag.FileRaw
			ag.FileScroll = 0
			ag.invalidateFileLines()
		case "up":
			if ag.FileScroll > 0 {
				ag.FileScroll--
			}
		case "down":
			if ag.FileScroll < lastIndex(len(lines)) {
				ag.FileScroll++
			}
		case "g", "home":
			ag.FileScroll = 0
		case "G", "end":
			ag.FileScroll = lastIndex(len(lines))
		case "pgup", "ctrl+u":
			ag.FileScroll = clampScroll(ag.FileScroll-a.pageSize(), len(lines))
		case "pgdown", "ctrl+d", " ":
			ag.FileScroll = clampScroll(ag.FileScroll+a.pageSize(), len(lines))
		}
		return a, nil
	}

	// Related-files list has its own navigation key map.
	if ag.View == AgentViewFiles {
		switch key {
		case "esc", "backspace", "h", "left":
			ag.View = AgentViewDetail
			ag.Files = nil
			ag.FilesIdx = 0
		case "up":
			if ag.FilesIdx > 0 {
				ag.FilesIdx--
			}
		case "down":
			if ag.FilesIdx < lastIndex(len(ag.Files)) {
				ag.FilesIdx++
			}
		case "g", "home":
			ag.FilesIdx = 0
		case "G", "end":
			ag.FilesIdx = lastIndex(len(ag.Files))
		case "enter", "l", "right":
			a.openSelectedAgentFile()
		}
		return a, nil
	}

	switch key {
	case "esc", "backspace", "h", "left":
		ag.View = AgentViewList
		ag.Detail = nil
		ag.Activity = nil
		ag.ActivityIdx = 0
	case "d":
		if a2, ok := a.selectedAgent(); ok {
			ag.Detail = a2
			ag.View = AgentViewDetail
		}
	case "f":
		// From the detail view: open the agent's related files (soul + skills).
		if ag.View == AgentViewDetail && ag.Detail != nil {
			ag.Files = a.buildAgentFiles(ag.Detail)
			ag.FilesIdx = 0
			ag.View = AgentViewFiles
		}
	case "l", "enter":
		// From the list/detail: open the agent's activity. From the activity
		// list: drill into the selected task's logs.
		if ag.View == AgentViewActivity {
			if id, ok := a.selectedActivityTaskID(); ok {
				a.model.loading = true
				return a, a.fetchAgentTaskLogs(id)
			}
			return a, nil
		}
		if id, ok := a.selectedAgentID(); ok {
			a.model.loading = true
			return a, a.fetchAgentActivity(id)
		}
	case "m":
		// Cycle single model: rotate through runner.models one at a time.
		if ag.View == AgentViewDetail && ag.Detail != nil {
			models := ag.Detail.RunnerModels
			if len(models) < 2 {
				models = []string{ag.Detail.Model}
			}
			if len(models) > 1 {
				cur := ag.Detail.Model
				next := models[0]
				for i, m := range models {
					if m == cur && i+1 < len(models) {
						next = models[i+1]
						break
					}
				}
				ag.Detail.Model = next
				return a, a.updateAgentConfigCmd(ag.Detail.ID, next, "", 0)
			}
		}
	case "w":
		// Cycle max_workers in agent detail view: 1→2→3→4→5→1.
		if ag.View == AgentViewDetail && ag.Detail != nil {
			current := ag.Detail.MaxWorkers
			if current < 1 {
				current = 1
			}
			next := current%5 + 1
			ag.Detail.MaxWorkers = next
			return a, a.updateAgentConfigCmd(ag.Detail.ID, "", "", next)
		}
	case "r":
		// Detail view: cycle runner (and auto-select matching model).
		if ag.View == AgentViewDetail && ag.Detail != nil && len(ag.Detail.Runners) > 1 {
			runners := ag.Detail.Runners
			current := ag.Detail.RunnerType
			next := runners[0]
			for i, r := range runners {
				if r == current && i+1 < len(runners) {
					next = runners[i+1]
					break
				}
			}
			// Find a suitable model for the new runner:
			// 1. Use the runner's Models list if available
			// 2. Fall back to another agent that uses this runner
			newModel := ""
			if a.cfg != nil {
				for _, rc := range a.cfg.Runners {
					if rc.ID == next && len(rc.Models) > 0 {
						newModel = rc.Models[0]
						break
					}
				}
				if newModel == "" {
					for _, ac := range a.cfg.Agents {
						if ac.Runner == next && ac.Model != "" {
							newModel = ac.Model
							break
						}
					}
				}
			}
			if a.cfg != nil {
				for _, rc := range a.cfg.Runners {
					if rc.ID == next {
						ag.Detail.RunnerModels = rc.Models
						break
					}
				}
			}
			if newModel != "" {
				ag.Detail.Model = newModel
			}
			return a, a.updateAgentConfigCmd(ag.Detail.ID, newModel, next, 0)
		}
		if id, ok := a.selectedAgentID(); ok && ag.View == AgentViewActivity {
			a.model.loading = true
			return a, a.fetchAgentActivity(id)
		}
	case "up":
		if ag.View == AgentViewActivity && ag.ActivityIdx > 0 {
			ag.ActivityIdx--
		}
	case "down":
		if ag.View == AgentViewActivity && ag.ActivityIdx < lastIndex(len(ag.Activity)) {
			ag.ActivityIdx++
		}
	case "g", "home":
		if ag.View == AgentViewActivity {
			ag.ActivityIdx = 0
		}
	case "G", "end":
		if ag.View == AgentViewActivity {
			ag.ActivityIdx = lastIndex(len(ag.Activity))
		}
	case "pgup", "ctrl+u":
		if ag.View == AgentViewActivity {
			ag.ActivityIdx = clampScroll(ag.ActivityIdx-a.pageSize(), len(ag.Activity))
		}
	case "pgdown", "ctrl+d", " ":
		if ag.View == AgentViewActivity {
			ag.ActivityIdx = clampScroll(ag.ActivityIdx+a.pageSize(), len(ag.Activity))
		}
	}
	return a, nil
}

// selectedActivityTaskID returns the task id under the cursor in an agent's
// activity list.
func (a *App) selectedActivityTaskID() (string, bool) {
	ag := a.model.agentsTab
	if ag == nil || ag.ActivityIdx < 0 || ag.ActivityIdx >= len(ag.Activity) {
		return "", false
	}
	return ag.Activity[ag.ActivityIdx].TaskID, true
}

// handleTaskSubViewKey handles keys while a task detail/logs/workflow sub-view is open.
func (a *App) handleTaskSubViewKey(key string) (tea.Model, tea.Cmd) {
	t := a.model.tasksTab

	// Workflow monitor has its own key map.
	if t.View == TaskViewWorkflow {
		return a.handleWorkflowMonitorKey(key)
	}

	// Transcript viewer has its own key map.
	if t.View == TaskViewTranscript {
		return a.handleTranscriptKey(key)
	}

	// The board is a grid over the task list, so its cursor keys live here even
	// though everything else (detail, logs, approve, restart) is shared with the
	// list. Arrows move the (column, row) cursor and leave the board at its
	// edges — the board never traps the cursor.
	if t.View == TaskViewBoard {
		switch key {
		case "right":
			if t.BoardCol < a.boardColumnCount()-1 {
				t.BoardCol++
				t.BoardRow = 0
				return a, nil
			}
			// At the last column, → keeps its global meaning and switches tabs.
			a.model.NextTab()
			a.model.loading = true
			return a, a.fetchActiveTab()
		case "left":
			if t.BoardCol > 0 {
				t.BoardCol--
				t.BoardRow = 0
				return a, nil
			}
			// At the first column, fall through to the shared "back to the
			// list" case below instead of switching tabs.
		case "up":
			if t.BoardRow > 0 {
				t.BoardRow--
			}
			return a, nil
		case "down":
			t.BoardRow++ // clamped on render, where the column sizes are known
			return a, nil
		case "b":
			// Toggle back to the list. The matching list→board direction is
			// handled before the sub-view dispatch, in handleKeyMsg.
			t.View = TaskViewList
			return a, nil
		}
	}

	switch key {
	case "esc", "backspace", "h", "left":
		// Back to the list.
		t.View = TaskViewList
		t.Detail = nil
		t.Logs = nil
		t.InstanceHistory = nil
		t.LogScroll = 0
		t.DetailScroll = 0
		t.LogTaskID = ""
		t.LogHasMore = false
		t.LogLoadingMore = false
	case "d":
		if row, ok := a.selectedTask(); ok {
			a.model.loading = true
			return a, tea.Batch(a.beginNavigation("Loading task details…", a.fetchTaskDetail(row.TaskID, row.InternalTaskID)), a.refreshTaskPullsCmd(row.InternalTaskID))
		}
	case "a", "y", "n":
		if t.View == TaskViewDetail && t.DetailInstance != nil && t.DetailInstance.Approval != nil {
			return a.answerApproval(t.DetailInstance.Approval, key)
		}
		// On the board the card carries only the task, so the request is fetched
		// first and answered when it arrives (see boardApprovalCmd).
		if t.View == TaskViewBoard {
			if card, ok := a.selectedTask(); ok {
				return a, a.boardApprovalCmd(*card, key)
			}
		}
	case "l", "enter":
		if row, ok := a.selectedTask(); ok {
			a.model.loading = true
			return a, a.beginNavigation("Loading task history…", a.fetchTaskHistory(row.InternalTaskID, row.TaskID))
		}
	case "r":
		if row, ok := a.selectedTask(); ok {
			a.model.loading = true
			if t.View == TaskViewLogs {
				return a, a.beginNavigation("Loading task history…", a.fetchTaskHistory(row.InternalTaskID, row.TaskID))
			}
			return a, tea.Batch(a.beginNavigation("Loading task details…", a.fetchTaskDetail(row.TaskID, row.InternalTaskID)), a.refreshTaskPullsCmd(row.InternalTaskID))
		}
	case "up":
		if t.View == TaskViewLogs {
			t.LogFollow = false
			if t.LogScroll > 0 {
				t.LogScroll--
			} else if cmd := a.loadOlderLogsCmd(t); cmd != nil {
				return a, cmd // at top — pull in the next older page
			}
		} else if t.View == TaskViewDetail && t.DetailScroll > 0 {
			t.DetailScroll--
		}
	case "down":
		if t.View == TaskViewLogs && t.LogScroll < len(a.taskLogLines())-1 {
			t.LogScroll++
		} else if t.View == TaskViewDetail {
			t.DetailScroll++ // render clamps to the last full page
		}
	case "g", "home":
		if t.View == TaskViewLogs {
			t.LogScroll = 0
			t.LogFollow = false
		} else if t.View == TaskViewDetail {
			t.DetailScroll = 0
		}
	case "G", "end":
		if t.View == TaskViewLogs {
			t.LogScroll = lastIndex(len(a.taskLogLines()))
			t.LogFollow = true
		} else if t.View == TaskViewDetail {
			t.DetailScroll = len(a.taskDetailLines(t)) // render clamps to the last full page
		}
	case "pgup", "ctrl+u":
		if t.View == TaskViewLogs {
			t.LogFollow = false
			if t.LogScroll == 0 {
				if cmd := a.loadOlderLogsCmd(t); cmd != nil {
					return a, cmd
				}
			}
			t.LogScroll = clampScroll(t.LogScroll-a.pageSize(), len(a.taskLogLines()))
		} else if t.View == TaskViewDetail {
			t.DetailScroll -= a.pageSize()
			if t.DetailScroll < 0 {
				t.DetailScroll = 0
			}
		}
	case "pgdown", "ctrl+d", " ":
		if t.View == TaskViewLogs {
			t.LogScroll = clampScroll(t.LogScroll+a.pageSize(), len(a.taskLogLines()))
		} else if t.View == TaskViewDetail {
			t.DetailScroll += a.pageSize() // render clamps to the last full page
		}
	}
	return a, nil
}

// handleWorkflowMonitorKey handles keys inside the live workflow monitor.
func (a *App) handleWorkflowMonitorKey(key string) (tea.Model, tea.Cmd) {
	t := a.model.tasksTab
	inst := t.WorkflowInstance
	if inst == nil {
		t.View = TaskViewList
		return a, nil
	}

	switch key {
	case "esc", "backspace", "h", "left":
		if t.WorkflowShowLogs {
			t.WorkflowShowLogs = false
			t.WorkflowLogs = nil
			t.WorkflowLogStepID = ""
		} else {
			t.View = TaskViewList
			t.WorkflowInstance = nil
			t.WorkflowStepIdx = 0
			t.WorkflowLogs = nil
		}

	case "up", "k":
		if t.WorkflowShowLogs {
			t.WorkflowLogFollow = false
			if t.WorkflowLogScroll > 0 {
				t.WorkflowLogScroll--
			}
		} else if t.WorkflowStepIdx > 0 {
			t.WorkflowStepIdx--
			t.WorkflowLogs = nil
			t.WorkflowLogStepID = ""
			t.WorkflowShowLogs = false
		}

	case "down", "j":
		if t.WorkflowShowLogs {
			lines := a.wfStepLogLines()
			if t.WorkflowLogScroll < len(lines)-1 {
				t.WorkflowLogScroll++
			}
		} else if t.WorkflowStepIdx < len(inst.Steps)-1 {
			t.WorkflowStepIdx++
			t.WorkflowLogs = nil
			t.WorkflowLogStepID = ""
			t.WorkflowShowLogs = false
		}

	case "g", "home":
		if t.WorkflowShowLogs {
			t.WorkflowLogScroll = 0
			t.WorkflowLogFollow = false
		} else {
			t.WorkflowStepIdx = 0
		}

	case "G", "end":
		if t.WorkflowShowLogs {
			t.WorkflowLogScroll = lastIndex(len(a.wfStepLogLines()))
			t.WorkflowLogFollow = true
		} else {
			t.WorkflowStepIdx = lastIndex(len(inst.Steps))
		}

	case "pgup", "ctrl+u":
		if t.WorkflowShowLogs {
			t.WorkflowLogScroll = clampScroll(t.WorkflowLogScroll-a.pageSize(), len(a.wfStepLogLines()))
			t.WorkflowLogFollow = false
		} else {
			t.WorkflowStepIdx = clampScroll(t.WorkflowStepIdx-a.pageSize(), len(inst.Steps))
		}

	case "pgdown", "ctrl+d", " ":
		if t.WorkflowShowLogs {
			t.WorkflowLogScroll = clampScroll(t.WorkflowLogScroll+a.pageSize(), len(a.wfStepLogLines()))
		} else {
			t.WorkflowStepIdx = clampScroll(t.WorkflowStepIdx+a.pageSize(), len(inst.Steps))
		}

	case "]", ">":
		// Switch to a newer workflow instance (forward in time). The slice is
		// newest-first, so newer = a lower index.
		if !t.WorkflowShowLogs && t.WorkflowInstanceIdx > 0 {
			a.selectWorkflowInstance(t, t.WorkflowInstanceIdx-1)
		}

	case "[", "<":
		// Switch to an older workflow instance (back in time, e.g. triage).
		if !t.WorkflowShowLogs && t.WorkflowInstanceIdx < len(t.WorkflowInstances)-1 {
			a.selectWorkflowInstance(t, t.WorkflowInstanceIdx+1)
		}

	case "-", "_":
		// Narrow the step list, giving the detail/log panel more room. Works in
		// both sub-views: the split is what you adjust while reading logs.
		adjustWorkflowSplit(t, -wfMonitorSplitStepPct)

	case "+", "=":
		// Widen the step list.
		adjustWorkflowSplit(t, wfMonitorSplitStepPct)

	case "l", "enter":
		// Open logs for the selected step.
		if !t.WorkflowShowLogs && t.WorkflowStepIdx < len(inst.Steps) {
			step := inst.Steps[t.WorkflowStepIdx]
			a.model.loading = true
			return a, a.fetchWorkflowStepLogs(inst.CellID, step.StepID, step.StartedAt, step.FinishedAt, true)
		}

	case "r":
		// Refresh the monitor: the shown instance, plus the task's instance list
		// so a workflow started since the view opened shows up.
		if inst != nil {
			a.model.loading = true
			cmds := []tea.Cmd{a.refreshWorkflowMonitor(inst.ID, inst.CellID)}
			if t.WorkflowTaskID != "" {
				cmds = append(cmds, a.refreshWorkflowInstances(t.WorkflowTaskID))
			}
			return a, tea.Batch(cmds...)
		}

	case "X":
		// Stop the workflow instance (no restart).
		a.model.confirmAction = "stop"
		a.model.confirmTaskID = inst.ID

	case "R":
		// Restart the whole workflow (force-restart the cell).
		a.model.confirmAction = "restart"
		a.model.confirmTaskID = inst.CellID

	case "a", "y", "n":
		if inst.Approval != nil {
			return a.answerApproval(inst.Approval, key)
		}
	}
	return a, nil
}

// selectWorkflowInstance points the monitor at a different workflow instance for
// the same task and resets the step cursor and log panel to that instance.
func (a *App) selectWorkflowInstance(t *TasksTab, idx int) {
	if idx < 0 || idx >= len(t.WorkflowInstances) {
		return
	}
	t.WorkflowInstanceIdx = idx
	t.WorkflowInstance = t.WorkflowInstances[idx]
	t.WorkflowStepIdx = 0
	t.WorkflowLogs = nil
	t.WorkflowLogScroll = 0
	t.WorkflowLogStepID = ""
	t.WorkflowShowLogs = false
}

// handleWorkflowsKey handles keys in the static Workflows config tab.
func (a *App) handleWorkflowsKey(key string) (tea.Model, tea.Cmd) {
	wt := a.model.workflowsTab
	if wt == nil {
		return a, nil
	}
	switch key {
	case "up", "k":
		if wt.Focus == WorkflowsViewList {
			if wt.SelectedIdx > 0 {
				wt.SelectedIdx--
				wt.StepIdx = 0
				wt.StepScroll = 0
			}
		} else {
			if wt.StepIdx > 0 {
				wt.StepIdx--
				// StepScroll is adjusted by the renderer to keep StepIdx visible.
			}
		}
	case "down", "j":
		if wt.Focus == WorkflowsViewList {
			if wt.SelectedIdx < len(wt.Workflows)-1 {
				wt.SelectedIdx++
				wt.StepIdx = 0
				wt.StepScroll = 0
			}
		} else {
			if wt.SelectedIdx < len(wt.Workflows) {
				steps := wt.Workflows[wt.SelectedIdx].Steps
				if wt.StepIdx < len(steps)-1 {
					wt.StepIdx++
					// StepScroll is adjusted by the renderer to keep StepIdx visible.
				}
			}
		}
	case "enter", "right", "l":
		wt.Focus = WorkflowsViewSteps
		wt.StepIdx = 0
		wt.StepScroll = 0
	case "esc", "left", "h", "backspace":
		wt.Focus = WorkflowsViewList
	}
	return a, nil
}

// pageSize approximates the number of visible body rows in a tab, used for
// page-up/down scrolling. Mirrors the box body height in View.
func (a *App) pageSize() int {
	n := a.model.height - 5
	if n < 1 {
		n = 1
	}
	return n
}

// pinToTail returns the scroll offset that anchors a viewport of rows lines to
// the end of total lines — the start of the last full page (0 when everything
// fits). Renderers use it to keep follow-mode log views pinned to the tail.
func pinToTail(total, rows int) int {
	off := total - rows
	if off < 0 {
		return 0
	}
	return off
}

// clampScroll clamps a scroll offset to [0, total-1].
func clampScroll(v, total int) int {
	if v < 0 || total == 0 {
		return 0
	}
	if v > total-1 {
		return total - 1
	}
	return v
}

// lastIndex returns the index of the last line (0 when empty).
func lastIndex(total int) int {
	if total <= 0 {
		return 0
	}
	return total - 1
}

// selectedTask returns the TaskItem under the cursor in the Tasks list. It
// indexes the filtered/sorted view (what the user actually sees), not the raw
// History — SelectedIdx tracks the filtered list.
func (a *App) selectedTask() (*TaskItem, bool) {
	t := a.model.tasksTab
	if t == nil {
		return nil, false
	}
	// The board addresses a task by (column, row) rather than by list index.
	// Resolving it here rather than in each key handler is what makes every
	// existing action — detail, logs, approve, restart, stop — work on a card
	// with the same key and no duplicated wiring.
	if t.View == TaskViewBoard {
		if card := a.selectedBoardTask(t); card != nil {
			return card, true
		}
		return nil, false
	}
	rows := a.filteredTasks(t)
	if t.SelectedIdx < 0 || t.SelectedIdx >= len(rows) {
		return nil, false
	}
	return &rows[t.SelectedIdx], true
}

// selectedTaskID returns the drill key (legacy cell id) of the task under the
// cursor in the Tasks list — what the execution/logs/workflow machinery keys on.
func (a *App) selectedTaskID() (string, bool) {
	row, ok := a.selectedTask()
	if !ok {
		return "", false
	}
	return row.TaskID, true
}

// focusedTaskItem returns the task the user is currently looking at in the
// Tasks tab. Each sub-view addresses its task differently — the board by
// (column, row), the workflow monitor by WorkflowTaskID, the detail view by its
// loaded item, the list by the cursor — so resolving it here, once, is what
// keeps every focused-task action on the same task. Indexing the filtered list
// directly from a per-view helper is what made (o)/(p) miss on the board and in
// the monitor (#527).
func (a *App) focusedTaskItem() (*TaskItem, bool) {
	t := a.model.tasksTab
	if t == nil {
		return nil, false
	}
	// The board addresses a task by (column, row) rather than by list index.
	// Below its legibility floor the tab renders the list instead of the board
	// (see renderTasksTab), so fall through and resolve the row the user can
	// actually see rather than a board cursor that is no longer drawn.
	if t.View == TaskViewBoard {
		if a.boardColumnCount() > 0 {
			if card := a.selectedBoardTask(t); card != nil {
				return card, true
			}
			return nil, false
		}
	} else if t.View == TaskViewDetail && t.Detail != nil {
		return t.Detail, true
	} else if t.View == TaskViewWorkflow && t.WorkflowTaskID != "" {
		// The monitor's own task, not whatever the list cursor happens to sit on:
		// a re-sorted list underneath would otherwise retarget the action. The row
		// may have scrolled out of the loaded window, in which case there is no
		// TaskItem to return; focusedTaskID still reports WorkflowTaskID then.
		for i := range t.History {
			it := &t.History[i]
			if it.TaskID == t.WorkflowTaskID || it.DrillKey == t.WorkflowTaskID {
				return it, true
			}
		}
		return nil, false
	}
	rows := a.filteredTasks(t)
	if t.SelectedIdx < 0 || t.SelectedIdx >= len(rows) {
		return nil, false
	}
	return &rows[t.SelectedIdx], true
}

// focusedTaskURL returns the source URL of the task the user is currently
// looking at — the focused item in the Tasks tab (list, board, detail, or
// workflow monitor), or the task drilled into from an agent's activity. Reports
// false when there is no URL.
func (a *App) focusedTaskURL() (string, bool) {
	switch a.model.ActiveTab() {
	case "Tasks":
		item, ok := a.focusedTaskItem()
		if !ok {
			return "", false
		}
		return item.URL, item.URL != ""
	case "Agents":
		ag := a.model.agentsTab
		if ag == nil {
			return "", false
		}
		if ag.View == AgentViewActivity || ag.View == AgentViewTaskLogs {
			if ag.ActivityIdx >= 0 && ag.ActivityIdx < len(ag.Activity) {
				u := ag.Activity[ag.ActivityIdx].URL
				return u, u != ""
			}
		}
	case "Running":
		rt := a.model.runningTab
		if rt == nil || rt.SelectedIdx < 0 {
			return "", false
		}
		if rt.SelectedIdx < len(rt.Agents) {
			u := rt.Agents[rt.SelectedIdx].TaskURL
			return u, u != ""
		}
		// A waiting workflow has no execution row to carry the link, so it
		// comes from the task's source binding instead. Without this branch `o`
		// did nothing on a waiting row while the footer still advertised it.
		w, ok := rt.selectedWaiting()
		if !ok {
			return "", false
		}
		return w.TaskURL, w.TaskURL != ""
	}
	return "", false
}

// focusedTaskPulls returns the persisted pull requests of the task the user is
// currently looking at, across the same views as focusedTaskURL. Reports false
// when there is no focused task.
func (a *App) focusedTaskPulls() ([]PullRequestItem, bool) {
	switch a.model.ActiveTab() {
	case "Tasks":
		item, ok := a.focusedTaskItem()
		if !ok {
			return nil, false
		}
		return item.PullRequests, true
	case "Agents":
		ag := a.model.agentsTab
		if ag == nil {
			return nil, false
		}
		if ag.View == AgentViewActivity || ag.View == AgentViewTaskLogs {
			if ag.ActivityIdx >= 0 && ag.ActivityIdx < len(ag.Activity) {
				return ag.Activity[ag.ActivityIdx].PullRequests, true
			}
		}
	}
	return nil, false
}

// focusedTaskPRURL returns the most recent pull request URL of the focused task —
// the tail of its PR list, since the list is ordered oldest-first. Reports false
// when the task has no PR (then the (p) key is a no-op, like (o) with no URL).
func (a *App) focusedTaskPRURL() (string, bool) {
	prs, ok := a.focusedTaskPulls()
	if !ok || len(prs) == 0 {
		return "", false
	}
	u := prs[len(prs)-1].URL
	return u, u != ""
}

// focusedTaskID returns the task ID the user is currently focused on.
func (a *App) focusedTaskID() (string, bool) {
	switch a.model.ActiveTab() {
	case "Tasks":
		if t := a.model.tasksTab; t != nil && t.View == TaskViewWorkflow && t.WorkflowTaskID != "" {
			// The monitor's own task, not whatever the list cursor happens to
			// sit on: a re-sorted list underneath would otherwise retarget the
			// action. Kept ahead of the shared resolver because the row can
			// have scrolled out of the loaded window.
			return t.WorkflowTaskID, true
		}
		if item, ok := a.focusedTaskItem(); ok {
			return item.TaskID, true
		}
	case "Agents":
		ag := a.model.agentsTab
		if ag == nil {
			return "", false
		}
		if ag.View == AgentViewActivity || ag.View == AgentViewTaskLogs {
			if ag.ActivityIdx >= 0 && ag.ActivityIdx < len(ag.Activity) {
				return ag.Activity[ag.ActivityIdx].TaskID, true
			}
		}
	case "Running":
		// The row under the cursor in the Running tab. The tab lists the
		// processes working right now, and a task acted on from here is the
		// one the user is looking at.
		if id, ok := a.selectedRunningTaskID(); ok {
			return id, true
		}
	}
	return "", false
}

// restartTaskCmd sends a force-restart request to the daemon via the IPC socket
// and reports the outcome as a noticeMsg.
//
// Every failure here used to be discarded — transport errors returned nil and the
// status code was never read — so a 404 ("that id is an internal task id, not a
// cell id") and a successful restart were indistinguishable on screen: the modal
// closed and nothing happened. The daemon's message is the whole diagnosis, so it
// goes to the user verbatim.
// deleteTaskCmd permanently removes a task and everything attached to it.
//
// It calls the same endpoint the `apiary delete` command does, so the two
// cannot drift: the dashboard is not a second implementation of "delete a
// task", it is a way to reach the one that exists.
//
// The daemon does the work, not the dashboard: it cancels the run in flight,
// closes the workflow instances, and removes the bindings, logs and the task
// row. Doing it in the daemon is what makes it safe — the daemon knows what
// else is holding a reference to the task.
func (a *App) deleteTaskCmd(taskID string) tea.Cmd {
	return func() tea.Msg {
		socketPath := a.socketPath
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		}
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		// PathEscape: the reference may be a GitHub "#1953", and a raw '#' would
		// be read as a URL fragment, leaving the daemon with an empty id.
		resp, err := client.Post("http://apiary/tasks/delete/"+neturl.PathEscape(taskID), "application/json", nil)
		if err != nil {
			return noticeMsg{text: fmt.Sprintf("Delete failed: cannot reach daemon: %v", err), isErr: true}
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusOK {
			msg := strings.TrimSpace(string(body))
			if msg == "" {
				msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			return noticeMsg{text: "Delete failed: " + msg, isErr: true}
		}
		return noticeMsg{text: fmt.Sprintf("Deleted %s — its workflows, steps and logs are gone", taskID)}
	}
}

func (a *App) restartTaskCmd(taskID string) tea.Cmd {
	return func() tea.Msg {
		socketPath := a.socketPath
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		}
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		// PathEscape: the reference may be a GitHub "#1953", and a raw '#' would be
		// read as a URL fragment, leaving the daemon with an empty id.
		resp, err := client.Post("http://apiary/restart/"+neturl.PathEscape(taskID), "application/json", nil)
		if err != nil {
			return noticeMsg{text: fmt.Sprintf("Restart failed: cannot reach daemon: %v", err), isErr: true}
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode != http.StatusOK {
			msg := strings.TrimSpace(string(body))
			if msg == "" {
				msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
			}
			return noticeMsg{text: "Restart failed: " + msg, isErr: true}
		}

		var res daemon.RestartResult
		if err := json.Unmarshal(body, &res); err != nil {
			return noticeMsg{text: fmt.Sprintf("Restarted %s", taskID)}
		}
		// res.Label() prefers the item's own reference (CDT-123, #1953) over the
		// cell id, which on sources like Jira is an opaque number the user has
		// never seen.
		switch {
		case res.Dispatched == 0:
			return noticeMsg{text: fmt.Sprintf("Restarted %s — but no workflow matches it right now, so nothing was dispatched", res.Label()), isErr: true}
		default:
			text := fmt.Sprintf("Restarted %s — dispatched %d workflow(s): %s", res.Label(), res.Dispatched, strings.Join(res.Workflows, ", "))
			if len(res.Overridden) > 0 {
				text += " (overrode " + strings.Join(res.Overridden, ", ") + ")"
			}
			return noticeMsg{text: text}
		}
	}
}

// refreshTaskPullsCmd asks the daemon to (re)discover the task's pull requests from
// its source and persist them. The daemon holds the source adapters/credentials;
// the dashboard then reads the persisted list from its own DB. No-op for rows with
// no internal task id (e.g. Agents-tab history rows). On success it emits a
// taskPullsRefreshedMsg so the open detail reloads with the fresh PRs.
func (a *App) refreshTaskPullsCmd(internalTaskID string) tea.Cmd {
	if internalTaskID == "" {
		return nil
	}
	socketPath := a.socketPath
	return func() tea.Msg {
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		}
		client := &http.Client{Transport: transport, Timeout: 8 * time.Second}
		url := fmt.Sprintf("http://apiary/tasks/pulls/refresh/%s", internalTaskID)
		resp, err := client.Post(url, "application/json", nil)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil
		}
		return taskPullsRefreshedMsg{internalTaskID: internalTaskID}
	}
}

func (a *App) clearLogsCmd(taskID string) tea.Cmd {
	return func() tea.Msg {
		socketPath := a.socketPath
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			},
		}
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		url := fmt.Sprintf("http://apiary/clearlogs/%s", taskID)
		resp, err := client.Post(url, "application/json", nil)
		if err != nil {
			return noticeMsg{text: fmt.Sprintf("Clear logs failed: cannot reach daemon: %v", err), isErr: true}
		}
		defer resp.Body.Close()
		if msg, ok := ipcFailure(resp, "Clear logs"); !ok {
			return msg
		}
		return noticeMsg{text: fmt.Sprintf("Cleared logs for %s", taskID)}
	}
}

// ipcFailure turns a non-2xx IPC response into a noticeMsg carrying the daemon's
// own message. ok is true when the response was a success and the caller should
// build its own notice.
func ipcFailure(resp *http.Response, action string) (noticeMsg, bool) {
	if resp.StatusCode < 400 {
		return noticeMsg{}, true
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return noticeMsg{text: action + " failed: " + msg, isErr: true}, false
}

// stopInstanceCmd sends a POST /instances/stop/{id} request to stop a workflow
// instance without re-dispatching it.
func (a *App) stopInstanceCmd(instanceID string) tea.Cmd {
	return func() tea.Msg {
		transport := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", a.socketPath)
			},
		}
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		url := fmt.Sprintf("http://apiary/instances/stop/%s", instanceID)
		resp, err := client.Post(url, "application/json", nil)
		if err != nil {
			return noticeMsg{text: fmt.Sprintf("Stop failed: cannot reach daemon: %v", err), isErr: true}
		}
		defer resp.Body.Close()
		if msg, ok := ipcFailure(resp, "Stop"); !ok {
			return msg
		}
		return noticeMsg{text: fmt.Sprintf("Stopped workflow instance %s", instanceID)}
	}
}

// approvalActor returns the name recorded against an approval response. It is
// provenance for the audit timeline — who was at the keyboard — not an identity
// check: the daemon only authorizes an actor when the request names approvers.
func approvalActor() string {
	if actor := os.Getenv("USER"); actor != "" {
		return actor
	}
	return "dashboard-user"
}

// approvalResponseCmd answers a pending approval request. values carries the
// step's structured fields (nil for a plain y/n gate) and reaches the workflow as
// memory.<field>.
//
// It reports what the daemon said. The previous version discarded the response
// entirely, so a refusal — an unauthorized actor, a missing required field, a
// gate someone else had already answered — looked exactly like success.
func (a *App) approvalResponseCmd(requestID, decision, outcome string, values map[string]any, feedback string) tea.Cmd {
	return func() tea.Msg {
		actor := approvalActor()
		payload := map[string]any{
			"decision":        decision,
			"actor":           actor,
			"idempotency_key": fmt.Sprintf("dashboard:%s:%s:%s", requestID, actor, outcome),
		}
		if outcome != "" {
			payload["outcome"] = outcome
		}
		if len(values) > 0 {
			payload["values"] = values
		}
		if feedback != "" {
			payload["feedback"] = feedback
		}
		body, _ := json.Marshal(payload)
		transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", a.socketPath)
		}}
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		req, _ := http.NewRequest(http.MethodPost, "http://apiary/approvals/"+requestID+"/respond", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return noticeMsg{text: fmt.Sprintf("Approval failed: cannot reach daemon: %v", err), isErr: true}
		}
		defer resp.Body.Close()
		if msg, ok := ipcFailure(resp, "Approval"); !ok {
			return msg
		}
		var out struct {
			Resolved  bool `json:"resolved"`
			Approvals int  `json:"approvals"`
			Required  int  `json:"required"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		verb := map[string]string{"approve": "Approved", "reject": "Rejected"}[decision]
		if verb == "" {
			verb = "Recorded"
		}
		if !out.Resolved {
			// A quorum gate that still needs other approvers.
			return noticeMsg{text: fmt.Sprintf("%s — %d of %d approvals recorded, still waiting", verb, out.Approvals, out.Required)}
		}
		return noticeMsg{text: verb + " — workflow resuming"}
	}
}

// openWorkflowMonitorOrLogs opens the workflow monitor if the task has a
// workflow instance, or the logs view otherwise.
func (a *App) openWorkflowMonitorOrLogs(taskID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		if items := listWorkflowInstanceItems(ctx, dbConn, taskID); len(items) > 0 {
			return workflowMonitorMsg{taskID: taskID, instances: items}
		}
		// No workflow instance — fall back to logs view.
		return taskLogsMsg{taskID: taskID, logs: nil, detail: nil}
	}
}

// listWorkflowInstanceItems loads every workflow instance bound to a task,
// newest first. A task can fan out to several instances over its life (e.g.
// triage → implementation), and the monitor switches between them with [ and ].
func listWorkflowInstanceItems(ctx context.Context, dbConn *db.Client, taskID string) []*WorkflowInstanceItem {
	if dbConn == nil {
		return nil
	}
	insts, err := dbConn.ListWorkflowInstancesByCell(ctx, taskID)
	if err != nil || len(insts) == 0 {
		return nil
	}
	items := make([]*WorkflowInstanceItem, 0, len(insts))
	for i := range insts {
		items = append(items, buildWorkflowInstanceItem(ctx, dbConn, &insts[i]))
	}
	return items
}

// refreshWorkflowInstances re-lists the open monitor's instances so a workflow
// started manually (Shift+W) shows up on its own, without leaving the view and
// re-entering it.
func (a *App) refreshWorkflowInstances(taskID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		items := listWorkflowInstanceItems(ctx, dbConn, taskID)
		if len(items) == 0 {
			return nil
		}
		return workflowInstancesRefreshMsg{taskID: taskID, instances: items}
	}
}

// workflowInstancesRefreshMsg carries a re-listed instance set for the open monitor.
type workflowInstancesRefreshMsg struct {
	taskID    string
	instances []*WorkflowInstanceItem
}

// applyApprovalPrompt loads the pending approval request for an instance parked
// at an approval step and shows the operator what it is actually asking.
//
// Both call sites used to overwrite Message with a fixed string — "Awaiting human
// approval — reply on the task to resume or abort." — which threw away the step's
// own question and, worse, gave advice that only ever applied to a resume_on gate.
// A gate with no source trigger cannot be answered by replying on the task at all,
// so the banner was telling operators to do the one thing that does nothing.
//
// The message the step declared is the prompt; the keys to answer it come from
// renderWorkflowSteps. The fixed line survives only as a fallback for an instance
// whose request row is missing or carries no message, since an empty Message
// hides the banner (and its key hints) entirely.
func applyApprovalPrompt(ctx context.Context, dbConn *db.Client, item *WorkflowInstanceItem) {
	if item == nil || !blockedOnApproval(item.State, item.BlockedReason) {
		return
	}
	if dbConn != nil {
		item.Approval, _ = dbConn.GetApprovalByInstance(ctx, item.ID)
	}
	if item.Approval != nil && strings.TrimSpace(item.Approval.Message) != "" {
		item.Message = item.Approval.Message
		return
	}
	item.Message = "Awaiting human approval."
}

// buildWorkflowInstanceItem hydrates a WorkflowInstanceItem (steps + per-step
// usage) from a stored workflow instance, for the live monitor views.
func buildWorkflowInstanceItem(ctx context.Context, dbConn *db.Client, inst *db.WorkflowInstance) *WorkflowInstanceItem {
	item := &WorkflowInstanceItem{
		ID:            inst.ID,
		Workflow:      inst.WorkflowID,
		State:         inst.State,
		BlockedReason: inst.BlockedReason,
		CellID:        inst.CellID,
		CreatedAt:     inst.CreatedAt,
	}
	applyApprovalPrompt(ctx, dbConn, item)
	steps, err := dbConn.ListStepRuns(ctx, inst.ID)
	if err == nil {
		usage := loadStepUsageFallback(ctx, dbConn, inst.ID, steps)
		now := time.Now()
		for _, s := range steps {
			si := WorkflowStepItem{
				StepID:        s.StepID,
				Agent:         s.AgentID,
				State:         s.State,
				BlockedReason: s.BlockedReason,
				SkippedReason: s.SkippedReason,
				Duration:      wfStepDuration(s, now),
				Cached:        s.SkippedCached,
				Output:        s.Output,
				Summary:       s.Summary,
				StartedAt:     s.StartedAt,
				FinishedAt:    s.FinishedAt,
			}
			si.InputTokens, si.OutputTokens, si.TotalTokens, si.NumTurns, si.NumToolCalls, si.CostUSD =
				stepUsageFromMap(s, usage)
			item.Steps = append(item.Steps, si)
		}
		aggregateInstance(item)
	}
	if polls, err := dbConn.ListCIPollChecks(ctx, inst.ID); err == nil {
		item.CIPolls = mapCIPolls(polls)
	}
	return item
}

// loadStepUsageFallback fetches the per-instance executions usage map, but only
// when at least one step lacks its own rollup — modern instances (every step_run
// carries usage) skip the query entirely. This replaces the old per-step
// GetStepUsage fan-out (N+1) with at most one query per instance.
func loadStepUsageFallback(ctx context.Context, dbConn *db.Client, instID string, steps []db.StepRun) map[string]db.Execution {
	for _, s := range steps {
		if !db.StepRunHasUsage(s) {
			if m, err := dbConn.GetInstanceStepUsage(ctx, instID); err == nil {
				return m
			}
			return nil
		}
	}
	return nil
}

// stepUsageFromMap returns a step's token/turn/cost rollup, preferring the
// step_runs row's own summed columns and falling back to the per-instance usage
// map (loadStepUsageFallback) for older steps that predate the rollup. Returns
// zeros when neither carries usage.
func stepUsageFromMap(s db.StepRun, usage map[string]db.Execution) (in, out, total, turns, calls int, cost float64) {
	if db.StepRunHasUsage(s) {
		return s.InputTokens, s.OutputTokens, s.TotalTokens, s.NumTurns, s.NumToolCalls, s.CostUSD
	}
	if u, ok := usage[s.StepID]; ok {
		return u.InputTokens, u.OutputTokens, u.TotalTokens, u.NumTurns, u.NumToolCalls, u.CostUSD
	}
	return 0, 0, 0, 0, 0, 0
}

// aggregateInstance fills an instance's span and token totals from its steps:
// StartedAt = earliest step start, FinishedAt = latest step finish, tokens/cost
// summed. This lets a workflow report its true wall-clock span and spend rather
// than inheriting only the last execution's numbers.
func aggregateInstance(item *WorkflowInstanceItem) {
	for _, s := range item.Steps {
		if s.StartedAt != nil && (item.StartedAt == nil || s.StartedAt.Before(*item.StartedAt)) {
			item.StartedAt = s.StartedAt
		}
		if s.FinishedAt != nil && (item.FinishedAt == nil || s.FinishedAt.After(*item.FinishedAt)) {
			item.FinishedAt = s.FinishedAt
		}
		item.InputTokens += s.InputTokens
		item.OutputTokens += s.OutputTokens
		item.TotalTokens += s.TotalTokens
		item.CacheCreationTokens += s.CacheCreationTokens
		item.CacheReadTokens += s.CacheReadTokens
		item.CostUSD += s.CostUSD
	}
}

// mapCIPolls converts recorded CI poll rows into dashboard view-models.
func mapCIPolls(checks []db.CIPollCheck) []CIPollItem {
	out := make([]CIPollItem, 0, len(checks))
	for _, c := range checks {
		out = append(out, CIPollItem{
			StepID:    c.StepID,
			Status:    c.Status,
			PRURL:     c.PRURL,
			Detail:    c.Detail,
			CheckedAt: c.CheckedAt,
		})
	}
	return out
}

// refreshWorkflowMonitor re-fetches a workflow instance and its steps for the
// live monitor, updating states in-place (without resetting the step cursor).
func (a *App) refreshWorkflowMonitor(instanceID, cellID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		if dbConn == nil {
			return nil
		}
		inst, err := dbConn.GetWorkflowInstance(ctx, instanceID)
		if err != nil || inst == nil {
			return nil
		}
		// Preserve the step cursor — return a monitor refresh, not a full reset.
		return workflowMonitorRefreshMsg{instance: buildWorkflowInstanceItem(ctx, dbConn, inst)}
	}
}

// workflowMonitorRefreshMsg carries a live-refresh of the instance (no cursor reset).
type workflowMonitorRefreshMsg struct{ instance *WorkflowInstanceItem }

// fetchWorkflowStepLogs fetches task logs scoped to a specific step's time window.
// open marks a user-initiated panel open; a live-tail refresh passes false so the
// handler swaps data without resetting the scroll position.
func (a *App) fetchWorkflowStepLogs(cellID, stepID string, from, to *time.Time, open bool) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		var logs []LogEntry
		if dbConn != nil {
			if rows, err := dbConn.GetTaskLogsInRange(ctx, cellID, from, to); err == nil {
				for _, l := range rows {
					logs = append(logs, LogEntry{
						Timestamp: l.Timestamp,
						Level:     l.Level,
						Message:   l.Message,
					})
				}
			}
		}
		return workflowStepLogsMsg{stepID: stepID, open: open, logs: logs}
	}
}

// fetchWorkflowsConfig fetches workflow definitions from the local config and
// enriches them with how long their runs took in the selected window.
//
// The two reads are deliberately independent: the tab's primary job is showing
// what the config defines, so a locked, missing or slow database must cost it
// the figures, not the rows. The durations query is bounded like every other tab
// query, and a workflow or step with no finished run simply has no distribution
// to show.
func (a *App) fetchWorkflowsConfig() tea.Cmd {
	cfg := a.cfg
	dbConn := a.dbConn
	// Captured on the event loop; the goroutine must not read the model. Sent
	// back in the message so a stale window's durations are dropped rather than
	// printed under a header naming another window.
	window := a.model.metricsWindow
	return func() tea.Msg {
		// One clock reading for the whole fetch: the start handed to the store
		// and the start the message carries back must be the same instant, or
		// the header could claim a window the figures were not measured over.
		since := window.Start(time.Now())

		var items []WorkflowConfigItem
		if cfg != nil {
			for _, wf := range cfg.Workflows {
				item := WorkflowConfigItem{
					ID:          wf.ID,
					Description: wf.Description,
				}
				for _, step := range wf.Steps {
					stype := step.Type
					if stype == "" {
						stype = "agent"
					}
					item.Steps = append(item.Steps, WorkflowStepDef{
						ID:        step.ID,
						Type:      stype,
						Agent:     step.Agent,
						Condition: step.Condition,
						Prompt:    step.Prompt,
					})
				}
				items = append(items, item)
			}
		}

		msg := workflowsConfigMsg{workflows: items, window: window, since: since}
		if dbConn == nil {
			msg.metricsUnavailable = true
			return msg
		}

		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		// A zero since is all time; the store reads it as "no lower bound".
		workflowRows, stepRows, err := dbConn.GetWorkflowDurations(ctx, since)
		if err != nil {
			msg.metricsUnavailable = true
			return msg
		}

		byWorkflow := make(map[string]*db.WorkflowDurations, len(workflowRows))
		for i := range workflowRows {
			r := workflowRows[i] // its own copy, so the map does not share one loop variable
			byWorkflow[r.WorkflowID] = &r
		}
		byStep := make(map[string]map[string]*db.StepDurations, len(items))
		for i := range stepRows {
			r := stepRows[i]
			if byStep[r.WorkflowID] == nil {
				byStep[r.WorkflowID] = make(map[string]*db.StepDurations, len(stepRows))
			}
			byStep[r.WorkflowID][r.StepID] = &r
		}

		// Attach by id rather than relying on the query's ordering: the config
		// list has its own order and the durations come back busiest-first.
		for i := range items {
			items[i].Durations = byWorkflow[items[i].ID]
			steps := byStep[items[i].ID]
			for j := range items[i].Steps {
				items[i].Steps[j].Durations = steps[items[i].Steps[j].ID]
			}
		}
		return msg
	}
}

// wfStepLogLines returns the log lines for the currently-selected workflow step.
func (a *App) wfStepLogLines() []string {
	t := a.model.tasksTab
	if t == nil {
		return nil
	}
	return a.logEntryLines(t.WorkflowLogs)
}

// updateAgentConfigCmd sends a PATCH /api/config/agent/{id} request to the
// daemon via the IPC socket to hot-reload model, runner, or max_workers.
// Falls back to direct file modification if the socket is unreachable.
// Always updates the local in-memory config so re-fetches reflect the change.
func (a *App) updateAgentConfigCmd(agentID, model, runner string, maxWorkers int) tea.Cmd {
	return func() tea.Msg {
		diff := config.AgentDiff{ID: agentID, Model: model, Runner: runner, MaxWorkers: maxWorkers}

		// 1. Try socket (dispatcher running)
		socketOK := a.patchAgentViaSocket(agentID, model, runner, maxWorkers) == nil

		// 2. Update local in-memory config (so re-fetches show the change)
		if a.cfg != nil {
			if !socketOK {
				// Socket failed — persist directly to file
				paths := []string{"apiary.yaml", ".apiary/apiary.yaml"}
				for _, p := range paths {
					if _, err := os.Stat(p); err == nil {
						_ = a.cfg.ApplyAgentDiff(p, diff)
						break
					}
				}
			} else {
				// Socket succeeded — still update local config in memory
				a.cfg.ApplyAgentDiff("", diff)
			}
		}
		return nil
	}
}

func (a *App) patchAgentViaSocket(agentID, model, runner string, maxWorkers int) error {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", a.socketPath)
		},
	}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}

	body := map[string]any{}
	if model != "" {
		body["model"] = model
	}
	if runner != "" {
		body["runner"] = runner
	}
	if maxWorkers > 0 {
		body["max_workers"] = maxWorkers
	}
	payload, _ := json.Marshal(body)
	url := fmt.Sprintf("http://apiary/api/config/agent/%s", agentID)

	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("socket returned %d", resp.StatusCode)
	}
	return nil
}

// openURLCmd opens a URL in the user's default browser without blocking the UI.
func openURLCmd(target string) tea.Cmd {
	return func() tea.Msg {
		_ = openInBrowser(target)
		return nil
	}
}

// openInBrowser launches the OS default handler for a URL.
func openInBrowser(target string) error {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name, args = "open", []string{target}
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", target}
	default:
		name, args = "xdg-open", []string{target}
	}
	return exec.Command(name, args...).Start()
}

// ── commands (run in goroutines; must NOT touch a.model) ─────────────────────

func tickCmd() tea.Cmd {
	return tea.Tick(refreshInterval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

// spinnerInterval drives the loading animation. It is far faster than the data
// refresh tick so the spinner reads as smooth motion while a query is in flight.
const spinnerInterval = 100 * time.Millisecond

// spinnerFrames are the heavy braille "orbit" cycle used by every loading
// indicator. The filled cells (vs. a sparse dot pattern) give the rotation
// strong contrast so the motion reads clearly across terminal fonts.
var spinnerFrames = []string{"⣾", "⣽", "⣻", "⢿", "⡿", "⣟", "⣯", "⣷"}

func spinnerTickCmd() tea.Cmd {
	return tea.Tick(spinnerInterval, func(t time.Time) tea.Msg {
		return spinnerTickMsg(t)
	})
}

// loadingLine renders the current spinner frame followed by a muted label, used
// in place of an "empty" message while a view is waiting on its first query.
func (a *App) loadingLine(label string) string {
	frame := spinnerFrames[a.model.spinnerFrame%len(spinnerFrames)]
	return StyleWarning.Render(frame) + " " + StyleMuted.Render(label)
}

// fetchActiveTab returns the query command for whichever tab is active. It is
// always called from Update (event loop), so reading the active tab is safe.
func (a *App) fetchActiveTab() tea.Cmd {
	if a.navigationLabel != "" {
		return nil
	}
	switch a.model.ActiveTab() {
	case "Overview":
		return tea.Batch(a.fetchOverview(), a.fetchResources())
	case "Tasks":
		// Sub-views live-refresh by id (not by list index), so the open Detail/Logs
		// stay current without re-sorting History under the cursor — which would make
		// the SelectedIdx-keyed reload (r/d/l) target a different task than the one on
		// screen. The list itself is only re-queried while it (not a sub-view) shows.
		if t := a.model.tasksTab; t != nil {
			switch t.View {
			case TaskViewWorkflow:
				var cmds []tea.Cmd
				// A manual run was started from this screen: re-list the task's
				// instances until the new one appears (or the wait times out, so a
				// run the daemon never dispatched does not poll forever).
				if t.WorkflowAwaitTicks > 0 && t.WorkflowTaskID != "" {
					t.WorkflowAwaitTicks--
					cmds = append(cmds, a.refreshWorkflowInstances(t.WorkflowTaskID))
				}
				if inst := t.WorkflowInstance; inst != nil {
					cmds = append(cmds, a.refreshWorkflowMonitor(inst.ID, inst.CellID))
					// Live-tail the open step-log panel (throttled like the logs view).
					if t.WorkflowShowLogs && t.WorkflowLogStepID != "" &&
						t.WorkflowStepIdx < len(inst.Steps) && a.model.tickCount%2 == 0 {
						step := inst.Steps[t.WorkflowStepIdx]
						if step.StepID == t.WorkflowLogStepID {
							cmds = append(cmds, a.fetchWorkflowStepLogs(inst.CellID, step.StepID, step.StartedAt, step.FinishedAt, false))
						}
					}
					return tea.Batch(cmds...)
				}
				return nil
			case TaskViewTranscript:
				// Live-tail the open transcript file (throttled like the logs view).
				if t.TranscriptPath != "" && a.model.tickCount%2 == 0 {
					return a.loadTranscriptCmd(t.TranscriptPath)
				}
				return nil
			case TaskViewDetail:
				if t.Detail != nil {
					return a.refreshTaskDetail(t.Detail.TaskID, t.Detail.InternalTaskID)
				}
				return nil
			case TaskViewLogs:
				// The history query is heavier — throttle it to every other tick (~4s).
				if a.model.tickCount%2 != 0 {
					return nil
				}
				if t.LogInternalTaskID != "" {
					return a.refreshTaskHistory(t.LogInternalTaskID, t.LogDrillKey)
				}
				if t.LogTaskID != "" {
					return a.tailTaskLogs(t.LogTaskID, t.LogNewestID)
				}
				return nil
			}
		}
		return a.fetchTasks()
	case "Agents":
		// Live-tail the open task-log drill-down (throttled like the Tasks logs
		// view); the agent list itself only re-queries while it is on screen.
		if ag := a.model.agentsTab; ag != nil && ag.View == AgentViewTaskLogs {
			if ag.LogsTaskID != "" && a.model.tickCount%2 == 0 {
				return a.fetchAgentTaskLogs(ag.LogsTaskID)
			}
			return nil
		}
		return a.fetchAgents()
	case "Running":
		return tea.Batch(a.fetchRunning(), a.fetchResources())
	case "Usage":
		return a.fetchUsage()
	case "Logs":
		return a.fetchLogs()
	case "Workflows":
		return a.fetchWorkflowsConfig()
	}
	return nil
}

func (a *App) fetchOverview() tea.Cmd {
	dbConn := a.dbConn
	// Read on the event loop: the command runs on a goroutine and must not touch
	// the model. It travels back in the message so a result for a window the
	// operator has already changed can be dropped by Update.
	window := a.model.metricsWindow
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		data := OverviewTab{Status: "Unknown", Concurrency: config.LoadDefaults().Settings.Concurrency}

		// Enrich agent breakdown from config + running stats
		if a.cfg != nil {
			// The concurrency the daemon actually runs with. It used to be a
			// hardcoded 4, which only looked right because 4 is also the config
			// default — so a hive configured with anything else saw a number
			// that matched nothing, including its own agent worker pools.
			if a.cfg.Settings.Concurrency > 0 {
				data.Concurrency = a.cfg.Settings.Concurrency
			}
			for _, ac := range a.cfg.Agents {
				mw := ac.MaxWorkers
				if mw < 1 {
					mw = 1
				}
				data.AgentBreakdown = append(data.AgentBreakdown, AgentCount{ID: ac.ID, MaxWorkers: mw})
			}
		}

		// Resolved here, against the same clock reading as the query. A zero
		// start is "all time", which the store understands.
		since := window.Start(time.Now())

		if dbConn != nil {
			// Independent of the stats rollup: a waiting approval must still be
			// reported when the aggregate query fails.
			data.PendingApprovals, _ = dbConn.CountPendingApprovals(ctx)

			if stats, err := dbConn.GetDashboardStats(ctx, since); err == nil && stats != nil {
				data.Status = stats.DispatcherStatus
				data.ActiveAgents = stats.ActiveAgents
				data.ActiveRuns = stats.ActiveRuns
				data.QueuedTasks = stats.QueuedTasks

				// Task outcomes, kept for the failure signal and as the sample
				// size the duration distributions are drawn from.
				data.TasksDone = stats.TasksCompleted
				data.TasksFailed = stats.TasksFailed

				data.TodayCostUSD = stats.TodayCostUSD
				data.TodayTokens = stats.TodayTokens
				data.TodayInputTokens = stats.TodayInputTokens
				data.TodayOutputTokens = stats.TodayOutputTokens
			}

			// The windowed figures are distributions, not counts. A failed
			// query leaves Durations nil: unknown, which the render says rather
			// than printing zeros as "nothing finished".
			if d, err := dbConn.GetActivityDurations(ctx, since); err == nil {
				data.Durations = &d
			}

			// Fill agent running counts from agent stats
			if agentRows, err := dbConn.GetAgentStats(ctx); err == nil {
				runMap := map[string]int{}
				for _, ag := range agentRows {
					runMap[ag.ID] = ag.RunningCount
				}
				for i := range data.AgentBreakdown {
					data.AgentBreakdown[i].Running = runMap[data.AgentBreakdown[i].ID]
				}
			}
		}
		return overviewDataMsg{data: data, window: window, since: since}
	}
}

// fetchTasks re-queries the Tasks list for the periodic refresh. It asks for
// the whole loaded window (the first page plus every older page appended since)
// so a refresh never collapses the list back to the newest page.
func (a *App) fetchTasks() tea.Cmd {
	limit := taskPageSize
	if t := a.model.tasksTab; t != nil && t.ListWindow > limit {
		limit = t.ListWindow
	}
	dbConn := a.dbConn
	workflows := a.configuredWorkflows()
	filter := a.taskListFilter(a.model.tasksTab)
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		msg := tasksDataMsg{items: make([]TaskItem, 0), filter: filter.key(), limit: limit}
		if dbConn != nil {
			if tasks, err := dbConn.InternalTasks().ListTasksPage(ctx, filter.TaskListFilter, db.TaskCursor{}, limit); err == nil {
				msg.items = buildTaskItems(ctx, dbConn, workflows, tasks)
				msg.oldestAt, msg.oldestID, msg.hasMore = taskPageCursor(tasks, limit)
			}
		}
		return msg
	}
}

// loadOlderTasksCmd starts a fetch of the next older page of the Tasks list when
// the cursor is pushed past the last row and an older page may exist. Returns nil
// when there is nothing to load (not the list/board view, no cursor, already
// loading, or no more pages).
func (a *App) loadOlderTasksCmd(t *TasksTab) tea.Cmd {
	if (t.View != TaskViewList && t.View != TaskViewBoard) ||
		t.ListOldestID == "" || !t.ListHasMore || t.ListLoadingMore {
		return nil
	}
	t.ListLoadingMore = true
	return a.fetchOlderTasks(t.ListOldestAt, t.ListOldestID)
}

// fetchOlderTasks loads the page of tasks immediately older than the
// (createdAt, id) cursor, for the load-more pagination of the Tasks list.
func (a *App) fetchOlderTasks(createdAt time.Time, id string) tea.Cmd {
	dbConn := a.dbConn
	workflows := a.configuredWorkflows()
	filter := a.taskListFilter(a.model.tasksTab)
	cursor := db.TaskCursor{CreatedAt: createdAt, ID: id}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		msg := olderTasksMsg{filter: filter.key()}
		if dbConn != nil {
			if tasks, err := dbConn.InternalTasks().ListTasksPage(ctx, filter.TaskListFilter, cursor, taskPageSize); err == nil {
				msg.items = buildTaskItems(ctx, dbConn, workflows, tasks)
				msg.oldestAt, msg.oldestID, msg.hasMore = taskPageCursor(tasks, taskPageSize)
			}
		}
		return msg
	}
}

// taskListFilter is the Tasks-list query filter plus a stable key identifying
// it, so a page that comes back after the filter changed can be recognised
// and dropped.
type taskListFilter struct {
	db.TaskListFilter
}

// key returns a string that changes whenever the filter would change the
// result set.
func (f taskListFilter) key() string {
	return fmt.Sprintf("%q|%t|%t|%q|%q", f.Text, f.ApprovalsOnly, f.TicketsOnly, f.NonTicketSources, f.Status)
}

// taskListFilter builds the query filter for the tab's current text filter and
// toggles. The filters run in SQL so they see every task in the table, not only
// the pages the list has loaded; filteredTasks applies the same predicates to
// the loaded rows, which is a no-op on query results but keeps the in-memory
// view (board, tests) consistent.
func (a *App) taskListFilter(t *TasksTab) taskListFilter {
	var f taskListFilter
	if t == nil {
		return f
	}
	f.Text = t.FilterText
	f.ApprovalsOnly = t.ApprovalsOnly
	f.TicketsOnly = t.TicketsOnly
	f.Status = t.StatusFilter
	if t.TicketsOnly && a.cfg != nil {
		// Mirror isTicketSource: a source the config does not know counts as a
		// ticket, so the exclusion list is the sources it knows are not.
		for _, src := range a.cfg.Sources {
			if !config.IsTicketSourceType(src.Type) {
				f.NonTicketSources = append(f.NonTicketSources, src.ID)
			}
		}
	}
	return f
}

// taskListFilterKey is the key of the tab's current filter.
func (a *App) taskListFilterKey(t *TasksTab) string {
	return a.taskListFilter(t).key()
}

// resetTaskList forgets the loaded pages after a filter change and re-queries
// the first page with the new filter.
func (a *App) resetTaskList(t *TasksTab) tea.Cmd {
	t.resetListPages()
	return a.fetchTasks()
}

// configuredWorkflows returns the workflows from config (nil without one), used
// to resolve step progress for the Tasks list rows.
func (a *App) configuredWorkflows() []config.WorkflowConfig {
	if a.cfg == nil {
		return nil
	}
	return a.cfg.Workflows
}

// taskPageCursor returns the older-page cursor for a page of tasks (its last,
// oldest row) and whether an older page may exist: a full page implies more.
func taskPageCursor(tasks []model.InternalTask, limit int) (time.Time, string, bool) {
	if len(tasks) == 0 {
		return time.Time{}, "", false
	}
	last := tasks[len(tasks)-1]
	return last.CreatedAt, last.ID, len(tasks) == limit
}

// buildTaskItems converts a page of InternalTasks into Tasks-tab rows.
func buildTaskItems(ctx context.Context, dbConn *db.Client, workflows []config.WorkflowConfig, tasks []model.InternalTask) []TaskItem {
	items := make([]TaskItem, 0, len(tasks))
	// Phase 9: the Tasks tab is keyed on the canonical InternalTask, not
	// per-execution rows. Each row carries the internal id (for lineage /
	// bindings / instances) plus a drill key (the primary binding's source
	// item id, or the task id when binding-less) that the legacy
	// detail/logs/monitor machinery resolves.
	for _, tk := range tasks {
		bindings, _ := dbConn.ListBindingsByTask(ctx, tk.ID)
		prs, _ := dbConn.ListTaskPullRequests(ctx, tk.ID)
		items = append(items, taskItemFromInternal(tk, bindings, prs))
	}

	// One query for the whole page, not one per row: this runs on a
	// timer against the file the daemon is writing to.
	ids := make([]string, 0, len(tasks))
	for _, tk := range tasks {
		ids = append(ids, tk.ID)
	}
	if rows, err := dbConn.ListStepProgressForTasks(ctx, ids); err == nil {
		progress := resolveTaskProgress(rows, workflows)
		for i := range items {
			p := progress[items[i].InternalTaskID]
			items[i].StepID = p.StepID
			items[i].StepPosition = p.Position
			items[i].StepTotal = p.Total
			items[i].LiveInstances = p.Instances
		}
	}
	return items
}

// taskItemFromInternal converts an InternalTask (plus its source bindings) into a
// dashboard Tasks-tab row. Execution-scoped fields (Agent/Model/tokens/duration)
// are left zero here and hydrated on drill-down; StartedAt/CompletedAt mirror the
// task timestamps so the list's "when" column and time sort stay meaningful.
func taskItemFromInternal(t model.InternalTask, bindings []model.SourceBinding, prs []db.TaskPullRequest) TaskItem {
	created := t.CreatedAt
	item := TaskItem{
		TaskID:               drillKeyFor(t, bindings), // legacy machinery key (== DrillKey)
		Title:                t.Title,
		Status:               string(t.State),
		SourceStatus:         t.Metadata.State,
		BlockedReason:        t.BlockedReason,
		StartedAt:            &created,
		InternalTaskID:       t.ID,
		DrillKey:             drillKeyFor(t, bindings),
		ParentTaskID:         t.ParentTaskID,
		OutstandingWorkflows: t.OutstandingWorkflows,
		Bindings:             mapBindings(bindings),
		PullRequests:         mapPullRequests(prs),
	}
	if t.State == model.TaskStateDone || t.State == model.TaskStateFailed {
		updated := t.UpdatedAt
		item.CompletedAt = &updated
	}
	if len(bindings) > 0 {
		item.Number = bindings[0].SourceItemNumber
		item.URL = bindings[0].SourceItemURL
	}
	return item
}

// drillKeyFor returns the key the legacy task_executions/task_logs/workflow_instances
// (by cell_id) machinery uses for a task: the primary binding's source item id when
// bound, otherwise the task's own id (which the engine uses as the cell id for
// binding-less spawned tasks).
func drillKeyFor(t model.InternalTask, bindings []model.SourceBinding) string {
	if len(bindings) > 0 {
		return bindings[0].SourceItemID
	}
	return t.ID
}

// mapBindings converts model.SourceBinding rows into dashboard view-models.
func mapBindings(bindings []model.SourceBinding) []SourceBindingItem {
	if len(bindings) == 0 {
		return nil
	}
	out := make([]SourceBindingItem, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, SourceBindingItem{
			SourceID:   b.SourceID,
			ItemNumber: b.SourceItemNumber,
			ItemURL:    b.SourceItemURL,
			ItemID:     b.SourceItemID,
		})
	}
	return out
}

// mapPullRequests converts persisted PR rows (oldest first) to their view items.
func mapPullRequests(prs []db.TaskPullRequest) []PullRequestItem {
	if len(prs) == 0 {
		return nil
	}
	out := make([]PullRequestItem, 0, len(prs))
	for _, p := range prs {
		out = append(out, PullRequestItem{Number: p.PRNumber, URL: p.PRURL, State: p.PRState})
	}
	return out
}

// taskItemFromHistory converts a DB history row into a dashboard TaskItem.
func taskItemFromHistory(r db.TaskHistoryItem) TaskItem {
	return TaskItem{
		TaskID:       r.TaskID,
		Number:       r.Number,
		URL:          r.URL,
		Title:        r.Title,
		Agent:        r.AgentID,
		Model:        r.Model,
		Runner:       r.Runner,
		Status:       r.Status,
		Attempt:      r.Attempt,
		Duration:     time.Duration(r.DurationMs) * time.Millisecond,
		StartedAt:    r.StartedAt,
		CompletedAt:  r.CompletedAt,
		Error:        r.Error,
		InputTokens:  r.InputTokens,
		OutputTokens: r.OutputTokens,
		TotalTokens:  r.TotalTokens,
		NumTurns:     r.NumTurns,
		NumToolCalls: r.NumToolCalls,
		CostUSD:      r.CostUSD,
	}
}

// fetchAgentActivity loads the recent tasks handled by an agent.
func (a *App) fetchAgentActivity(agentID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		items := make([]TaskItem, 0)
		if dbConn != nil {
			if rows, err := dbConn.GetTasksByAgent(ctx, agentID, 200); err == nil {
				for _, r := range rows {
					items = append(items, taskItemFromHistory(r))
				}
			}
		}
		return agentActivityMsg{agentID: agentID, items: items}
	}
}

// fetchAgentTaskLogs loads the per-task logs for a task selected in the agent
// activity list (reuses the same source as the Tasks tab logs view).
func (a *App) fetchAgentTaskLogs(taskID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		var detail *TaskItem
		logs := make([]LogEntry, 0)
		if dbConn != nil {
			if r, err := dbConn.GetTaskDetail(ctx, taskID); err == nil && r != nil {
				detail = &TaskItem{
					TaskID:       r.TaskID,
					Number:       r.Number,
					URL:          r.URL,
					Title:        r.Title,
					Agent:        r.AgentID,
					Model:        r.Model,
					Runner:       r.Runner,
					Status:       r.Status,
					Attempt:      r.Attempt,
					Duration:     time.Duration(r.DurationMs) * time.Millisecond,
					StartedAt:    r.StartedAt,
					CompletedAt:  r.CompletedAt,
					Error:        r.Error,
					InputTokens:  r.InputTokens,
					OutputTokens: r.OutputTokens,
					TotalTokens:  r.TotalTokens,
					NumTurns:     r.NumTurns,
					NumToolCalls: r.NumToolCalls,
					CostUSD:      r.CostUSD,
				}
			}
			if rows, err := dbConn.GetTaskLogs(ctx, taskID, taskLogTailLimit); err == nil {
				for _, l := range rows {
					logs = append(logs, LogEntry{
						Timestamp: l.Timestamp,
						Level:     l.Level,
						Message:   l.Message,
					})
				}
			}
		}
		return agentTaskLogsMsg{taskID: taskID, logs: logs, detail: detail}
	}
}

// fetchTaskDetail loads the detail panel for a task. drillKey is the legacy
// cell id used by the execution/logs/workflow-instance machinery; internalTaskID
// is the canonical InternalTask id used to augment the panel with source
// bindings, lineage (ancestors + children), and the full list of workflow
// instances. internalTaskID may be empty for legacy/agent-drilled rows.
func (a *App) fetchTaskDetail(drillKey, internalTaskID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		detail, instance := a.loadTaskDetail(ctx, dbConn, drillKey, internalTaskID)
		return taskDetailMsg{taskID: drillKey, detail: detail, instance: instance}
	}
}

// loadTaskDetail builds the detail panel (the execution row, augmented with
// InternalTask bindings/lineage/instances) plus its workflow instance. Shared by
// the initial open (fetchTaskDetail) and the live refresh (refreshTaskDetail).
func (a *App) loadTaskDetail(ctx context.Context, dbConn *db.Client, drillKey, internalTaskID string) (*TaskItem, *WorkflowInstanceItem) {
	var detail *TaskItem
	if dbConn != nil {
		if r, err := dbConn.GetTaskDetail(ctx, drillKey); err == nil && r != nil {
			detail = &TaskItem{
				TaskID:       r.TaskID,
				Number:       r.Number,
				URL:          r.URL,
				Title:        r.Title,
				Agent:        r.AgentID,
				Model:        r.Model,
				Runner:       r.Runner,
				Status:       r.Status,
				Attempt:      r.Attempt,
				Duration:     time.Duration(r.DurationMs) * time.Millisecond,
				StartedAt:    r.StartedAt,
				CompletedAt:  r.CompletedAt,
				Error:        r.Error,
				InputTokens:  r.InputTokens,
				OutputTokens: r.OutputTokens,
				TotalTokens:  r.TotalTokens,
				NumTurns:     r.NumTurns,
				NumToolCalls: r.NumToolCalls,
				CostUSD:      r.CostUSD,
			}
		}
		if internalTaskID != "" {
			detail = a.augmentTaskDetail(ctx, dbConn, detail, drillKey, internalTaskID)
		}
	}
	return detail, a.fetchWorkflowInstance(ctx, dbConn, drillKey)
}

// refreshTaskDetail re-loads the open detail panel by id (not by list index), so
// status/tokens/instances stay live without re-sorting the list under the cursor.
func (a *App) refreshTaskDetail(drillKey, internalTaskID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		detail, instance := a.loadTaskDetail(ctx, dbConn, drillKey, internalTaskID)
		return taskDetailRefreshMsg{detail: detail, instance: instance}
	}
}

// augmentTaskDetail enriches a task detail with InternalTask data: parent/
// outstanding counters, source bindings, the lineage breadcrumb (ancestors,
// root-first), spawned children, and every workflow instance bound to the task.
// When the task has no execution row yet (e.g. a registered task that never ran)
// it synthesizes a minimal detail from the InternalTask so the panel still
// renders. Returns the (possibly newly-created) detail, or the input unchanged
// when the InternalTask is gone.
func (a *App) augmentTaskDetail(ctx context.Context, dbConn *db.Client, detail *TaskItem, drillKey, internalTaskID string) *TaskItem {
	tk, err := dbConn.InternalTasks().GetTask(ctx, internalTaskID)
	if err != nil || tk == nil {
		return detail
	}
	if detail == nil {
		created := tk.CreatedAt
		detail = &TaskItem{
			TaskID:    drillKey,
			Title:     tk.Title,
			Status:    string(tk.State),
			StartedAt: &created,
		}
	}
	detail.InternalTaskID = tk.ID
	detail.DrillKey = drillKey
	detail.ParentTaskID = tk.ParentTaskID
	detail.OutstandingWorkflows = tk.OutstandingWorkflows
	// Show the InternalTask lifecycle state so the detail Status matches the list
	// (Phase 9's primary unit). Per-execution/instance outcomes remain visible in
	// the Workflow Instances section below.
	detail.Status = string(tk.State)
	// The source item's own status, which the list column now shows in place of
	// the lifecycle state — carried here too so the detail panel can show both
	// side by side rather than hiding the displaced one.
	detail.SourceStatus = tk.Metadata.State

	if b, _ := dbConn.ListBindingsByTask(ctx, internalTaskID); len(b) > 0 {
		detail.Bindings = mapBindings(b)
	}
	if anc, _ := dbConn.InternalTasks().GetTaskAncestors(ctx, internalTaskID); len(anc) > 0 {
		detail.Lineage = mapLineage(ctx, dbConn, anc)
		if len(anc) >= 2 { // the node just before self (self is last) is the parent
			detail.ParentTitle = anc[len(anc)-2].Title
		}
	}
	if kids, _ := dbConn.InternalTasks().ListChildTasks(ctx, internalTaskID); len(kids) > 0 {
		detail.Children = mapLineage(ctx, dbConn, kids)
	}
	if insts, _ := dbConn.ListWorkflowInstancesByTask(ctx, internalTaskID); len(insts) > 0 {
		detail.Instances = mapInstances(ctx, dbConn, insts)
	}
	detail.Events, _ = dbConn.ListExecutionEvents(ctx, db.ExecutionEventFilter{TaskID: internalTaskID, Limit: 200})
	// PRs are persisted by the daemon (refreshed on detail open); read them back so
	// the (p) shortcut and the detail panel stay in sync. Re-runs of this function
	// from the live tick pick up freshly-discovered PRs automatically.
	if prs, _ := dbConn.ListTaskPullRequests(ctx, internalTaskID); len(prs) > 0 {
		detail.PullRequests = mapPullRequests(prs)
	}
	return detail
}

// mapLineage converts InternalTask rows into lineage nodes, enriching each with
// whether it has a source binding and how many workflow instances it has (bounded
// fan-out per node, run in the background fetch command).
func mapLineage(ctx context.Context, dbConn *db.Client, tasks []model.InternalTask) []TaskLineageItem {
	out := make([]TaskLineageItem, 0, len(tasks))
	for _, t := range tasks {
		node := TaskLineageItem{TaskID: t.ID, Title: t.Title, State: string(t.State)}
		if b, _ := dbConn.ListBindingsByTask(ctx, t.ID); len(b) > 0 {
			node.HasBinding = true
		}
		if insts, _ := dbConn.ListWorkflowInstancesByTask(ctx, t.ID); len(insts) > 0 {
			node.InstanceCount = len(insts)
		}
		out = append(out, node)
	}
	return out
}

// mapInstances converts db workflow-instance rows into dashboard view-models,
// enriching each with its span and token totals (aggregated from its step runs)
// so the Workflow Instances list can show per-workflow start/end and spend, and
// the task header can roll them up across every instance.
func mapInstances(ctx context.Context, dbConn *db.Client, insts []db.WorkflowInstance) []WorkflowInstanceItem {
	out := make([]WorkflowInstanceItem, 0, len(insts))
	for _, in := range insts {
		item := WorkflowInstanceItem{
			ID:               in.ID,
			Workflow:         in.WorkflowID,
			State:            in.State,
			BlockedReason:    in.BlockedReason,
			CellID:           in.CellID,
			ParentInstanceID: in.ParentInstanceID,
			ResumedFrom:      in.ResumedFrom,
			CreatedAt:        in.CreatedAt,
		}
		if steps, err := dbConn.ListStepRuns(ctx, in.ID); err == nil {
			usage := loadStepUsageFallback(ctx, dbConn, in.ID, steps)
			for _, s := range steps {
				si := WorkflowStepItem{StartedAt: s.StartedAt, FinishedAt: s.FinishedAt}
				si.InputTokens, si.OutputTokens, si.TotalTokens, si.NumTurns, si.NumToolCalls, si.CostUSD =
					stepUsageFromMap(s, usage)
				item.Steps = append(item.Steps, si)
			}
			aggregateInstance(&item)
			item.Steps = nil // the list view shows only the rollup, not the rows
		}
		out = append(out, item)
	}
	return out
}

// fetchWorkflowInstance loads the workflow instance (and its steps) bound to a
// task, returning nil when the task ran through the legacy single-shot path.
func (a *App) fetchWorkflowInstance(ctx context.Context, dbConn *db.Client, taskID string) *WorkflowInstanceItem {
	if dbConn == nil {
		return nil
	}
	inst, err := dbConn.GetLatestInstanceByCell(ctx, taskID)
	if err != nil || inst == nil {
		return nil
	}
	return buildWorkflowInstanceItem(ctx, dbConn, inst)
}

// wfStepDuration renders a short duration for a step run: final span for a
// finished step, live elapsed for a running one, "—" when not yet started.
func wfStepDuration(s db.StepRun, now time.Time) string {
	if s.StartedAt == nil {
		return "—"
	}
	end := now
	if s.FinishedAt != nil {
		end = *s.FinishedAt
	}
	d := end.Sub(*s.StartedAt).Round(time.Second)
	if d < 0 {
		return "—"
	}
	return d.String()
}

func (a *App) fetchTaskLogs(taskID string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		var detail *TaskItem
		logs := make([]LogEntry, 0)
		var oldestID, newestID int64
		var hasMore bool
		if dbConn != nil {
			detail = taskDetailItem(ctx, dbConn, taskID)
			if rows, err := dbConn.GetTaskLogs(ctx, taskID, taskLogTailLimit); err == nil {
				logs = mapLogLines(rows)
				if len(rows) > 0 {
					oldestID = rows[0].ID           // chronological: first row is the oldest loaded
					newestID = rows[len(rows)-1].ID // …and the last is the newest (live-tail cursor)
				}
				hasMore = len(rows) == taskLogTailLimit // a full page implies older rows exist
			}
		}
		return taskLogsMsg{taskID: taskID, logs: logs, detail: detail, oldestID: oldestID, newestID: newestID, hasMore: hasMore}
	}
}

// tailTaskLogs fetches flat-log lines newer than afterID for the live logs view,
// so a running task's logs stream in without resetting the scroll position.
func (a *App) tailTaskLogs(taskID string, afterID int64) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		msg := tailTaskLogsMsg{taskID: taskID, newestID: afterID}
		if dbConn != nil {
			if rows, err := dbConn.GetTaskLogsAfter(ctx, taskID, afterID, taskLogTailLimit); err == nil && len(rows) > 0 {
				msg.logs = mapLogLines(rows)
				msg.newestID = rows[len(rows)-1].ID
			}
		}
		return msg
	}
}

// loadOlderLogsCmd starts a lazy fetch of the next older page of flat task logs
// when the logs view is scrolled to the top and an older page may exist. Returns
// nil when there is nothing to load (history view, no cursor, already loading, or
// no more pages).
func (a *App) loadOlderLogsCmd(t *TasksTab) tea.Cmd {
	if t.View != TaskViewLogs || len(t.InstanceHistory) > 0 ||
		t.LogTaskID == "" || !t.LogHasMore || t.LogLoadingMore {
		return nil
	}
	t.LogLoadingMore = true
	return a.fetchOlderTaskLogs(t.LogTaskID, t.LogOldestID)
}

// fetchOlderTaskLogs lazily loads the page of flat task logs immediately older
// than beforeID, for the scroll-to-top tail-pagination of the logs view.
func (a *App) fetchOlderTaskLogs(taskID string, beforeID int64) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		msg := olderTaskLogsMsg{taskID: taskID}
		if dbConn != nil {
			if rows, err := dbConn.GetTaskLogsBefore(ctx, taskID, beforeID, taskLogTailLimit); err == nil {
				msg.logs = mapLogLines(rows)
				if len(rows) > 0 {
					msg.oldestID = rows[0].ID
				}
				msg.hasMore = len(rows) == taskLogTailLimit
			}
		}
		return msg
	}
}

// fetchTaskHistory loads the full per-instance history for the repurposed logs
// view: every workflow instance bound to the InternalTask (e.g. investigator →
// implementation), each with its steps and the logs scoped to its time window.
// internalTaskID keys the history; drillKey hydrates the detail header. Falls back
// to the flat log stream when there is no InternalTask id (legacy/pre-Phase-9 rows
// or the Agents-tab drill-down).
func (a *App) fetchTaskHistory(internalTaskID, drillKey string) tea.Cmd {
	if internalTaskID == "" {
		return a.fetchTaskLogs(drillKey)
	}
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		detail, segments := a.buildTaskHistory(ctx, dbConn, internalTaskID, drillKey)
		return taskHistoryMsg{taskID: internalTaskID, drillKey: drillKey, segments: segments, detail: detail}
	}
}

// buildTaskHistory assembles the per-instance history (each workflow instance with
// its steps, CI polls, and time-scoped logs) plus the detail header. Shared by the
// initial open (fetchTaskHistory) and the live refresh (refreshTaskHistory).
func (a *App) buildTaskHistory(ctx context.Context, dbConn *db.Client, internalTaskID, drillKey string) (*TaskItem, []TaskHistorySegmentItem) {
	var detail *TaskItem
	segments := make([]TaskHistorySegmentItem, 0)
	if dbConn != nil {
		detail = taskDetailItem(ctx, dbConn, drillKey)
		if segs, err := dbConn.GetTaskWorkflowHistory(ctx, internalTaskID); err == nil {
			now := time.Now()
			for _, seg := range segs {
				item := mapInstances(ctx, dbConn, []db.WorkflowInstance{seg.Instance})[0]
				item.Steps = mapStepRuns(seg.Steps, now)
				if polls, err := dbConn.ListCIPollChecks(ctx, seg.Instance.ID); err == nil {
					item.CIPolls = mapCIPolls(polls)
				}
				applyApprovalPrompt(ctx, dbConn, &item)
				segments = append(segments, TaskHistorySegmentItem{
					Instance: item,
					Logs:     mapLogLines(seg.Logs),
				})
			}
		}
	}
	return detail, segments
}

// refreshTaskHistory re-builds the open per-instance history view by id, so a
// running task's steps and logs stay live. The handler preserves scroll.
func (a *App) refreshTaskHistory(internalTaskID, drillKey string) tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()
		detail, segments := a.buildTaskHistory(ctx, dbConn, internalTaskID, drillKey)
		return taskHistoryRefreshMsg{segments: segments, detail: detail}
	}
}

// taskDetailItem builds the detail-header TaskItem from the latest execution for a
// (drill) cell id, or nil when none exists. Shared by the logs and history fetches.
func taskDetailItem(ctx context.Context, dbConn *db.Client, taskID string) *TaskItem {
	r, err := dbConn.GetTaskDetail(ctx, taskID)
	if err != nil || r == nil {
		return nil
	}
	return &TaskItem{
		TaskID:       r.TaskID,
		Number:       r.Number,
		URL:          r.URL,
		Title:        r.Title,
		Agent:        r.AgentID,
		Model:        r.Model,
		Runner:       r.Runner,
		Status:       r.Status,
		Attempt:      r.Attempt,
		Duration:     time.Duration(r.DurationMs) * time.Millisecond,
		StartedAt:    r.StartedAt,
		CompletedAt:  r.CompletedAt,
		Error:        r.Error,
		InputTokens:  r.InputTokens,
		OutputTokens: r.OutputTokens,
		TotalTokens:  r.TotalTokens,
		NumTurns:     r.NumTurns,
		NumToolCalls: r.NumToolCalls,
		CostUSD:      r.CostUSD,
	}
}

// mapLogLines converts db log rows into dashboard log entries.
func mapLogLines(rows []db.TaskLogLine) []LogEntry {
	out := make([]LogEntry, 0, len(rows))
	for _, l := range rows {
		out = append(out, LogEntry{Timestamp: l.Timestamp, Level: l.Level, Message: l.Message})
	}
	return out
}

// mapStepRuns converts db step-run rows into dashboard step items.
func mapStepRuns(steps []db.StepRun, now time.Time) []WorkflowStepItem {
	out := make([]WorkflowStepItem, 0, len(steps))
	for _, s := range steps {
		out = append(out, WorkflowStepItem{
			StepID:              s.StepID,
			Agent:               s.AgentID,
			State:               s.State,
			BlockedReason:       s.BlockedReason,
			SkippedReason:       s.SkippedReason,
			Duration:            wfStepDuration(s, now),
			Cached:              s.SkippedCached,
			Output:              s.Output,
			Summary:             s.Summary,
			InputTokens:         s.InputTokens,
			OutputTokens:        s.OutputTokens,
			TotalTokens:         s.TotalTokens,
			CacheCreationTokens: s.CacheCreationTokens,
			CacheReadTokens:     s.CacheReadTokens,
			CostUSD:             s.CostUSD,
			NumTurns:            s.NumTurns,
			NumToolCalls:        s.NumToolCalls,
			StartedAt:           s.StartedAt,
			FinishedAt:          s.FinishedAt,
		})
	}
	return out
}

// fetchRunning loads the agent processes that are running right now.
//
// A process counts as alive when its heartbeat is at most 60s old: the runner
// updates the heartbeat while it works, so a stale heartbeat means the process
// stopped without flipping the execution row (a crash or a killed daemon). A
// running row with no PID at all is likewise not proof of anything, so it is
// shown as a zombie rather than as live work.
func (a *App) fetchRunning() tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), runningQueryTimeout)
		defer cancel()

		agents := make([]RunningAgent, 0)
		waiting := make([]WaitingInstance, 0)
		if dbConn != nil {
			rows, err := dbConn.GetRunningExecutions(ctx)
			if err != nil {
				return runningDataMsg{agents: agents, err: err}
			}
			now := time.Now()
			for _, r := range rows {
				ra := RunningAgent{
					ExecID:      r.ExecID,
					TaskID:      r.TaskID,
					Number:      r.TaskNumber,
					Title:       r.TaskTitle,
					TaskURL:     r.TaskURL,
					AgentID:     r.AgentID,
					Model:       r.Model,
					Runner:      r.Runner,
					Attempt:     r.Attempt,
					PID:         r.PID,
					HeartbeatAt: r.HeartbeatAt,
					StartedAt:   r.StartedAt,
				}
				ra.Alive = db.ExecutionIsAlive(r.PID, r.HeartbeatAt, r.StartedAt, now)
				agents = append(agents, ra)
			}

			// The workflows the hive is holding but cannot advance: parked on an
			// approval, a CI run, a blocker issue, or the debris of a run that
			// died. They are fetched separately from the running executions
			// because an instance is a workflow, not a process: it stays
			// non-terminal long after the agent that was running it is gone.
			insts, err := dbConn.ListNonTerminalInstances(ctx, 200)
			if err != nil {
				return runningDataMsg{agents: agents, waiting: waiting, err: err}
			}
			for _, inst := range insts {
				w := WaitingInstance{
					WorkflowID: inst.WorkflowID,
					TaskID:     inst.TaskID,
					CellID:     inst.CellID,
					TaskURL:    inst.TaskURL,
					Title:      inst.Title,
					State:      inst.State,
					WaitReason: inst.BlockedReason,
					AgentID:    inst.AgentID,
					StepID:     inst.StepID,
				}
				if !inst.UpdatedAt.IsZero() {
					w.Age = now.Sub(inst.UpdatedAt)
				}
				waiting = append(waiting, w)
			}
		}
		return runningDataMsg{agents: agents, waiting: waiting}
	}
}

// fetchResources samples the process table and asks the daemon for its pid.
//
// Both happen in one command so the Overview's tree total and the Running
// tab's per-agent figures come from the same snapshot; sampling twice would
// make them disagree by a tick. The sampler is long-lived, so the CPU figure is
// a delta against the previous refresh — an instantaneous reading — rather than
// the lifetime average ps reports on its own.
func (a *App) fetchResources() tea.Cmd {
	sampler := a.resourceSampler
	socketPath := a.socketPath
	return func() tea.Msg {
		if sampler == nil {
			return resourceDataMsg{err: errors.New("no process sampler")}
		}
		usage, err := sampler.Read()
		if err != nil {
			return resourceDataMsg{err: err}
		}
		// A missing daemon is not a failed measurement: every agent is still
		// measurable from the pid the database records, so the snapshot is kept
		// and only the tree total goes unavailable.
		pid, _ := daemonProcessID(socketPath)
		return resourceDataMsg{usage: usage, daemonPID: pid}
	}
}

// daemonProcessID asks the daemon for its own pid over the IPC socket.
//
// The pid is what makes the daemon's tree measurable from the outside: the
// apiary process, every agent CLI it spawned, and the MCP servers and node
// children under each. Nothing else on the machine identifies it — there is no
// pid file.
func daemonProcessID(socketPath string) (int, error) {
	if socketPath == "" {
		return 0, errors.New("no daemon socket")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
		},
	}
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	resp, err := client.Get("http://apiary/status")
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("status returned HTTP %d", resp.StatusCode)
	}
	var st daemon.StatusResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&st); err != nil {
		return 0, err
	}
	if st.PID <= 0 {
		return 0, errors.New("the daemon reported no pid")
	}
	return st.PID, nil
}

// resourceTree returns the usage of pid and everything under it, or a zero
// figure when there is no snapshot yet.
func (a *App) resourceTree(pid int) procstat.TreeStats {
	if a.resourceUsage == nil || pid <= 0 {
		return procstat.TreeStats{}
	}
	return a.resourceUsage.Tree(pid)
}

// resourcesAvailable reports whether a non-baseline snapshot has landed, which
// is what makes a CPU percentage meaningful.
func (a *App) resourcesAvailable() bool {
	return a.resourceUsage != nil && !a.resourceUsage.Baseline
}

// runningResourceCells renders one agent's CPU and memory for its Running row.
//
// The figure is the agent's whole tree, not just its own process: an agent CLI
// is a thin front end over the MCP servers and node children it spawns, and
// those hold most of the memory. A pid with no measurement shows an em dash
// rather than 0 — the process may simply have exited between the database
// query and the sample.
func (a *App) runningResourceCells(pid int) (cpu, mem string) {
	if pid <= 0 || a.resourceUsage == nil {
		return "—", "—"
	}
	t := a.resourceTree(pid)
	if t.Processes == 0 {
		return "—", "—"
	}
	mem = procstat.FormatBytes(t.RSS)
	if a.resourceUsage.Baseline {
		// Every CPU percentage is zero on the first sample because there is
		// nothing to difference against; 0% would read as "idle".
		return "—", mem
	}
	return fmt.Sprintf("%.1f%%", t.CPUPercent), mem
}

func (a *App) fetchAgents() tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		// Index DB stats by agent ID.
		dbStats := map[string]db.AgentStats{}
		if dbConn != nil {
			if rows, err := dbConn.GetAgentStats(ctx); err == nil {
				for _, ag := range rows {
					dbStats[ag.ID] = ag
				}
			}
		}

		// Build list from config so every configured agent appears, even with no runs.
		agents := make([]AgentStatus, 0)
		if a.cfg != nil {
			for _, ac := range a.cfg.Agents {
				mw := ac.MaxWorkers
				if mw < 1 {
					mw = 1
				}
				s := AgentStatus{
					ID:          ac.ID,
					Status:      "idle",
					MaxWorkers:  mw,
					RunnerType:  ac.Runner,
					Model:       ac.Model,
					SoulFile:    ac.SoulFile,
					Skills:      ac.Skills,
					Description: ac.Description,
					SourceName:  ac.SourceName,
					SourceEmail: ac.SourceEmail,
				}
				// Merge DB stats if this agent has any runs.
				if ag, ok := dbStats[ac.ID]; ok {
					s.Status = ag.Status
					s.RunningCount = ag.RunningCount
					s.CurrentTask = ag.CurrentTask
					s.QueuedCount = ag.QueuedCount
					s.CompletedCount = ag.CompletedCount
					s.AvgDurationMs = ag.AvgDurationMs
					s.SuccessRate = ag.SuccessRate
					s.LastTaskEndedAt = ag.LastTaskEndedAt
					s.PID = ag.PID
					s.HeartbeatAt = ag.HeartbeatAt
					s.HeartbeatCount = ag.HeartbeatCount
					s.TotalCostUSD = ag.TotalCostUSD
					s.TotalTokens = ag.TotalTokens
				}
				// Collect all runner IDs and models for the current runner.
				s.Runners = make([]string, 0, len(a.cfg.Runners))
				for _, rc := range a.cfg.Runners {
					s.Runners = append(s.Runners, rc.ID)
					if rc.ID == s.RunnerType || (s.RunnerType == "" && rc.ID == a.cfg.DefaultRunner) {
						s.RunnerModels = rc.Models
					}
				}
				agents = append(agents, s)
			}
		}
		return agentsDataMsg{agents: agents}
	}
}

func (a *App) fetchLogs() tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		logs := make([]LogEntry, 0)
		if dbConn != nil {
			if rows, err := dbConn.GetRecentLogs(ctx, 500); err == nil {
				for _, l := range rows {
					logs = append(logs, LogEntry{
						Timestamp: l.Timestamp,
						Level:     l.Level,
						Component: l.Component,
						Message:   l.Message,
					})
				}
			}
		}
		return logsDataMsg{logs: logs}
	}
}

func (a *App) fetchUsage() tea.Cmd {
	dbConn := a.dbConn
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
		defer cancel()

		data := UsageTab{}
		if dbConn != nil {
			if rows, err := dbConn.GetDailyUsage(ctx, 14); err == nil {
				data.Daily = rows
			}
			if rows, err := dbConn.GetAgentUsage(ctx); err == nil {
				data.Agents = rows
			}
		}
		return usageDataMsg{data: data}
	}
}

// ── view ─────────────────────────────────────────────────────────────────────

// View renders the dashboard.
func (a *App) View() string {
	if a == nil || a.model == nil {
		return "Error: Dashboard not initialized"
	}
	if a.model.width == 0 || a.model.height == 0 {
		return "Loading..."
	}

	if a.navigationLabel != "" {
		tabs := a.renderTabs()
		footer := StyleMuted.Render("Esc: cancel · q: quit")
		height := a.model.height - lipgloss.Height(tabs) - lipgloss.Height(footer) - 1
		if height < 3 {
			height = 3
		}
		return lipgloss.JoinVertical(lipgloss.Left, tabs,
			a.box("LOADING", a.loadingLine(a.navigationLabel)+"\n", height), footer)
	}

	tabs := a.renderTabs()
	tabsHeight := lipgloss.Height(tabs)

	footer := a.renderFooter()
	if banner := a.renderNotice(); banner != "" {
		footer = lipgloss.JoinVertical(lipgloss.Left, banner, footer)
	}
	footerHeight := lipgloss.Height(footer)

	contentHeight := a.model.height - tabsHeight - footerHeight - 1
	if contentHeight < 3 {
		contentHeight = 3
	}

	var content string
	switch a.model.ActiveTab() {
	case "Overview":
		content = a.renderOverviewTab(contentHeight)
	case "Tasks":
		content = a.renderTasksTab(contentHeight)
	case "Agents":
		content = a.renderAgentsTab(contentHeight)
	case "Running":
		content = a.renderRunningTab(contentHeight)
	case "Usage":
		content = a.renderUsageTab(contentHeight)
	case "Logs":
		content = a.renderLogsTab(contentHeight)
	case "Workflows":
		content = a.renderWorkflowsTab(contentHeight)
	default:
		content = a.box("UNKNOWN", "Unknown tab\n", contentHeight)
	}

	view := lipgloss.JoinVertical(lipgloss.Left, tabs, content, footer)
	if a.model.confirmAction != "" {
		view = a.renderConfirmModal(view)
	}
	if a.model.pickerActive {
		view = a.renderWorkflowPicker(view)
	}
	if a.model.statusPickerActive {
		view = a.renderStatusPicker(view)
	}
	if a.model.approvalActive {
		view = a.renderApprovalForm(view)
	}
	if a.model.questionActive {
		view = a.renderQuestionSheet(view)
	}
	if a.model.metricsHelpActive {
		view = a.renderMetricsHelp(view)
	}
	return view
}

// renderNotice draws the action-result banner above the footer, or "" once it has
// expired. It is the only feedback surface for IPC actions, so it renders errors
// in full rather than truncating to a status word.
func (a *App) renderNotice() string {
	if a.model.notice == "" || time.Now().After(a.model.noticeUntil) {
		return ""
	}
	style := StyleSuccess
	prefix := "✓ "
	if a.model.noticeIsErr {
		style = StyleError
		prefix = "✗ "
	}
	text := prefix + a.model.notice
	if w := a.model.width - 2; w > 8 && lipgloss.Width(text) > w {
		text = ansi.Truncate(text, w, "…")
	}
	return style.Render(" " + text)
}

func (a *App) renderConfirmModal(view string) string {
	label := "Restart task"
	msg := "Are you sure you want to restart this task?"
	switch a.model.confirmAction {
	case "clear":
		label = "Clear logs"
		msg = "Are you sure you want to clear all logs for this task?"
	case "stop":
		label = "Stop workflow"
		msg = "Stop this workflow instance? It will be marked interrupted."
	case "delete":
		label = "Delete task"
		msg = "Delete this task and all its workflows, steps and logs?\nThis cannot be undone."
	}

	// Wide enough for the longest message (the delete warning), so it is not
	// wrapped across lines in a dialog the user has to read carefully.
	dialogWidth := 44
	if len(label)+len(msg) > 60 {
		dialogWidth = 58
	}
	dialog := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(ColorWarning).
		Padding(1, 3).
		Width(dialogWidth).
		Render(
			lipgloss.JoinVertical(lipgloss.Center,
				StyleBoxTitle.Render(" "+label+" "),
				"",
				msg,
				"",
				lipgloss.JoinHorizontal(lipgloss.Center,
					StyleFooterKey.Render(" y ")+" "+StyleFooterLbl.Render("yes")+"  "+
						StyleFooterKey.Render(" n ")+" "+StyleFooterLbl.Render("no"),
				),
			),
		)

	dialogHeight := lipgloss.Height(dialog)
	topPad := (a.model.height - dialogHeight) / 2
	if topPad < 0 {
		topPad = 0
	}

	return strings.Repeat("\n", topPad) +
		lipgloss.NewStyle().Width(a.model.width).Align(lipgloss.Center).Render(dialog)
}

func (a *App) renderTabs() string {
	// The version rides inside the brand chip rather than beside it: a muted
	// label out here would read as another tab, and the tab bar is where an
	// operator answers "which build am I looking at" without leaving the
	// dashboard to run `apiary version`. It is shown verbatim, dev builds
	// included — "0.1.0-dev" is the truth about what is running, and hiding the
	// suffix would make a stale local build look like a release.
	title := StyleHeader.Render("APIARY") + StyleHeaderVersion.Render("v"+version.Version)
	var tabs []string
	for i, tab := range a.model.tabs {
		style := StyleTab
		if i == a.model.activeTab {
			style = StyleActiveTab
		}
		tabs = append(tabs, style.Render(tab))
	}
	row := append([]string{title}, tabs...)
	return lipgloss.JoinHorizontal(lipgloss.Center, row...) + "\n"
}

// box frames inner content in a titled, full 4-sided border that spans the
// terminal width and is exactly `height` lines tall. Each content line is
// padded/truncated (ANSI-aware) so the right border lines up.
func (a *App) box(label, content string, height int) string {
	width := a.model.width
	if width < 24 {
		width = 24
	}
	inner := width - 2 // columns between the two vertical bars
	bodyRows := height - 2
	if bodyRows < 1 {
		bodyRows = 1
	}

	prefixPlain := "┌─ " + label + " "
	dashes := width - lipgloss.Width(prefixPlain) - 1
	if dashes < 0 {
		dashes = 0
	}
	top := StyleBorder.Render("┌─ ") + StyleBoxTitle.Render(label) +
		StyleBorder.Render(" "+strings.Repeat("─", dashes)+"┐")
	bottom := StyleBorder.Render("└" + strings.Repeat("─", width-2) + "┘")
	bar := StyleBorder.Render("│")

	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	var b strings.Builder
	b.WriteString(top + "\n")
	for i := 0; i < bodyRows; i++ {
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		b.WriteString(bar + fitLine(line, inner) + bar + "\n")
	}
	b.WriteString(bottom + "\n")
	return b.String()
}

// fitLine pads (with spaces) or truncates s to exactly w visible columns,
// preserving ANSI styling. Used to align the right border of a box.
func fitLine(s string, w int) string {
	if w < 0 {
		w = 0
	}
	vis := lipgloss.Width(s)
	switch {
	case vis == w:
		return s
	case vis < w:
		return s + strings.Repeat(" ", w-vis)
	default:
		return ansi.Truncate(s, w, "")
	}
}

// The id column is sized from the data. The floor keeps a list of short ids
// from looking cramped; the cap keeps one pathological id from pushing the
// counts past the right border.
const (
	overviewAgentIDMin = 16
	overviewAgentIDMax = 32
)

func (a *App) renderOverviewTab(height int) string {
	o := a.model.overviewTab
	if o == nil {
		return a.box(a.metricsBoxTitle("OVERVIEW"), "no data\n", height)
	}

	status := StyleSuccess.Render("●")
	if a.model.loading {
		status = StyleWarning.Render("⟳")
	}

	var b strings.Builder
	fmt.Fprintf(&b,
		"Status:       %s %s\n"+
			"Concurrency:  %d workers\n"+
			"Agents:       %d active\n"+
			"\n"+
			"Agents:\n",
		status, valueOr(o.Status, "Unknown"),
		o.Concurrency,
		o.ActiveAgents)

	// Long agent ids are common (workspace-role pairs), so a fixed pad lines up
	// only the ids that happen to match it.
	idWidth := overviewAgentIDMin
	for _, ac := range o.AgentBreakdown {
		if w := lipgloss.Width(ac.ID); w > idWidth {
			idWidth = w
		}
	}
	if idWidth > overviewAgentIDMax {
		idWidth = overviewAgentIDMax
	}

	for _, ac := range o.AgentBreakdown {
		runStr := fmt.Sprintf("%d/%d", ac.Running, ac.MaxWorkers)
		if ac.Running >= ac.MaxWorkers {
			runStr = StyleWarning.Render(runStr)
		} else if ac.Running > 0 {
			runStr = StyleSuccess.Render(runStr)
		}
		// The separator is explicit: an id that exactly fills idWidth would
		// otherwise run into the count ("qa-mobile-explorer0/1").
		label := fmt.Sprintf("  %-*s %s", idWidth, truncate(ac.ID, idWidth), runStr)
		b.WriteString(label + "\n")
	}

	costStr := "—"
	if o.TodayCostUSD > 0 {
		costStr = format.USD(o.TodayCostUSD)
	}
	tokensStr := "—"
	if o.TodayTokens > 0 {
		tokensStr = fmt.Sprintf("%s in / %s out / %s total", format.Tokens(o.TodayInputTokens), format.Tokens(o.TodayOutputTokens), format.Tokens(o.TodayTokens))
	}
	// A waiting approval is a to-do, not a measurement: it is the one line here
	// that stays until a human acts, so it is rendered as an alert when non-zero
	// and dimmed to a plain zero otherwise.
	approvals := StyleMuted.Render("0")
	if o.PendingApprovals > 0 {
		approvals = StyleWarning.Render(fmt.Sprintf("%d ⏸ — Shift+A to list, a on the task to answer", o.PendingApprovals))
	}

	// The windowed figures lead: how long work takes is the question this tab
	// answers, and counting tasks said nothing about it. Running, Queued and
	// Approvals follow as live to-dos — present tense, not windowed — and Usage
	// closes the block.
	window := a.model.metricsWindow.Label()
	innerWidth := a.model.width - 2
	if innerWidth < 22 {
		innerWidth = 22 // the floor box() applies
	}
	b.WriteString("\n")
	b.WriteString(overviewDurationsBlock(o.Durations, o.TasksDone, o.TasksFailed, window, innerWidth))

	fmt.Fprintf(&b,
		"\nLive:\n"+
			"  Running:    %d\n"+
			"  Queued:     %d\n"+
			"  Approvals:  %s\n",
		o.ActiveRuns,
		o.QueuedTasks,
		approvals,
	)

	fmt.Fprintf(&b,
		"\nUsage (%s):\n"+
			"  Cost:     %s\n"+
			"  Tokens:   %s\n",
		window,
		costStr,
		tokensStr,
	)
	b.WriteString(a.renderOverviewResources())
	return a.box(a.metricsBoxTitle("OVERVIEW"), b.String(), height)
}

// overviewDurationsBlock is the Overview's windowed answer: how long workflow
// runs took, wall and active side by side, and how long a single agent run took
// underneath. Counts appear only as sample sizes.
//
// The two workflow distributions are adjacent and labelled on purpose: the gap
// between them is the information (wall includes the waiting, active is the
// time something executed), so one without the other says very little.
//
// The block is built widest-first and takes the first layout that fits: with
// the maxima, then without them, then without the p90s. The wall/active pair
// and every N are never dropped — a percentile without its sample size is not
// interpretable, and the pair is the question.
func overviewDurationsBlock(d *db.ActivityDurations, tasksDone, tasksFailed int, window string, width int) string {
	const indent = "  "
	if d == nil {
		return indent + StyleMuted.Render("durations unavailable — the database could not be read") + "\n"
	}

	hasInstances := d.Instances.N > 0
	hasRuns := d.Runs.N > 0
	if !hasInstances && !hasRuns {
		// No finished run is not a run of zero seconds. The window scopes the
		// absence, or it would read as "never" on a seven-day window.
		return StyleFooterDim.Render(indent+"no finished runs "+window) + "\n"
	}

	var b strings.Builder
	if hasInstances {
		// Tasks and workflow runs are different units and must not be added: a
		// task can run several workflows, and it is the runs that carry the
		// durations below. Each figure is labelled with its unit so the line
		// cannot be read as one partitioned total (640 tasks, 781 runs).
		tasks := tasksDone + tasksFailed
		taskWord := "tasks"
		if tasks == 1 {
			taskWord = "task"
		}
		title := "Finished (" + window + "):  "
		runs := StyleValueStrong.Render(sampleSize(d.Instances.N, "run", "runs"))
		split := ""
		if tasks > 0 {
			split = StyleMuted.Render(fmt.Sprintf(" · %d %s done · ", tasksDone, taskWord)) +
				StyleError.Render(strconv.Itoa(tasksFailed)) + StyleMuted.Render(" failed")
		}
		// A clipped "105 task…" would read as a figure, so on a narrow terminal
		// the split is dropped rather than half-drawn; the run count is the
		// part that must survive.
		if lipgloss.Width(title+runs+split) <= width {
			b.WriteString(title + runs + split + "\n")
		} else {
			b.WriteString(title + runs + "\n")
		}
	} else {
		b.WriteString(StyleFooterDim.Render(indent+"no finished runs "+window) + "\n")
	}

	// layout builds the whole duration group for one degradation tier, from
	// scratch: the widest candidate must not share backing array with a later
	// one, or appending would overwrite it.
	layout := func(withMax, withP90 bool) []string {
		lines := []string{"Durations (" + window + "):"}
		if hasInstances {
			lines = append(lines,
				durationRow("Wall:    ", d.Instances, withMax, withP90),
				durationRow("Active:  ", d.Active, withMax, withP90))
		}
		if hasRuns {
			agents := durationRow("Agents:  ", d.Runs, false, withP90)
			// The agent-run distribution has no separate counts line, so its N
			// rides on the row itself.
			agents += StyleMuted.Render("  (" + sampleSize(d.Runs.N, "run", "runs") + ")")
			lines = append(lines, agents)
		}
		return lines
	}

	// The shortest layout is the fallback when even that overflows; box() clips
	// the row, which is better than dropping the pair or an N.
	lines := layout(false, false)
	for _, tier := range [][2]bool{{true, true}, {false, true}} {
		if candidate := layout(tier[0], tier[1]); blockFits(candidate, width) {
			lines = candidate
			break
		}
	}
	for _, line := range lines {
		b.WriteString(line + "\n")
	}
	return b.String()
}

// durationRow is one labelled percentile group, with the label padded so the
// three p50s line up: an operator compares those columns directly.
func durationRow(label string, s db.DurationStats, withMax, withP90 bool) string {
	out := "  " + StyleMuted.Render(label) +
		StyleMuted.Render("p50 ") + StyleValueStrong.Render(formatCompactDuration(s.P50))
	if withP90 {
		out += StyleMuted.Render(" · p90 ") + StyleValueStrong.Render(formatCompactDuration(s.P90))
	}
	if withMax {
		out += StyleMuted.Render(" · max ") + StyleValueStrong.Render(formatCompactDuration(s.Max))
	}
	return out
}

// blockFits reports whether every line of a layout fits the panel width.
func blockFits(lines []string, width int) bool {
	for _, line := range lines {
		if lipgloss.Width(line) > width {
			return false
		}
	}
	return true
}

// sampleSize renders a count with its noun: "1 run", "114 runs".
func sampleSize(n int, singular, plural string) string {
	if n == 1 {
		return "1 " + singular
	}
	return strconv.Itoa(n) + " " + plural
}

// metricsBoxTitle names a metrics tab and the window its figures cover, so no
// number on screen is printed without saying what stretch of time it is over.
// The label falls back to the short form — and then to the bare tab name — only
// when the full phrase would overrun a narrow box's top border; the section
// headers inside still spell the window out.
func (a *App) metricsBoxTitle(tab string) string {
	width := a.model.width
	if width < 24 {
		width = 24 // the floor box() applies
	}
	full := tab + " · " + a.model.metricsWindow.Label()
	if lipgloss.Width("┌─ "+full+" ") < width-1 {
		return full
	}
	short := tab + " · " + a.model.metricsWindow.ShortLabel()
	if lipgloss.Width("┌─ "+short+" ") < width-1 {
		return short
	}
	return tab
}

// formatMetricDuration renders a millisecond figure the way an operator reads
// it — seconds, minutes or hours — instead of always in seconds, where a
// 5-hour task shows as "21600.0s".
func formatMetricDuration(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%.0fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%.1fm", d.Minutes())
	default:
		return fmt.Sprintf("%.1fh", d.Hours())
	}
}

// renderOverviewResources renders the live CPU and memory of the hive.
//
// It is a separate section because it answers a different question from the
// counters above: those say what the hive did, and this says what it is costing
// right now. "Hive" is the daemon and its whole tree — the agent CLIs and the
// MCP servers and node children under them — which is where the memory
// actually goes; "daemon" alone is just the process the user started.
func (a *App) renderOverviewResources() string {
	var b strings.Builder
	b.WriteString("\n" + StyleTableHeader.Render("Resources (measured on this machine)") + "\n")

	if a.resourceUsage == nil {
		return b.String() + StyleMuted.Render("  measuring…") + "\n"
	}

	cpu := func(percent float64) string {
		if a.resourceUsage.Baseline {
			// The first sample has nothing to difference against; 0% would be a
			// lie that reads as "idle".
			return "—"
		}
		return fmt.Sprintf("%.1f%%", percent)
	}
	hive := a.resourceTree(a.daemonPID)
	if a.daemonPID <= 0 || hive.Processes == 0 {
		return b.String() + StyleMuted.Render("  daemon not reachable — its tree cannot be measured") + "\n"
	}
	fmt.Fprintf(&b, "  Hive:    %6s CPU  %s  %d processes\n",
		cpu(hive.CPUPercent), procstat.FormatBytes(hive.RSS), hive.Processes)
	if own, ok := a.resourceUsage.Process(a.daemonPID); ok {
		fmt.Fprintf(&b, "  Daemon:  %6s CPU  %s\n",
			cpu(own.CPUPercent), procstat.FormatBytes(own.RSS))
	}
	return b.String()
}

func (a *App) renderUsageTab(height int) string {
	u := a.model.usageTab
	if u == nil {
		return a.box("USAGE", StyleMuted.Render("No data yet")+"\n", height)
	}

	innerW := a.model.width - 4
	if innerW < 20 {
		innerW = 20
	}

	var b strings.Builder

	// ── Daily cost bar chart ──────────────────────────────────────────────
	// One bar per day (date as the row label) rather than an interpolated line:
	// daily totals are discrete, and a line between sparse points implies trends
	// that don't exist (e.g. a lone day with tokens looks like gradual growth).
	if len(u.Daily) > 0 {
		items := make([]barItem, len(u.Daily))
		anyCost := false
		for i, d := range u.Daily {
			items[i] = barItem{Label: d.Date, Value: d.CostUSD}
			if d.CostUSD > 0 {
				anyCost = true
			}
		}
		b.WriteString(StyleTableHeader.Render("Daily Cost (USD) — last 14 days") + "\n")
		if anyCost {
			b.WriteString(barChart(items, barOpts{maxWidth: innerW}))
		} else {
			b.WriteString(StyleMuted.Render("  No cost data yet") + "\n")
		}
		b.WriteString("\n")
	}

	// ── Daily tokens bar chart ────────────────────────────────────────────
	if len(u.Daily) > 0 {
		items := make([]barItem, len(u.Daily))
		anyTokens := false
		for i, d := range u.Daily {
			items[i] = barItem{Label: d.Date, Value: float64(d.TotalTokens)}
			if d.TotalTokens > 0 {
				anyTokens = true
			}
		}
		b.WriteString(StyleTableHeader.Render("Daily Tokens — last 14 days") + "\n")
		if anyTokens {
			b.WriteString(barChart(items, barOpts{maxWidth: innerW, valueFmt: formatTokens}))
		} else {
			b.WriteString(StyleMuted.Render("  No token data yet") + "\n")
		}
		b.WriteString("\n")
	}

	// ── Per-agent cost bar chart ──────────────────────────────────────────
	if len(u.Agents) > 0 {
		items := make([]barItem, len(u.Agents))
		for i, a := range u.Agents {
			items[i] = barItem{Label: a.AgentID, Value: a.CostUSD}
		}
		b.WriteString(StyleTableHeader.Render("Cost by Agent (all time)") + "\n")
		b.WriteString(barChart(items, barOpts{maxWidth: innerW, showPct: true, pctOfTotal: true}))
	}

	if b.Len() == 0 {
		b.WriteString(StyleMuted.Render("  No usage data yet. Run some tasks first.") + "\n")
	}

	return a.box("USAGE", b.String(), height)
}

func (a *App) renderTasksTab(height int) string {
	t := a.model.tasksTab
	if t == nil {
		return a.box("TASKS", StyleMuted.Render("No tasks yet")+"\n", height)
	}
	switch t.View {
	case TaskViewDetail:
		return a.renderTaskDetail(t, height)
	case TaskViewLogs:
		return a.renderTaskLogs(t, height)
	case TaskViewWorkflow:
		return a.renderWorkflowMonitor(t, height)
	case TaskViewTranscript:
		return a.renderTaskTranscript(t, height)
	case TaskViewBoard:
		// Below the legibility floor the board declines to render and the list
		// takes over, rather than producing an unreadable grid.
		if out := a.renderBoard(t, height); out != "" {
			return out
		}
		return a.renderTaskList(t, height)
	default:
		return a.renderTaskList(t, height)
	}
}

// approvalsEmptyMessage explains why the approvals-only view (Shift+A) has
// nothing to show. "Nothing is waiting on approval right now" is only true
// when that is actually the case — TicketsOnly (Shift+T), the status filter
// (Shift+F) and the text filter all compose with ApprovalsOnly as a strict AND
// in filteredTasks, so a leftover filter from earlier in the session can hide a
// real pending approval while this view claims there is none. That is the one
// thing this view exists to never do (#476), so when the unfiltered history has
// approval-waiting tasks that some other active filter is hiding, say so
// instead.
func (a *App) approvalsEmptyMessage(t *TasksTab) string {
	waiting := 0
	for _, it := range t.History {
		if blockedOnApproval(it.Status, it.BlockedReason) {
			waiting++
		}
	}
	if waiting == 0 {
		return "Nothing is waiting on approval right now"
	}
	plural := "s"
	if waiting == 1 {
		plural = ""
	}
	// Name every filter that is on, so one press clears each of them; the
	// operator cannot see the rows, so they cannot work out which filter it is.
	var hiding []string
	if t.TicketsOnly {
		hiding = append(hiding, "tickets-only (Shift+T)")
	}
	if t.StatusFilter != "" {
		hiding = append(hiding, fmt.Sprintf("status %q (Shift+F)", t.StatusFilter))
	}
	if t.FilterText != "" {
		hiding = append(hiding, "the filter (esc)")
	}
	if len(hiding) == 0 {
		// Every other active filter was ruled out above, so filteredTasks and
		// this count should agree — fall back rather than assert a mismatch.
		return "Nothing is waiting on approval right now"
	}
	return fmt.Sprintf("%d task%s waiting on approval, hidden by %s",
		waiting, plural, strings.Join(hiding, " and "))
}

func (a *App) renderTaskList(t *TasksTab, height int) string {
	items := a.filteredTasks(t)
	if len(items) == 0 {
		msg := "No tasks yet — start the dispatcher and give it work."
		if t.ApprovalsOnly {
			msg = a.approvalsEmptyMessage(t)
		} else if t.FilterText != "" {
			msg = "No tasks match filter"
		} else if t.StatusFilter != "" {
			msg = fmt.Sprintf("No tasks with status %q — Shift+F to pick another, esc to clear", t.StatusFilter)
		} else if t.TicketsOnly {
			msg = "No ticket-bound tasks (Shift+T to show routine/plugin-sourced runs too)"
		}
		title := "TASKS"
		if t.TicketsOnly {
			title += " [tickets-only]"
		}
		if t.ApprovalsOnly {
			title += " [⏸ approvals]"
		}
		if t.StatusFilter != "" {
			title += " [status:" + t.StatusFilter + "]"
		}
		if t.FilterActive {
			title += " [/" + t.FilterText + "▌]"
		} else if t.FilterText != "" {
			title += " [/" + t.FilterText + "]"
		}
		return a.box(title, StyleMuted.Render(msg)+"\n", height)
	}

	// The layout comes from the built-in widths plus settings.dashboard.columns;
	// see taskColumnWidths. A column the operator hid is absent from both the
	// header and every row, and the space it would have taken goes to TASK.
	cols := a.taskColumnWidths(items)

	var b strings.Builder

	// Box title with sort/filter indicators
	title := "TASKS"
	parts := []string{}
	if t.TicketsOnly {
		parts = append(parts, "tickets-only")
	}
	if t.ApprovalsOnly {
		parts = append(parts, "⏸ approvals")
	}
	if t.StatusFilter != "" {
		parts = append(parts, "status:"+t.StatusFilter)
	}
	if t.FilterActive {
		parts = append(parts, "/"+t.FilterText+"▌")
	} else if t.FilterText != "" {
		parts = append(parts, "/"+t.FilterText)
	}
	if t.SortField != "" {
		dir := "↓"
		if t.SortAsc {
			dir = "↑"
		}
		parts = append(parts, "sort:"+t.SortField+dir)
	}
	if len(parts) > 0 {
		title += " [" + strings.Join(parts, " ") + "]"
	}

	headerCells := []string{pad("", taskCursorW)}
	if cols.number > 0 {
		headerCells = append(headerCells, pad("#", cols.number))
	}
	if cols.title > 0 {
		headerCells = append(headerCells, pad("TASK", cols.title))
	}
	if cols.step > 0 {
		headerCells = append(headerCells, pad("STEP", cols.step))
	}
	if cols.status > 0 {
		headerCells = append(headerCells, pad("STATUS", cols.status))
	}
	if cols.when > 0 {
		headerCells = append(headerCells, "WHEN")
	}
	b.WriteString(StyleTableHeader.Render(strings.Join(headerCells, " ")) + "\n")

	rowsAvail := height - 3 // borders + header
	if rowsAvail < 1 {
		rowsAvail = 1
	}

	// Window the list so the cursor row stays visible
	start := t.SelectedIdx - rowsAvail/2
	if start > len(items)-rowsAvail {
		start = len(items) - rowsAvail
	}
	if start < 0 {
		start = 0
	}
	end := start + rowsAvail
	if end > len(items) {
		end = len(items)
	}

	for i := start; i < end; i++ {
		it := items[i]
		selected := i == t.SelectedIdx
		cursor := "  "
		if selected {
			cursor = StyleFocusedArrow.Render("▶") + " "
		}
		cells := []string{cursor}
		if cols.number > 0 {
			num := pad(format.TruncateMiddle(valueOr(it.Number, "—"), cols.number), cols.number)
			if selected {
				num = StyleSelectedRow.Render(num)
			} else {
				num = StyleAccent.Render(num)
			}
			cells = append(cells, num)
		}
		if cols.title > 0 {
			titleText := pad(truncate(valueOr(it.Title, it.TaskID), cols.title), cols.title)
			if selected {
				titleText = StyleSelectedRow.Render(titleText)
			}
			cells = append(cells, titleText)
		}
		if cols.step > 0 {
			// The agent column used to live here. An agent is a property of a
			// step, not of a task, so for a task running several steps it showed
			// one arbitrary agent of many; the step it is on is both true and
			// more useful. The agent is still on the detail view, where it is
			// accurate.
			agent := progressCell(taskProgressOf(it), cols.step)
			if selected {
				agent = StyleSelectedRow.Render(agent)
			}
			cells = append(cells, agent)
		}
		if cols.status > 0 {
			status := taskSourceStatusBadge(it, cols.status)
			if selected {
				status = StyleSelectedRow.Render(status)
			}
			cells = append(cells, status)
		}
		if cols.when > 0 {
			when := taskWhen(it)
			if cols.whenClipped {
				when = pad(truncate(when, cols.when), cols.when)
			}
			if selected {
				when = StyleSelectedRow.Render(when)
			} else {
				when = StyleMuted.Render(when)
			}
			cells = append(cells, when)
		}
		b.WriteString(strings.Join(cells, " ") + "\n")
	}
	// A "load more" hint takes the row under the last task when the window
	// reaches the end of the loaded list and an older page is available (or
	// being fetched). Fetching is triggered by pushing the cursor past the end.
	if end == len(items) {
		hint := ""
		if t.ListLoadingMore {
			hint = "↓ loading older tasks…"
		} else if t.ListHasMore {
			hint = "↓ older tasks — press ↓/PgDn/End at the last row to load"
		}
		if hint != "" {
			b.WriteString(StyleMuted.Render(hint) + "\n")
		}
	}

	return a.box(title, b.String(), height)
}

// compareTimePtr is a 3-way comparison for optional timestamps, treating a nil
// pointer as the smallest value so missing times sort consistently at one end
// regardless of direction. Returning 0 for equal/both-nil keeps the comparator
// a valid strict weak ordering.
func compareTimePtr(a, b *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	case a.Before(*b):
		return -1
	case a.After(*b):
		return 1
	default:
		return 0
	}
}

// isTicketSource reports whether sourceID is configured as a ticket-tracker
// source (config.IsTicketSourceType), as opposed to a plugin-bridged
// scheduler/monitoring source. An id not found in config — a stale binding
// from a source that was since removed — is treated as ticket-bound so the
// filter never hides a row it cannot classify.
func (a *App) isTicketSource(sourceID string) bool {
	if a.cfg == nil {
		return true
	}
	for _, s := range a.cfg.Sources {
		if s.ID == sourceID {
			return config.IsTicketSourceType(s.Type)
		}
	}
	return true
}

// hasTicket reports whether a task row is bound to a ticket-tracker source
// item, as opposed to being a scheduled routine or other plugin-sourced run
// with no real ticket behind it (issue #475). A task with no bindings at all
// (a spawned/internal task) is not ticket-bound either.
func (a *App) hasTicket(it TaskItem) bool {
	for _, b := range it.Bindings {
		if a.isTicketSource(b.SourceID) {
			return true
		}
	}
	return false
}

// displayedTaskStatus is the value the Tasks list's STATUS column shows for a
// row: the bound source item's own status, or the task's lifecycle state when
// it has none.
//
// It is deliberately the same precedence taskSourceStatusBadge renders with, and
// it is what both the "status" sort and the status filter key on. Sorting or
// filtering on the lifecycle state alone made the list order and narrow by one
// thing while the column showed another — the column says "open", the sort says
// "running" — which is worse than having no sort at all, because the operator
// cannot tell which one the list is telling the truth about.
//
// The fallback is the stored lifecycle state rather than the badge's short label
// (which renames a blocked state to its reason): the status filter has to express
// the same predicate in SQL over internal_tasks.state, and a render-time renaming
// has no counterpart there. For every state the current build writes the two are
// the same string, so the column and this key agree.
func displayedTaskStatus(it TaskItem) string {
	if it.SourceStatus == "" {
		return it.Status
	}
	return it.SourceStatus
}

// filteredTasks returns the task list after applying the tickets-only toggle,
// the status filter, the text filter, and sort.
func (a *App) filteredTasks(t *TasksTab) []TaskItem {
	out := t.History
	if t.TicketsOnly {
		var ticketed []TaskItem
		for _, it := range out {
			if a.hasTicket(it) {
				ticketed = append(ticketed, it)
			}
		}
		out = ticketed
	}
	if t.ApprovalsOnly {
		var filtered []TaskItem
		for _, it := range out {
			if blockedOnApproval(it.Status, it.BlockedReason) {
				filtered = append(filtered, it)
			}
		}
		out = filtered
	}
	if t.StatusFilter != "" {
		var filtered []TaskItem
		for _, it := range out {
			if displayedTaskStatus(it) == t.StatusFilter {
				filtered = append(filtered, it)
			}
		}
		out = filtered
	}
	if t.FilterText != "" {
		filter := strings.ToLower(t.FilterText)
		var filtered []TaskItem
		for _, it := range out {
			if strings.Contains(strings.ToLower(it.Title), filter) ||
				strings.Contains(strings.ToLower(it.TaskID), filter) ||
				strings.Contains(strings.ToLower(it.Agent), filter) ||
				strings.Contains(strings.ToLower(it.Number), filter) ||
				strings.Contains(strings.ToLower(it.Status), filter) {
				filtered = append(filtered, it)
			}
		}
		out = filtered
	}

	sortField := t.SortField
	if sortField == "" {
		sortField = "time"
	}
	sort.SliceStable(out, func(i, j int) bool {
		var cmp int
		switch sortField {
		case "status":
			cmp = strings.Compare(displayedTaskStatus(out[i]), displayedTaskStatus(out[j]))
		case "step", "agent":
			// The STEP column replaced the AGENT column, and it is the step this
			// task is on that the column shows. Sorting by it.Agent instead —
			// what this field was called when the column was the agent's — sorted
			// by nothing at all: a list row carries no agent, so every
			// comparison was between two empty strings and the order never
			// changed while the title claimed it did.
			cmp = strings.Compare(out[i].StepID, out[j].StepID)
		case "number":
			cmp = strings.Compare(out[i].Number, out[j].Number)
		case "title":
			cmp = strings.Compare(out[i].Title, out[j].Title)
		case "updated":
			cmp = compareTimePtr(lastUpdate(out[i]), lastUpdate(out[j]))
		default:
			// time: newest first by default (StartedAt desc)
			cmp = compareTimePtr(out[i].StartedAt, out[j].StartedAt)
		}
		// Equal elements must compare false in both directions, otherwise the
		// comparator is not a valid strict weak ordering and SliceStable
		// reshuffles ties on every pass (the list never settles, especially on
		// status-desc where ties are common).
		if cmp == 0 {
			return false
		}
		if t.SortAsc {
			return cmp < 0
		}
		return cmp > 0
	})

	return out
}

// taskRollup derives the whole-task span and token totals from its workflow
// instances (each already aggregated from its steps), so the header reflects the
// entire run rather than only the last execution row (e.g. the merge step). It
// falls back to the detail instance when the task has no internal-task instance
// list, and to the execution-row values when neither carries a span/usage.
func taskRollup(d *TaskItem, detail *WorkflowInstanceItem) (started, completed *time.Time, inTok, outTok, totalTok, cacheCreate, cacheRead int, cost float64) {
	insts := d.Instances
	if len(insts) == 0 && detail != nil {
		insts = []WorkflowInstanceItem{*detail}
	}
	for _, in := range insts {
		if in.StartedAt != nil && (started == nil || in.StartedAt.Before(*started)) {
			started = in.StartedAt
		}
		if in.FinishedAt != nil && (completed == nil || in.FinishedAt.After(*completed)) {
			completed = in.FinishedAt
		}
		inTok += in.InputTokens
		outTok += in.OutputTokens
		totalTok += in.TotalTokens
		cacheCreate += in.CacheCreationTokens
		cacheRead += in.CacheReadTokens
		cost += in.CostUSD
	}
	if started == nil {
		started = d.StartedAt
	}
	if completed == nil {
		completed = d.CompletedAt
	}
	if totalTok == 0 { // no instance-level usage — fall back to the execution row
		inTok, outTok, totalTok, cost = d.InputTokens, d.OutputTokens, d.TotalTokens, d.CostUSD
	}
	return
}

func (a *App) renderTaskDetail(t *TasksTab, height int) string {
	d := t.Detail
	if d == nil {
		return a.box("TASK DETAILS", StyleMuted.Render("No details")+"\n", height)
	}

	lines := a.taskDetailLines(t)
	label := taskDetailLabel(d)

	rows := height - 2 // top + bottom borders
	if rows < 1 {
		rows = 1
	}
	// Clamp the scroll offset so the window always shows real content: never past
	// the line that leaves a single page visible at the bottom.
	maxStart := len(lines) - rows
	if maxStart < 0 {
		maxStart = 0
	}
	if t.DetailScroll > maxStart {
		t.DetailScroll = maxStart
	}
	if t.DetailScroll < 0 {
		t.DetailScroll = 0
	}
	start := t.DetailScroll
	end := start + rows
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	for i := start; i < end; i++ {
		b.WriteString(lines[i] + "\n")
	}
	return a.box(label, b.String(), height)
}

// taskDetailLines builds the full, styled content of the task detail view as
// individual visual lines. renderTaskDetail windows these by DetailScroll so a
// task with many workflow instances/children scrolls instead of being cut off.
func (a *App) taskDetailLines(t *TasksTab) []string {
	d := t.Detail
	rStart, rEnd, inTok, outTok, totalTok, cacheCreate, cacheRead, cost := taskRollup(d, t.DetailInstance)
	started, completed, dur := "—", "—", "—"
	if rStart != nil {
		started = rStart.Format("2006-01-02 15:04:05")
	}
	if rEnd != nil {
		completed = rEnd.Format("2006-01-02 15:04:05")
	}
	switch {
	case rStart != nil && rEnd != nil:
		dur = rEnd.Sub(*rStart).Round(time.Second).String()
	case d.Duration > 0:
		dur = d.Duration.Round(time.Second).String()
	}

	var b strings.Builder
	row := func(k, v string) {
		b.WriteString("  " + StyleLabel.Render(pad(k+":", 14)) + " " + v + "\n")
	}
	row("Number", StyleAccent.Render(valueOr(d.Number, "—")))
	row("Task ID", StyleValueStrong.Render(d.TaskID))
	row("Title", valueOr(d.Title, "—"))
	row("Status", taskStatusBadge(d.Status))
	// The list's STATUS column now shows the source item's own status, so the
	// lifecycle state it displaced is only visible here — show both, labelled,
	// rather than leaving the operator to infer one from the other.
	if d.SourceStatus != "" {
		// The panel keeps the badge's own width: settings.dashboard.columns
		// describes the list's table, and this panel has a layout of its own.
		row("Source", taskSourceStatusBadge(*d, statusBadgeW))
	}
	if d.OutstandingWorkflows > 0 {
		row("Outstanding", fmt.Sprintf("%d workflow(s) running", d.OutstandingWorkflows))
	}
	if d.ParentTitle != "" {
		row("Parent", StyleMuted.Render(d.ParentTitle))
	}
	row("Agent", valueOr(d.Agent, "—"))
	row("Model", valueOr(d.Model, "—"))
	row("Runner", valueOr(d.Runner, "—"))
	row("Attempts", fmt.Sprintf("%d", d.Attempt))
	row("Started", started)
	// Label the terminal timestamp by outcome: a failed task that shows
	// "Completed: <time>" reads as success even though the Status badge says
	// failed. CompletedAt is populated for both done and failed terminal states.
	endedLabel := "Completed"
	if d.Status == "failed" {
		endedLabel = "Failed at"
	}
	row(endedLabel, completed)
	row("Duration", dur)
	row("Tokens", fmt.Sprintf("%s in / %s out / %s total", format.Tokens(inTok), format.Tokens(outTok), format.Tokens(totalTok)))
	if cacheCreate > 0 || cacheRead > 0 {
		row("Cache", fmt.Sprintf("%d write / %d read", cacheCreate, cacheRead))
	}
	row("Turns / Calls", fmt.Sprintf("%d / %d", d.NumTurns, d.NumToolCalls))
	row("Cost", format.USD(cost))
	if d.URL != "" {
		row("URL", StyleInfo.Render(d.URL))
	}
	if d.Error != "" {
		b.WriteString("\n")
		b.WriteString("  " + StyleError.Render("Error:") + "\n")
		b.WriteString("  " + StyleError.Render(truncate(d.Error, a.model.width-4)) + "\n")
	}
	if t.DetailInstance != nil {
		b.WriteString(renderWorkflowSteps(t.DetailInstance, a.model.width-6))
	}
	b.WriteString(renderSourceBindings(d))
	b.WriteString(renderTaskLineage(d))
	b.WriteString(renderTaskInstances(d))
	b.WriteString(renderTaskTimeline(d))
	return strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
}

// renderSourceBindings renders a task's source bindings (9.1.2): one row per
// bound source item showing its number, source id, and deep link. Empty when the
// task has no bindings (e.g. a spawned task).
func renderSourceBindings(d *TaskItem) string {
	if len(d.Bindings) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n  " + StyleLabel.Render("Source Bindings") + "\n")
	for _, sb := range d.Bindings {
		b.WriteString(fmt.Sprintf("    %s  %s  %s\n",
			StyleAccent.Render(pad(valueOr(sb.ItemNumber, "—"), 10)),
			StyleMuted.Render(pad(sb.SourceID, 10)),
			StyleInfo.Render(sb.ItemURL),
		))
	}
	return b.String()
}

// renderTaskLineage renders a task's lineage (9.1.3 + 9.2): a root→self
// breadcrumb of ancestors and a tree of direct children. Each child node shows a
// state badge, a binding indicator, its title, and its workflow-instance count
// (9.2.2). Empty when the task is a root with no children.
func renderTaskLineage(d *TaskItem) string {
	var b strings.Builder
	if len(d.Lineage) > 1 { // a single-element lineage is just the task itself
		parts := make([]string, 0, len(d.Lineage))
		for i, n := range d.Lineage {
			title := valueOr(n.Title, n.TaskID)
			if i == len(d.Lineage)-1 {
				parts = append(parts, StyleValueStrong.Render(title)) // self, last
			} else {
				parts = append(parts, StyleMuted.Render(title))
			}
		}
		b.WriteString("\n  " + StyleLabel.Render("Lineage") + "  " + strings.Join(parts, StyleMuted.Render(" > ")) + "\n")
	}
	if len(d.Children) > 0 {
		b.WriteString("\n  " + StyleLabel.Render(fmt.Sprintf("Children (%d)", len(d.Children))) + "\n")
		for _, c := range d.Children {
			b.WriteString("    " + lineageNodeRow(c) + "\n")
		}
	}
	return b.String()
}

// lineageNodeRow renders one lineage tree node: state badge, binding indicator
// (● when the task has a source binding), title, and instance count.
func lineageNodeRow(n TaskLineageItem) string {
	bind := StyleFooterDim.Render("·")
	if n.HasBinding {
		bind = StyleAccent.Render("●")
	}
	return fmt.Sprintf("%s %s %s  %s",
		taskStatusBadge(n.State),
		bind,
		valueOr(n.Title, n.TaskID),
		StyleMuted.Render(fmt.Sprintf("(%d inst)", n.InstanceCount)),
	)
}

// renderTaskInstances renders every workflow instance bound to a task (9.1.4):
// a task may fan out to several workflows, so all instances are listed with their
// state, workflow id, creation time, and a resumed/sub-workflow marker.
func renderTaskInstances(d *TaskItem) string {
	if len(d.Instances) == 0 {
		return ""
	}
	const (
		colState = 12
		colWf    = 18
	)
	var b strings.Builder
	b.WriteString("\n  " + StyleLabel.Render(fmt.Sprintf("Workflow Instances (%d)", len(d.Instances))) + "\n")
	b.WriteString("    " + StyleLabel.Render(fmt.Sprintf("%s %s %s %s %s %s",
		pad("STATE", colState),
		pad("WORKFLOW", colWf),
		pad("STARTED", colTime),
		pad("ENDED", colTime),
		padLeft("DURATION", colDur),
		padLeft("TOKENS", colTok),
	)) + "\n")
	for _, in := range d.Instances {
		marker := ""
		switch {
		case in.ResumedFrom != "":
			marker = StyleMuted.Render("  (resumed)")
		case in.ParentInstanceID != "":
			marker = StyleMuted.Render("  (sub)")
		}
		dur := "—"
		if in.StartedAt != nil && in.FinishedAt != nil {
			dur = in.FinishedAt.Sub(*in.StartedAt).Round(time.Second).String()
		}
		b.WriteString(fmt.Sprintf("    %s %s %s %s %s %s%s\n",
			pad(wfInstanceBadge(in.State, in.BlockedReason), colState),
			pad(truncate(in.Workflow, colWf), colWf),
			StyleMuted.Render(pad(tsCell(in.StartedAt), colTime)),
			StyleMuted.Render(pad(tsCell(in.FinishedAt), colTime)),
			StyleMuted.Render(padLeft(dur, colDur)),
			StyleMuted.Render(padLeft(fmtTokensShort(in.TotalTokens), colTok)),
			marker,
		))
	}
	return b.String()
}

func renderTaskTimeline(d *TaskItem) string {
	if len(d.Events) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n  " + StyleLabel.Render(fmt.Sprintf("Timeline (%d)", len(d.Events))) + "\n")
	for _, event := range d.Events {
		b.WriteString(fmt.Sprintf("    %s  %s", StyleMuted.Render(event.Timestamp.Local().Format("15:04:05")), event.Type))
		if event.StepID != "" {
			b.WriteString(StyleMuted.Render(" · " + event.StepID))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// approvalBanner renders the parked gate's message for the detail panel.
//
// The message is the step's own question, written in the config and routinely
// carrying markdown. It used to be printed raw and unwrapped in one yellow
// string, which both showed the markup as text and spilled past the panel's
// border on any long line. It is rendered like the approval form's copy of the
// same message, and memoized because View runs on every keystroke while glamour
// is far too slow for that (#175).
func approvalBanner(msg string, width int) string {
	lines := approvalBannerLines(msg, width-2)
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("  " + StyleWarning.Render("⏸") + strings.TrimRight(lines[0], " ") + "\n")
	for _, ln := range lines[1:] {
		b.WriteString("  " + strings.TrimRight(ln, " ") + "\n")
	}
	return b.String()
}

// approvalBannerMemo caches the last banner render. One gate is on screen at a
// time, so a single entry keyed by (message, width) is all the panel needs; the
// lock guards against a future caller rendering off the UI goroutine.
var approvalBannerMemo struct {
	sync.Mutex
	msg   string
	width int
	lines []string
}

func approvalBannerLines(msg string, width int) []string {
	approvalBannerMemo.Lock()
	defer approvalBannerMemo.Unlock()
	if approvalBannerMemo.msg == msg && approvalBannerMemo.width == width {
		return approvalBannerMemo.lines
	}
	lines := markdownLines(msg, width)
	approvalBannerMemo.msg, approvalBannerMemo.width, approvalBannerMemo.lines = msg, width, lines
	return lines
}

// renderWorkflowSteps renders the step-progress panel for a task that ran
// through the workflow engine: the workflow id + instance state, an
// approval-waiting banner when parked, and one row per step.
func renderWorkflowSteps(inst *WorkflowInstanceItem, width int) string {
	var b strings.Builder
	b.WriteString("\n  " + StyleLabel.Render("Workflow") + "      " +
		StyleValueStrong.Render(valueOr(inst.Workflow, "—")) + "  " +
		wfInstanceBadge(inst.State, inst.BlockedReason) + "\n")

	if summary := wfInstanceSummary(inst); summary != "" {
		b.WriteString("              " + summary + "\n")
	}

	if blockedOnApproval(inst.State, inst.BlockedReason) && inst.Message != "" {
		b.WriteString(approvalBanner(inst.Message, width))
		if inst.Approval != nil {
			if len(inst.Approval.Approvers) > 0 {
				b.WriteString("  " + StyleMuted.Render("Approvers: "+strings.Join(inst.Approval.Approvers, ", ")) + "\n")
			}
			if len(inst.Approval.Fields) == 0 {
				b.WriteString("  " + StyleAccent.Render("Press y to approve or n to reject") + "\n")
			} else {
				b.WriteString("  " + StyleAccent.Render(fmt.Sprintf(
					"Press a to answer (%d fields) or n to reject", len(inst.Approval.Fields))) + "\n")
			}
		}
	}

	if len(inst.Steps) > 0 {
		b.WriteString("\n  " + StyleLabel.Render("Steps") + "\n")
		b.WriteString("    " + wfStepHeader() + "\n")
		for i, s := range inst.Steps {
			if i > 0 {
				if w := wfWaitRow(inst.Steps[i-1], s); w != "" {
					b.WriteString("    " + w + "\n")
				}
			}
			b.WriteString("    " + wfStepRow(s) + "\n")
		}
	}
	if m := wfFailureMarker(inst); m != "" {
		b.WriteString("  " + m + "\n")
	}
	b.WriteString(renderCIPolls(inst.CIPolls))
	return b.String()
}

// renderCIPolls renders the wait_for CI poll history: a header with the count
// and the latest status, then the most recent poll rows (oldest of the window
// first). Empty when the instance never polled CI.
func renderCIPolls(polls []CIPollItem) string {
	if len(polls) == 0 {
		return ""
	}
	const window = 8
	var b strings.Builder
	last := polls[len(polls)-1]
	b.WriteString("\n  " + StyleLabel.Render(fmt.Sprintf("CI Polls (%d)", len(polls))) +
		"   " + StyleMuted.Render("last: ") + ciPollStatusStyle(last.Status).Render(last.Status) +
		StyleMuted.Render(" · "+last.CheckedAt.Format("01-02 15:04:05")) + "\n")

	start := 0
	if len(polls) > window {
		start = len(polls) - window
		b.WriteString("    " + StyleMuted.Render(fmt.Sprintf("… %d earlier", start)) + "\n")
	}
	for _, p := range polls[start:] {
		row := StyleMuted.Render(pad(p.CheckedAt.Format("01-02 15:04:05"), 17)) + "  " +
			ciPollStatusStyle(p.Status).Render(pad(p.Status, 8))
		if p.Detail != "" {
			row += "  " + StyleMuted.Render(truncate(p.Detail, 50))
		}
		b.WriteString("    " + row + "\n")
	}
	return b.String()
}

// ciPollStatusStyle maps a recorded CI poll status to a display style.
func ciPollStatusStyle(status string) lipgloss.Style {
	switch status {
	case "passed":
		return StyleSuccess
	case "failed", "timeout", "error":
		return StyleError
	case "pending":
		return StyleWarning
	default:
		return StyleMuted
	}
}

// wfFailureMarker returns a one-line notice when an instance is failed but none
// of its recorded steps is — i.e. the run died after (or between) the steps that
// were persisted (e.g. a later CI-wait or gate), so the all-passed step list
// would otherwise read as a completed run.
func wfFailureMarker(inst *WorkflowInstanceItem) string {
	if inst.State != db.InstanceStateFailed {
		return ""
	}
	for _, s := range inst.Steps {
		if s.State == db.StepStateFailed {
			return "" // the failing step is already visible in the list
		}
	}
	after := "before any step completed"
	if n := len(inst.Steps); n > 0 {
		after = "after step '" + inst.Steps[n-1].StepID + "'"
	}
	return StyleError.Render("✗ workflow failed " + after + " — no further steps recorded")
}

// wfInstanceSummary renders a one-line dated-span/duration/token/cost rollup for
// an instance, or "" when it has no recorded span (e.g. a pending instance with no
// started step). Shown under the Workflow header.
func wfInstanceSummary(inst *WorkflowInstanceItem) string {
	if inst.StartedAt == nil {
		return ""
	}
	parts := []string{datedSpan(inst.StartedAt, inst.FinishedAt)}
	if inst.FinishedAt != nil {
		parts = append(parts, inst.FinishedAt.Sub(*inst.StartedAt).Round(time.Second).String())
	}
	parts = append(parts, fmtTokensShort(inst.TotalTokens)+" tokens")
	if inst.CacheCreationTokens > 0 || inst.CacheReadTokens > 0 {
		parts = append(parts, fmtTokensShort(inst.CacheCreationTokens+inst.CacheReadTokens)+" cache")
	}
	if inst.CostUSD > 0 {
		parts = append(parts, format.USD(inst.CostUSD))
	}
	return StyleMuted.Render(strings.Join(parts, "  ·  "))
}

// Step/instance table column widths, shared by header and rows so they align.
// colTime fits tsTimeFmt ("01-02 15:04:05").
const (
	colStep  = 14
	colAgent = 14
	colTime  = 14
	colDur   = 8
	colTok   = 8
)

// stepGapColumn is the number of characters from the start of a step row (after
// the caller's indent) to where the STARTED cell begins: glyph + sep + step +
// sep + agent + sep. The wait-between-steps marker is padded to it so it sits
// under the timestamps.
const stepGapColumn = 1 + 1 + colStep + 1 + colAgent + 1

// minStepWait is the smallest inter-step gap worth showing: below it the gap is
// just dispatch/queue latency (a few seconds), which would only add noise lines.
const minStepWait = 30 * time.Second

// wfWaitRow renders the idle gap between a finished step and the next step's
// start (CI waits, approvals, queue time), aligned under the STARTED column.
// Returns "" when either timestamp is missing or the gap is below minStepWait.
func wfWaitRow(prev, cur WorkflowStepItem) string {
	if prev.FinishedAt == nil || cur.StartedAt == nil {
		return ""
	}
	gap := cur.StartedAt.Sub(*prev.FinishedAt).Round(time.Second)
	if gap < minStepWait {
		return ""
	}
	return strings.Repeat(" ", stepGapColumn) + StyleMuted.Render("↓ "+gap.String()+" waiting")
}

// wfStepHeader renders the column header for the step table. The leading single
// space stands in for the per-row status glyph so "STEP" aligns over the step id.
func wfStepHeader() string {
	return StyleLabel.Render(fmt.Sprintf("%s %s %s %s %s %s %s  %s",
		" ",
		pad("STEP", colStep),
		pad("AGENT", colAgent),
		pad("STARTED", colTime),
		pad("ENDED", colTime),
		padLeft("DURATION", colDur),
		padLeft("TOKENS", colTok),
		"STATE",
	))
}

// wfStepRow formats a single workflow step as one columnar display row (glyph,
// step id, agent, started, ended, duration, tokens, state) without indentation or
// trailing newline, aligned under wfStepHeader. Callers add the indent.
func wfStepRow(s WorkflowStepItem) string {
	stateLabel := stepStateLabel(s.State, s.BlockedReason)
	if s.Cached || s.SkippedReason == string(state.ReasonCached) {
		stateLabel += " (cached)"
	}
	return fmt.Sprintf("%s %s %s %s %s %s %s  %s",
		wfStepGlyph(s.State, s.BlockedReason),
		pad(truncate(s.StepID, colStep), colStep),
		pad(truncate(s.Agent, colAgent), colAgent),
		StyleMuted.Render(pad(tsCell(s.StartedAt), colTime)),
		StyleMuted.Render(pad(tsCell(s.FinishedAt), colTime)),
		StyleMuted.Render(padLeft(valueOr(s.Duration, "—"), colDur)),
		StyleMuted.Render(padLeft(fmtTokensShort(s.TotalTokens), colTok)),
		wfStateStyle(s.State, s.BlockedReason).Render(stateLabel),
	)
}

// blockedOnApproval reports whether an instance is parked on a human approval
// gate, as opposed to a CI wait or an orphaning interrupt — all three of which
// share the 'blocked' state and are told apart only by the reason (#465). The
// legacy state is recognised so an un-migrated database still shows its banner.
func blockedOnApproval(st, reason string) bool {
	return st == "approval_waiting" ||
		(state.Normalize(st) == state.Blocked && reason == string(state.ReasonApproval))
}

// stepStateLabel is the word shown for a step's state, expanded with its reason
// when the state alone is ambiguous. "blocked" says a step is parked; only
// "blocked:approval" says what it is parked on (#465).
func stepStateLabel(st, reason string) string {
	canon, implied := state.NormalizeWithReason(st)
	if reason == "" {
		reason = string(implied)
	}
	if canon == state.Blocked && reason != "" {
		return "blocked:" + reason
	}
	return string(canon)
}

// wfInstanceBadge renders an instance's state. It takes the blocked reason
// because the canonical vocabulary collapses approval waits, CI waits and
// interruption onto "blocked" (#465) — and those three want different words and
// different colours: two are healthy parks, the third is an orphan.
func wfInstanceBadge(st, reason string) string {
	canon, implied := state.NormalizeWithReason(st)
	// A legacy row carries its reason inside the state name
	// ('approval_waiting', 'waiting', 'interrupted') and has no reason column
	// value. Recover it rather than rendering a bare "blocked" that says less
	// than the old vocabulary did.
	if reason == "" {
		reason = string(implied)
	}
	switch canon {
	case state.Done:
		return StyleSuccess.Render("done")
	case state.Failed:
		return StyleError.Render("failed")
	case state.Canceled:
		return StyleMuted.Render("canceled")
	case state.Running:
		return StyleWarning.Render("running")
	case state.Queued:
		return StyleMuted.Render("queued")
	case state.Blocked:
		switch reason {
		case string(state.ReasonInterrupted):
			return StyleError.Render("interrupted")
		case "":
			return StyleWarning.Render("blocked")
		default:
			return StyleWarning.Render("blocked:" + reason)
		}
	default:
		return StyleMuted.Render(st)
	}
}

func wfStepGlyph(st, reason string) string {
	switch state.Normalize(st) {
	case state.Done:
		return StyleSuccess.Render("✓")
	case state.Failed:
		return StyleError.Render("✗")
	case state.Running:
		return StyleWarning.Render("●")
	case state.Blocked:
		if reason == string(state.ReasonInterrupted) {
			return StyleError.Render("⊗")
		}
		return StyleWarning.Render("⏸")
	case state.Skipped:
		return StyleMuted.Render("⊘")
	default:
		return StyleMuted.Render("○")
	}
}

func wfStateStyle(st, reason string) lipgloss.Style {
	switch state.Normalize(st) {
	case state.Done:
		return StyleSuccess
	case state.Failed:
		return StyleError
	case state.Blocked:
		if reason == string(state.ReasonInterrupted) {
			return StyleError
		}
		return StyleWarning
	case db.StepStateRunning:
		return StyleWarning
	default:
		return StyleMuted
	}
}

// taskLabel resolves a short human label for a task id ("ERP-42 — Fix the thing"),
// from the rows already loaded in the Tasks tab. It falls back to the id itself,
// which is still better than showing nothing.
func (a *App) taskLabel(taskID string) string {
	if taskID == "" {
		return ""
	}
	t := a.model.tasksTab
	if t == nil {
		return taskID
	}
	for _, it := range t.History {
		if it.TaskID != taskID && it.DrillKey != taskID {
			continue
		}
		title := strings.TrimSpace(it.Title)
		switch {
		case it.Number != "" && title != "":
			return it.Number + " — " + title
		case title != "":
			return title
		case it.Number != "":
			return it.Number
		}
		break
	}
	return taskID
}

func taskDetailLabel(d *TaskItem) string {
	prefix := ""
	if d.Number != "" {
		prefix = d.Number + " "
	}
	title := strings.TrimSpace(d.Title)
	const maxTitle = 60
	if len(title) > maxTitle {
		title = title[:maxTitle-1] + "…"
	}
	if title != "" {
		return "TASK " + prefix + "— " + title
	}
	return "TASK " + prefix + "— " + d.TaskID
}

func (a *App) renderTaskLogs(t *TasksTab, height int) string {
	if len(t.Logs) == 0 && len(t.InstanceHistory) == 0 {
		label := "TASK LOGS"
		if t.Detail != nil {
			label = taskDetailLabel(t.Detail)
		}
		body := StyleMuted.Render("No logs recorded for this task.")
		if a.model.loading {
			body = a.loadingLine("Loading logs…")
		}
		return a.box(label, body+"\n", height)
	}

	lines := a.taskLogLines()

	rows := height - 2 // top + bottom borders
	if rows < 1 {
		rows = 1
	}
	// Follow mode: keep the viewport pinned to the tail; scrolling down to the
	// last page re-engages it (matching the G/end semantics).
	maxStart := pinToTail(len(lines), rows)
	if t.LogScroll >= maxStart {
		t.LogFollow = true
	}
	if t.LogFollow {
		t.LogScroll = maxStart
	}
	// A "load older" hint takes the top row when the flat-log tail is scrolled to
	// its start and an older page is available (or being fetched).
	hint := ""
	if t.LogScroll == 0 && len(t.InstanceHistory) == 0 {
		if t.LogLoadingMore {
			hint = "↑ loading older logs…"
		} else if t.LogHasMore {
			hint = "↑ older logs — press ↑/PgUp to load"
		}
	}
	if hint != "" && rows > 1 {
		rows-- // reserve a row for the hint so the box height is unchanged
	}
	start := t.LogScroll
	if start > len(lines)-1 {
		start = len(lines) - 1
	}
	if start < 0 {
		start = 0
	}
	end := start + rows
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	if hint != "" {
		b.WriteString(StyleMuted.Render(hint) + "\n")
	}
	for i := start; i < end; i++ {
		b.WriteString(lines[i] + "\n")
	}
	label := "TASK LOGS"
	if t.Detail != nil {
		label = taskDetailLabel(t.Detail)
	}
	return a.box(label, b.String(), height)
}

// taskLogLines expands the per-task log entries into fully-wrapped, styled
// visual lines: messages with embedded newlines (the prompt, the multi-line
// agent conversation) are split, and long lines are wrapped to the box width,
// so the *whole* log is viewable by scrolling rather than truncated to one line.
func (a *App) taskLogLines() []string {
	t := a.model.tasksTab
	if t == nil {
		return nil
	}
	if len(t.InstanceHistory) > 0 {
		return a.taskHistoryLines()
	}
	return a.logEntryLines(t.Logs)
}

// taskHistoryLines flattens the per-instance history into styled visual lines for
// the repurposed logs view: each workflow instance becomes a labeled header, then
// its step rows, then its time-scoped log lines — oldest instance first, so a
// multi-workflow task reads top-to-bottom as a chronological story.
func (a *App) taskHistoryLines() []string {
	t := a.model.tasksTab
	if t == nil {
		return nil
	}
	sw := a.model.width - 8
	if sw < 20 {
		sw = 20
	}
	var out []string
	for i, seg := range t.InstanceHistory {
		if i > 0 {
			out = append(out, "") // blank separator between instances
		}
		out = append(out, historySegmentHeader(seg.Instance))
		if blockedOnApproval(seg.Instance.State, seg.Instance.BlockedReason) && seg.Instance.Message != "" {
			out = append(out, "  "+StyleWarning.Render("⏸ "+seg.Instance.Message))
		}
		if len(seg.Instance.Steps) > 0 {
			out = append(out, "  "+wfStepHeader())
		}
		for i, s := range seg.Instance.Steps {
			if i > 0 {
				if w := wfWaitRow(seg.Instance.Steps[i-1], s); w != "" {
					out = append(out, "  "+w)
				}
			}
			out = append(out, "  "+wfStepRow(s))
			if s.Summary != "" {
				out = append(out, "      "+StyleMuted.Render(truncate(s.Summary, sw)))
			}
		}
		if m := wfFailureMarker(&seg.Instance); m != "" {
			out = append(out, "  "+m)
		}
		if polls := renderCIPolls(seg.Instance.CIPolls); polls != "" {
			out = append(out, strings.Split(strings.Trim(polls, "\n"), "\n")...)
		}
		out = append(out, a.logEntryLines(seg.Logs)...)
	}
	return out
}

// historySegmentHeader renders the section header for one workflow instance: a
// state badge, the workflow id, and when it started.
func historySegmentHeader(in WorkflowInstanceItem) string {
	when := ""
	if !in.CreatedAt.IsZero() {
		when = StyleMuted.Render(" · " + in.CreatedAt.Format("01-02 15:04"))
	}
	return StyleMuted.Render("── ") + wfInstanceBadge(in.State, in.BlockedReason) + " " +
		StyleValueStrong.Render(valueOr(in.Workflow, "—")) + when + StyleMuted.Render(" ──")
}

// agentTaskLogLines renders the drill-down logs of the task selected in an
// agent's activity list.
func (a *App) agentTaskLogLines() []string {
	ag := a.model.agentsTab
	if ag == nil {
		return nil
	}
	return a.logEntryLines(ag.TaskLogs)
}

// logEntryLines expands per-task log entries into fully-wrapped, styled visual
// lines: messages with embedded newlines (the prompt, the multi-line agent
// conversation) are split, and long lines are wrapped to the box width, so the
// whole log is viewable by scrolling rather than truncated to one line.
func (a *App) logEntryLines(logs []LogEntry) []string {
	msgWidth := a.logMsgWidth()
	indent := strings.Repeat(" ", logPrefixWidth)

	var out []string
	for _, entry := range logs {
		ts := StyleMuted.Render(entry.Timestamp.Format("15:04:05"))
		level := levelStyle(entry.Level).Render(fmt.Sprintf("%-5s", entry.Level))
		wrapped := a.logMessageLines(entry.Message, msgWidth)
		if len(wrapped) == 0 {
			wrapped = []string{""}
		}
		for j, w := range wrapped {
			if j == 0 {
				out = append(out, fmt.Sprintf("%s %s %s", ts, level, w))
			} else {
				out = append(out, indent+w)
			}
		}
	}
	return out
}

// logMessageLines renders a log message to display lines at the given content
// width. Operational one-liners wrap directly. Multi-line messages go through
// the width-scoped cache: glamour-rendered markdown arrives there asynchronously
// (warmMarkdownCmd) because rendering it inline is what made log views slow to
// open (#175) — until the warmed lines land, markdown shows plain-wrapped.
// Multi-line messages glamour will never style (oversized or non-markdown) are
// plain-wrapped and cached eagerly so periodic refreshes stop re-wrapping them.
func (a *App) logMessageLines(msg string, width int) []string {
	if width < 1 {
		width = 1
	}
	if !strings.Contains(msg, "\n") {
		return wrapPlain(msg, width)
	}

	a.ensureLogCache(width)
	if lines, ok := a.logMDCache[msg]; ok {
		return lines
	}
	lines := wrapPlain(msg, width)
	if glamourEligible(msg) {
		// Don't cache: the warm-up replaces this with the styled render, and the
		// cache miss is what tells warmMarkdownCmd the message still needs work.
		return lines
	}
	a.logMDCache[msg] = lines
	return lines
}

// ensureLogCache resets the width-scoped log line caches when the wrap width
// changes (terminal resize) or on first use.
func (a *App) ensureLogCache(width int) {
	if a.logMDCache == nil || a.logMDWidth != width {
		a.logMDCache = make(map[string][]string)
		a.logMDPending = make(map[string]bool)
		a.logMDWidth = width
	}
}

// glamourEligible reports whether a message is worth styling with glamour:
// markdown-looking and small enough that rendering it is not the bottleneck.
func glamourEligible(msg string) bool {
	return len(msg) <= maxGlamourBytes && looksLikeMarkdown(msg)
}

// logMsgWidth is the content width log messages wrap to (the active log view's
// width minus the timestamp/level prefix column). Full-screen log views use the
// terminal width minus the box border; the workflow monitor's STEP LOGS panel
// uses the right-panel width so lines wrap inside the panel instead of being
// clipped by fitLine. Shared by the render paths and warmMarkdownCmd so warmed
// cache entries match render-time lookups.
func (a *App) logMsgWidth() int {
	w := a.model.width - 2 - logPrefixWidth
	if t := a.model.tasksTab; t != nil && t.View == TaskViewWorkflow && t.WorkflowShowLogs {
		_, rightW := a.wfMonitorPanelWidths()
		w = rightW - logPrefixWidth
	}
	if w < 20 {
		w = 20
	}
	return w
}

// warmMarkdownCmd returns a command that glamour-renders the given entries'
// markdown messages off the UI thread and delivers them as a mdWarmedMsg. It
// skips messages already cached or already in flight, and returns nil when
// nothing needs work — so handlers can call it on every data refresh cheaply.
func (a *App) warmMarkdownCmd(entries []LogEntry) tea.Cmd {
	width := a.logMsgWidth()
	a.ensureLogCache(width)
	var msgs []string
	for _, e := range entries {
		m := e.Message
		if !strings.Contains(m, "\n") || !glamourEligible(m) {
			continue
		}
		if _, ok := a.logMDCache[m]; ok {
			continue
		}
		if a.logMDPending[m] {
			continue
		}
		a.logMDPending[m] = true
		msgs = append(msgs, m)
	}
	if len(msgs) == 0 {
		return nil
	}
	return func() tea.Msg {
		// One renderer for the whole batch; each message falls back to its plain
		// wrap if glamour errors, so the merge always has lines to deliver.
		r, err := glamour.NewTermRenderer(glamour.WithAutoStyle(), glamour.WithWordWrap(width))
		rendered := make(map[string][]string, len(msgs))
		for _, m := range msgs {
			lines := wrapPlain(m, width)
			if err == nil {
				if out, rerr := r.Render(m); rerr == nil {
					lines = clampToWidth(strings.Split(strings.TrimRight(out, "\n"), "\n"), width)
				}
			}
			rendered[m] = lines
		}
		return mdWarmedMsg{width: width, rendered: rendered}
	}
}

// segmentLogs flattens the per-instance history segments into one entry list
// for the markdown warm-up.
func segmentLogs(segments []TaskHistorySegmentItem) []LogEntry {
	var out []LogEntry
	for _, seg := range segments {
		out = append(out, seg.Logs...)
	}
	return out
}

// warmOpenLogsCmd re-warms every loaded log entry. Used after a terminal resize,
// which drops the width-scoped cache: tail refreshes only warm newly-appended
// lines, so without this the already-loaded history would stay plain forever.
func (a *App) warmOpenLogsCmd() tea.Cmd {
	var entries []LogEntry
	if t := a.model.tasksTab; t != nil {
		entries = append(entries, t.Logs...)
		for _, seg := range t.InstanceHistory {
			entries = append(entries, seg.Logs...)
		}
		entries = append(entries, t.WorkflowLogs...)
	}
	if ag := a.model.agentsTab; ag != nil {
		entries = append(entries, ag.TaskLogs...)
	}
	if l := a.model.logsTab; l != nil {
		entries = append(entries, l.Logs...)
	}
	return a.warmMarkdownCmd(entries)
}

// looksLikeMarkdown is a cheap heuristic: only multi-line messages with at least
// one markdown marker (heading, list item, blockquote, code fence, table, or
// bold) are treated as markdown. Single-line operational logs stay plain.
func looksLikeMarkdown(s string) bool {
	if !strings.Contains(s, "\n") {
		return false
	}
	for _, ln := range strings.Split(s, "\n") {
		t := strings.TrimSpace(ln)
		switch {
		case strings.HasPrefix(t, "#"),
			strings.HasPrefix(t, "- "),
			strings.HasPrefix(t, "* "),
			strings.HasPrefix(t, "> "),
			strings.HasPrefix(t, "```"),
			strings.HasPrefix(t, "|"):
			return true
		}
		if strings.Contains(t, "**") {
			return true
		}
	}
	return false
}

// wrapPlain splits s on newlines and hard-wraps each line to width runes,
// expanding tabs so the output aligns in the fixed-width terminal.
func wrapPlain(s string, width int) []string {
	if width < 1 {
		width = 1
	}
	var out []string
	for _, raw := range strings.Split(s, "\n") {
		raw = strings.ReplaceAll(raw, "\t", "    ")
		if raw == "" {
			out = append(out, "")
			continue
		}
		r := []rune(raw)
		for len(r) > width {
			out = append(out, string(r[:width]))
			r = r[width:]
		}
		out = append(out, string(r))
	}
	return out
}

func (a *App) renderAgentsTab(height int) string {
	ag := a.model.agentsTab
	if ag == nil {
		return a.box("AGENTS", StyleMuted.Render("No agents yet")+"\n", height)
	}
	switch ag.View {
	case AgentViewDetail:
		return a.renderAgentDetail(ag, height)
	case AgentViewActivity:
		return a.renderAgentActivity(ag, height)
	case AgentViewTaskLogs:
		return a.renderAgentTaskLogs(ag, height)
	case AgentViewFiles:
		return a.renderAgentFiles(ag, height)
	case AgentViewFileContent:
		return a.renderAgentFileContent(ag, height)
	default:
		return a.renderAgentList(ag, height)
	}
}

// renderRunningTab renders the Running tab: one row per in-flight agent
// process, showing which task it is working on and whether it is still alive.
func (a *App) renderRunningTab(height int) string {
	rt := a.model.runningTab
	if rt == nil {
		return a.box("RUNNING", StyleMuted.Render("No running agents")+"\n", height)
	}
	return a.renderRunningList(rt, height)
}

func (a *App) renderRunningList(rt *RunningTab, height int) string {
	// A failed query is reported, not rendered as an empty list: "no agents
	// running" is a claim about the hive, and a query that timed out or hit a
	// locked database says nothing about it.
	if rt.LoadErr != nil {
		return a.box("RUNNING", StyleError.Render("Could not read the running agents: ")+rt.LoadErr.Error()+"\n", height)
	}
	if len(rt.Agents) == 0 {
		// Nothing is running — but workflows may still be waiting, and that is
		// exactly the state an operator needs to see. The waiting section is
		// still rendered; only the running section is empty.
		var b strings.Builder
		b.WriteString(StyleMuted.Render("No agents running right now — they appear here while a task is in flight."))
		b.WriteString("\n")
		// With no agents the cursor indexes the waiting rows directly.
		b.WriteString(a.renderWaitingSection(rt.Waiting, waitingRowsFor(height, 2), rt.SelectedIdx))
		return a.box("RUNNING", b.String(), height)
	}

	const (
		cursorW  = 2
		statusW  = 2
		agentW   = 16
		baseNumW = 10
		maxNumW  = 30 // cap so one long reference can't collapse TITLE
		modelW   = 14
		runnerW  = 8
		pidW     = 8
		elapsedW = 10
		cpuW     = 7
		memW     = 9
	)
	// The TASK column is sized to the widest reference actually on screen, the
	// way the Tasks tab does it: a routine occurrence id
	// ("<routine>@<RFC3339 instant>") is far longer than "ERP-42", and a fixed
	// width would cut the distinguishing part off. The room comes out of TITLE,
	// which is the more compressible of the two.
	numW := baseNumW
	for _, ag := range rt.Agents {
		if n := len([]rune(valueOr(ag.Number, "—"))); n > numW {
			numW = n
		}
	}
	if numW > maxNumW {
		numW = maxNumW
	}

	inner := a.model.width - 2
	titleW := inner - cursorW - statusW - agentW - numW - modelW - runnerW - pidW - elapsedW - cpuW - memW - 10
	if titleW < 12 {
		titleW = 12
	}

	var b strings.Builder
	header := pad("", cursorW) + " " + pad("", statusW) + " " + pad("AGENT", agentW) + " " +
		pad("TASK", numW) + " " + pad("TITLE", titleW) + " " + pad("MODEL", modelW) + " " +
		pad("RUNNER", runnerW) + " " + padLeft("PID", pidW) + " " + padLeft("ELAPSED", elapsedW) + " " +
		padLeft("CPU", cpuW) + " " + padLeft("MEM", memW)
	b.WriteString(StyleTableHeader.Render(header) + "\n")

	for i, ag := range rt.Agents {
		selected := i == rt.SelectedIdx
		cursor := "  "
		status := StyleSuccess.Render("●")
		if !ag.Alive {
			status = StyleError.Render("●")
		}
		// The status dot is its own narrow column: green means the process is
		// provably alive, red means the row says 'running' but the heartbeat
		// has gone stale. The dot carries the meaning, so it keeps its color
		// even on the selected row.
		status = pad(status, statusW)
		agent := pad(truncate(valueOr(ag.AgentID, "—"), agentW), agentW)
		num := pad(truncate(valueOr(ag.Number, "—"), numW), numW)
		title := pad(truncate(valueOr(ag.Title, "—"), titleW), titleW)
		model := pad(truncate(valueOr(ag.Model, "—"), modelW), modelW)
		runner := pad(truncate(valueOr(ag.Runner, "—"), runnerW), runnerW)
		pid := "—"
		if ag.PID > 0 {
			pid = strconv.Itoa(ag.PID)
		}
		pid = padLeft(pid, pidW)
		elapsed := padLeft(runningElapsed(ag.StartedAt), elapsedW)
		cpu, mem := a.runningResourceCells(ag.PID)
		cpu = padLeft(cpu, cpuW)
		mem = padLeft(mem, memW)

		if selected {
			cursor = StyleFocusedArrow.Render("▶") + " "
			agent = StyleSelectedRow.Render(agent)
			num = StyleSelectedRow.Render(num)
			title = StyleSelectedRow.Render(title)
			model = StyleSelectedRow.Render(model)
			runner = StyleSelectedRow.Render(runner)
			pid = StyleSelectedRow.Render(pid)
			elapsed = StyleSelectedRow.Render(elapsed)
			cpu = StyleSelectedRow.Render(cpu)
			mem = StyleSelectedRow.Render(mem)
		}
		b.WriteString(cursor + " " + status + " " + agent + " " + num + " " + title + " " +
			model + " " + runner + " " + pid + " " + elapsed + " " + cpu + " " + mem + "\n")
	}
	// Legend: the dot is the only thing that distinguishes a provably live
	// process from a row the database still calls 'running'.
	b.WriteString("\n" + StyleSuccess.Render("●") + StyleMuted.Render(" alive   ") +
		StyleError.Render("●") + StyleMuted.Render(" stale heartbeat — the row says running but the process is gone") +
		StyleMuted.Render("   CPU/MEM are the agent's whole tree"))

	// The waiting section gets whatever height the running section did not
	// use: the header row, one row per running process, the blank line and the
	// legend, plus the box's own borders.
	used := len(rt.Agents) + 4
	// The waiting section's cursor is the same cursor, offset past the agents.
	b.WriteString(a.renderWaitingSection(rt.Waiting, waitingRowsFor(height, used), rt.SelectedIdx-len(rt.Agents)))
	return a.box("RUNNING", b.String(), height)
}

// waitingRowsFor is how many waiting rows fit in the space left over.
//
// The box drops whatever does not fit, silently — so a waiting list that
// overflowed would simply vanish below the fold. That is the one failure this
// section must not have: a workflow parked on an approval for two days is
// invisible in every other view.
//
// The space taken is: the box's two borders, the "used" rows the caller
// already spent, the section's own header, and a row for the "and N more"
// line. That last one is only reserved when the list is actually long enough
// to need it, so nothing is wasted on a short list.
func waitingRowsFor(height, used int) int {
	// height covers the box's two borders; used is what the caller already
	// spent; +1 is the section header.
	room := height - 2 - used - 1
	if room < 1 {
		return 0
	}
	// Keep a row for the "and N more" line, but only if the list is actually
	// long enough to need one.
	if room > 1 {
		return room - 1
	}
	return room
}

// renderWaitingSection renders the workflows the hive is holding but cannot
// advance: instances parked on an approval, a CI run, a blocker issue, or the
// debris of a run that died.
//
// They are shown below the running processes because they are a different kind
// of thing: a running row is a process doing work now, and a waiting row is a
// workflow that will do work once something it needs arrives. Both are work
// the hive holds, and an operator looking at the tab wants to see the second
// kind as much as the first — a task parked on an approval for two days is
// invisible in every other view.
//
// The rows are ordered so the ones a person can act on come first: a workflow
// waiting on a human, a CI run or a blocker is waiting for something, while an
// interrupted instance is the debris of a run that died and needs a decision,
// not a wait.
//
// maxRows bounds how many are drawn, and cursor is the index of the row under
// the selection (negative when the cursor is in the running section). The
// window scrolls to keep the selected row visible rather than cutting off the
// tail: the box silently drops whatever does not fit, so a row that overflowed
// simply vanished below the fold — the exact failure this section exists to
// prevent.
func (a *App) renderWaitingSection(waiting []WaitingInstance, maxRows, cursor int) string {
	if len(waiting) == 0 {
		return ""
	}

	ordered := waitingOrder(waiting)
	shown, above, below, base := waitingWindow(ordered, maxRows, cursor)

	var b strings.Builder
	b.WriteString("\n")
	b.WriteString(StyleTableHeader.Render(fmt.Sprintf("WAITING (%d) — workflows the hive holds but cannot advance", len(ordered))) + "\n")
	if above > 0 {
		b.WriteString(StyleMuted.Render(fmt.Sprintf("  … %d earlier", above)) + "\n")
	}
	for i, w := range shown {
		b.WriteString(a.renderWaitingRow(w, base+i == cursor))
	}
	if below > 0 {
		// The rows are ordered so the ones a person can act on come first, so
		// what is cut off below is the tail — the debris of runs that died. Say
		// that rather than "the oldest", which would describe an order this
		// list does not use.
		b.WriteString(StyleMuted.Render(fmt.Sprintf("  … and %d more (mostly runs that died — the ones you can act on are listed first)", below)) + "\n")
	}
	return b.String()
}

// waitingWindow picks the slice of waiting rows to draw and counts what is
// hidden on either side.
//
// base is the index, within ordered, of the first row drawn, so the caller can
// tell which drawn row the cursor is on. The caller's budget already reserves
// one row for a single "and N more" line; when the list is scrolled so that
// something is hidden on both sides, one row is given back so the two lines
// fit rather than the box clipping the last visible row.
func waitingWindow(ordered []WaitingInstance, maxRows, cursor int) (shown []WaitingInstance, above, below, base int) {
	if maxRows <= 0 || len(ordered) <= maxRows {
		return ordered, 0, 0, 0
	}
	if cursor >= maxRows {
		base = cursor - maxRows + 1
	}
	end := base + maxRows
	if end > len(ordered) {
		end = len(ordered)
		base = end - maxRows
		if base < 0 {
			base = 0
		}
	}
	above = base
	below = len(ordered) - end
	if above > 0 && below > 0 && end-base > 1 {
		// Both "… and more" lines will be drawn, and the budget only reserved
		// one. Give a row back on the side away from the cursor, so the shrink
		// never scrolls the selected row out of view.
		if cursor < end-1 {
			end--
		} else {
			base++
		}
		above = base
		below = len(ordered) - end
	}
	return ordered[base:end], above, below, base
}

// waitingRank orders the waiting rows by what a person can do about them: a
// workflow blocked on a human, a CI run or a blocker issue is waiting for
// something; an interrupted instance is over and needs a decision; a running
// one has an agent on it right now.
func waitingRank(w WaitingInstance) int {
	switch w.WaitReason {
	case string(state.ReasonApproval):
		return 0
	case string(state.ReasonCI):
		return 1
	case string(state.ReasonDependency):
		return 2
	case string(state.ReasonInterrupted):
		return 4
	case string(state.ReasonRetryBackoff):
		return 3
	default:
		return 5
	}
}

// renderWaitingRow renders one waiting workflow, with the selection cursor
// when it is the row under the cursor.
func (a *App) renderWaitingRow(w WaitingInstance, selected bool) string {
	const (
		cursorW = 2
		stateW  = 15
		wfW     = 16
		taskW   = 10
		titleW  = 40
		agentW  = 12
		reasonW = 14
		ageW    = 9
	)

	inner := a.model.width - 2
	// The title is the most compressible column: a truncated title is still
	// readable, while a truncated workflow name is not.
	tw := titleW
	if room := inner - cursorW - stateW - wfW - taskW - agentW - reasonW - ageW - 10; room < tw {
		tw = room
	}
	if tw < 12 {
		tw = 12
	}

	state := waitingStateLabel(w)
	wf := pad(truncate(valueOr(w.WorkflowID, "—"), wfW), wfW)
	task := pad(truncate(valueOr(w.CellID, "—"), taskW), taskW)
	title := pad(truncate(valueOr(w.Title, "—"), tw), tw)
	agent := pad(truncate(valueOr(w.AgentID, "—"), agentW), agentW)
	reason := pad(truncate(waitingReasonLabel(w), reasonW), reasonW)
	age := padLeft(waitingAge(w.Age), ageW)

	marker := pad("", cursorW)
	if selected {
		// The state cell keeps its own colour, the way the running rows keep
		// their status dot: the icon and its colour are the meaning, and a
		// nested style on top of an already-coloured cell would reset it.
		marker = StyleFocusedArrow.Render("▶") + " "
		wf = StyleSelectedRow.Render(wf)
		task = StyleSelectedRow.Render(task)
		title = StyleSelectedRow.Render(title)
		agent = StyleSelectedRow.Render(agent)
		reason = StyleSelectedRow.Render(reason)
		age = StyleSelectedRow.Render(age)
	}
	return marker + " " + pad(state, stateW) + " " + wf + " " + task + " " + title + " " +
		agent + " " + reason + " " + age + "\n"
}

// waitingStateLabel names the instance's state in a word, so the row says what
// the instance is doing rather than repeating the raw state.
func waitingStateLabel(w WaitingInstance) string {
	switch {
	case w.WaitReason == string(state.ReasonApproval):
		return StyleWarning.Render("⏸ approval")
	case w.WaitReason == string(state.ReasonCI):
		return StyleWarning.Render("⏸ ci")
	case w.WaitReason == string(state.ReasonDependency):
		return StyleWarning.Render("⏸ dependency")
	case w.WaitReason == string(state.ReasonInterrupted):
		return StyleError.Render("✗ interrupted")
	case w.WaitReason == string(state.ReasonRetryBackoff):
		return StyleWarning.Render("↻ retry")
	case w.State == "running" || w.State == "queued":
		return StyleSuccess.Render("▶ " + w.State)
	case w.State == "interrupted":
		return StyleError.Render("✗ interrupted")
	default:
		return StyleMuted.Render(w.State)
	}
}

// waitingReasonLabel names what the instance is waiting on, in the words an
// operator would use for it.
func waitingReasonLabel(w WaitingInstance) string {
	switch w.WaitReason {
	case string(state.ReasonApproval):
		return "human approval"
	case string(state.ReasonCI):
		return "CI run"
	case string(state.ReasonDependency):
		return "blocker issue"
	case string(state.ReasonInterrupted):
		return "run died"
	case string(state.ReasonRetryBackoff):
		return "retry backoff"
	default:
		if w.StepID != "" {
			return "step " + w.StepID
		}
		return "—"
	}
}

// waitingAge renders how long an instance has been waiting.
func waitingAge(age time.Duration) string {
	if age <= 0 {
		return "—"
	}
	if age < time.Minute {
		return fmt.Sprintf("%ds", int(age.Seconds()))
	}
	if age < time.Hour {
		return fmt.Sprintf("%dm%02ds", int(age.Minutes()), int(age.Seconds())%60)
	}
	if age < 24*time.Hour {
		return fmt.Sprintf("%dh%02dm", int(age.Hours()), int(age.Minutes())%60)
	}
	return fmt.Sprintf("%dd%02dh", int(age.Hours())/24, int(age.Hours())%24)
}

// runningElapsed renders how long a process has been running, or "—" when the
// start time is unknown.
func runningElapsed(started *time.Time) string {
	if started == nil {
		return "—"
	}
	d := time.Since(*started)
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func (a *App) renderAgentList(ag *AgentsTab, height int) string {
	if len(ag.Agents) == 0 {
		return a.box("AGENTS", StyleMuted.Render("No agents yet — they appear after running at least one task.")+"\n", height)
	}

	const (
		cursorW    = 2
		workersW   = 8
		statusW    = 11
		completedW = 11
		avgW       = 10
		successW   = 8
		costW      = 10
	)
	inner := a.model.width - 2
	agentW := inner - cursorW - workersW - statusW - completedW - avgW - successW - costW - 12
	if agentW < 12 {
		agentW = 12
	}

	var b strings.Builder
	header := pad("", cursorW) + " " + pad("AGENT", agentW) + "    " + padLeft("WORKERS", workersW) + " " + pad("STATUS", statusW) + "  " + padLeft("COMPLETED", completedW) + "" + padLeft("AVG", avgW) + "  " + padLeft("SUCCESS", successW) + "  " + padLeft("COST", costW)
	b.WriteString(StyleTableHeader.Render(header) + "\n")
	for i, agent := range ag.Agents {
		selected := i == ag.SelectedIdx
		cursor := "  "
		name := pad(truncate(valueOr(agent.ID, "—"), agentW), agentW)
		workers := fmt.Sprintf("%d/%d", agent.RunningCount, agent.MaxWorkers)
		if agent.MaxWorkers > 0 {
			if agent.RunningCount >= agent.MaxWorkers {
				workers = StyleWarning.Render(workers)
			} else if agent.RunningCount > 0 {
				workers = StyleSuccess.Render(workers)
			} else {
				workers = StyleMuted.Render(workers)
			}
		}
		status := pad(agentStatusText(agent.Status), statusW)
		completed := padLeft(fmt.Sprintf("%d", agent.CompletedCount), completedW)
		avg := padLeft(fmt.Sprintf("%.1fs", float64(agent.AvgDurationMs)/1000), avgW)
		success := padLeft(successRateStyled(agent.SuccessRate), successW)
		cost := "—"
		if agent.TotalCostUSD > 0 {
			cost = format.USD(agent.TotalCostUSD)
		}
		cost = padLeft(cost, costW)
		if selected {
			cursor = StyleFocusedArrow.Render("▶") + " "
			name = StyleSelectedRow.Render(name)
			workers = StyleSelectedRow.Render(workers)
			status = StyleSelectedRow.Render(status)
			completed = StyleSelectedRow.Render(completed)
			avg = StyleSelectedRow.Render(avg)
			success = StyleSelectedRow.Render(success)
			cost = StyleSelectedRow.Render(cost)
		}
		b.WriteString(cursor + " " + name + "    " + padLeft(workers, workersW) + " " + status + "  " + completed + avg + "  " + success + "  " + padLeft(cost, costW) + "\n")
	}
	return a.box("AGENTS", b.String(), height)
}

func (a *App) renderAgentDetail(ag *AgentsTab, height int) string {
	d := ag.Detail
	if d == nil {
		return a.box("AGENT DETAILS", StyleMuted.Render("No details")+"\n", height)
	}

	lastEnded := "—"
	if d.LastTaskEndedAt != nil {
		lastEnded = d.LastTaskEndedAt.Format("2006-01-02 15:04:05")
	}
	completed := d.CompletedCount
	// Derive succeeded/failed from the success rate (best-effort from aggregates).
	succeeded := int(float64(completed)*d.SuccessRate + 0.5)
	failed := completed - succeeded
	if failed < 0 {
		failed = 0
	}

	var b strings.Builder
	row := func(k, v string) {
		b.WriteString("  " + StyleLabel.Render(pad(k+":", 16)) + " " + v + "\n")
	}
	row("Agent", StyleValueStrong.Render(d.ID))
	if d.Description != "" {
		row("Description", d.Description)
	}
	row("Status", agentStatusText(d.Status))

	busy := d.RunningCount
	avail := d.MaxWorkers - busy
	if avail < 0 {
		avail = 0
	}
	row("Workers", fmt.Sprintf("%d/%d busy  (%d available)", busy, d.MaxWorkers, avail))

	running := "0"
	if d.RunningCount > 0 {
		running = StyleWarning.Render(fmt.Sprintf("%d ⟳", d.RunningCount))
	}
	row("Running now", running)
	row("Current task", valueOr(d.CurrentTask, "—"))

	if d.RunnerType != "" {
		row("Runner", d.RunnerType)
	}
	if d.Model != "" {
		row("Model", d.Model)
	}
	if d.SoulFile != "" {
		row("Soul file", d.SoulFile)
	}
	if len(d.Skills) > 0 {
		row("Skills", strings.Join(d.Skills, ", "))
	}
	// Related-files hint: how many files (soul + skills) can be inspected, and
	// the key that opens the navigable list.
	if nFiles := len(a.buildAgentFiles(d)); nFiles > 0 {
		hint := fmt.Sprintf("%d file(s) — press %s to browse", nFiles, StyleAccent.Render("f"))
		row("Related files", StyleMuted.Render(hint))
	}
	if d.SourceName != "" || d.SourceEmail != "" {
		id := d.SourceName
		if d.SourceEmail != "" {
			if id != "" {
				id += " <" + d.SourceEmail + ">"
			} else {
				id = d.SourceEmail
			}
		}
		row("Git identity", id)
	}
	if d.PID > 0 {
		row("PID", fmt.Sprintf("%d", d.PID))
		hb := "—"
		if d.HeartbeatAt != nil {
			ago := time.Since(*d.HeartbeatAt).Round(time.Second)
			hb = fmt.Sprintf("%s ago", ago)
		}
		row("Heartbeat", hb)
	}

	b.WriteString("\n")
	row("Completed", StyleSuccess.Render(fmt.Sprintf("%d", completed)))
	row("Succeeded", StyleSuccess.Render(fmt.Sprintf("%d ✓", succeeded)))
	row("Failed", StyleError.Render(fmt.Sprintf("%d ✗", failed)))
	row("Success rate", successRateStyled(d.SuccessRate))
	row("Queued", fmt.Sprintf("%d", d.QueuedCount))
	b.WriteString("\n")
	row("Avg duration", fmt.Sprintf("%.1fs", float64(d.AvgDurationMs)/1000))
	row("Last task", lastEnded)
	if d.TotalTokens > 0 || d.TotalCostUSD > 0 {
		b.WriteString("\n")
		if d.TotalTokens > 0 {
			row("Total tokens", format.Tokens(d.TotalTokens))
		}
		if d.TotalCostUSD > 0 {
			row("Total cost", format.USD(d.TotalCostUSD))
		}
	}
	return a.box("AGENT DETAILS — "+d.ID, b.String(), height)
}

// buildAgentFiles returns the files related to an agent — its soul prompt and
// each configured skill — with paths resolved relative to the working directory
// (where the dashboard runs, the same root the dispatcher reads them from).
// Files that cannot be found are kept in the list and flagged Missing so the
// user sees a misconfiguration rather than a silently shorter list.
func (a *App) buildAgentFiles(d *AgentStatus) []AgentFileItem {
	if d == nil {
		return nil
	}
	var files []AgentFileItem
	if d.SoulFile != "" {
		files = append(files, AgentFileItem{
			Kind:    "soul",
			Name:    filepath.Base(d.SoulFile),
			Path:    d.SoulFile,
			Missing: !fileExists(d.SoulFile),
		})
	}
	for _, skill := range d.Skills {
		// Shared resolver: this panel, `apiary validate` and the daemon's
		// startup warning must agree on where a skill is looked for.
		res := skills.Resolve("", skill)
		path := res.Path
		if path == "" {
			path = skills.PrimaryPath("", skill)
		}
		files = append(files, AgentFileItem{
			Kind:    "skill",
			Name:    skill,
			Path:    path,
			Missing: !res.Found(),
		})
	}
	return files
}

// fileExists reports whether path names a readable regular file.
func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// openSelectedAgentFile reads the file under the cursor in the Files list into
// the model and switches to the content viewer. Read errors are stored on the
// model (FileErr) and rendered in place rather than aborting the view switch.
func (a *App) openSelectedAgentFile() {
	ag := a.model.agentsTab
	if ag == nil || ag.FilesIdx < 0 || ag.FilesIdx >= len(ag.Files) {
		return
	}
	f := ag.Files[ag.FilesIdx]
	ag.FileName = f.Name
	ag.FilePath = f.Path
	ag.FileContent = ""
	ag.FileErr = ""
	ag.FileScroll = 0
	ag.FileRaw = false
	ag.invalidateFileLines()
	data, err := os.ReadFile(f.Path)
	if err != nil {
		ag.FileErr = err.Error()
	} else {
		ag.FileContent = string(data)
	}
	ag.View = AgentViewFileContent
}

// invalidateFileLines drops the memoized display lines so the next
// agentFileLines call re-renders (after a toggle, resize, or file change).
func (ag *AgentsTab) invalidateFileLines() {
	ag.fileLines = nil
	ag.fileLinesValid = false
}

// isMarkdownFile reports whether path looks like a markdown document by extension.
func isMarkdownFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".markdown", ".mdown", ".mkd":
		return true
	default:
		return false
	}
}

// agentFileLines returns the open file's display lines wrapped to the box inner
// width. Markdown files are rendered with glamour unless raw mode is on; other
// files (or a render failure) fall back to plain wrapping. The result is
// memoized per (width, raw mode) so glamour runs once, not on every keystroke.
func (a *App) agentFileLines() []string {
	ag := a.model.agentsTab
	if ag == nil {
		return nil
	}
	inner := a.model.width - 2
	if inner < 1 {
		inner = 1
	}
	if ag.fileLinesValid && ag.fileLinesWidth == inner && ag.fileLinesRaw == ag.FileRaw {
		return ag.fileLines
	}

	content := sanitizeForTUI(ag.FileContent)
	var lines []string
	if !ag.FileRaw && isMarkdownFile(ag.FilePath) {
		if rendered, err := renderMarkdown(content, inner); err == nil {
			// glamour emits its own wrapping + a trailing blank line; trim it and
			// hard-wrap any over-long line so the box border stays aligned.
			lines = clampToWidth(strings.Split(strings.TrimRight(rendered, "\n"), "\n"), inner)
		}
	}
	if lines == nil {
		lines = wrapPlain(content, inner)
	}

	ag.fileLines = lines
	ag.fileLinesWidth = inner
	ag.fileLinesRaw = ag.FileRaw
	ag.fileLinesValid = true
	return lines
}

// markdownStyle is the glamour style every markdown render uses, resolved once
// by resolveMarkdownStyle before the program starts. See that function for why
// it is not glamour.WithAutoStyle(). It defaults to the unstyled variant so a
// caller that never resolves it renders plain text rather than blocking.
var markdownStyle = styles.NoTTYStyle

// resolveMarkdownStyle picks the glamour style from the terminal background,
// once, while stdin still belongs to us.
//
// glamour.WithAutoStyle() asks the terminal for its background colour and then
// blocks up to five seconds reading the reply. Once bubbletea is running its own
// input loop owns stdin and swallows that reply, so the query always waits out
// its full timeout — on the UI thread that freezes the entire dashboard, and on
// a warm-up goroutine it stalls the render it was computing. Asking before
// tea.Program starts costs one fast round trip and every render after it is
// pure computation.
func resolveMarkdownStyle() {
	if !term.IsTerminal(int(os.Stdout.Fd())) {
		markdownStyle = styles.NoTTYStyle
		return
	}
	if lipgloss.HasDarkBackground() {
		markdownStyle = styles.DarkStyle
		return
	}
	markdownStyle = styles.LightStyle
}

// renderMarkdown renders markdown to ANSI-styled terminal text wrapped to width,
// in the style resolved for this terminal at startup.
func renderMarkdown(src string, width int) (string, error) {
	r, err := glamour.NewTermRenderer(
		glamour.WithStandardStyle(markdownStyle),
		glamour.WithWordWrap(width),
	)
	if err != nil {
		return "", err
	}
	return r.Render(src)
}

// clampToWidth hard-wraps any line whose visible width exceeds w, splitting on
// runes while preserving ANSI styling so colored markdown never overflows the
// box border. Lines already within width pass through untouched.
func clampToWidth(lines []string, w int) []string {
	if w < 1 {
		w = 1
	}
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		if lipgloss.Width(ln) <= w {
			out = append(out, ln)
			continue
		}
		for lipgloss.Width(ln) > w {
			out = append(out, ansi.Truncate(ln, w, ""))
			ln = ansi.TruncateLeft(ln, w, "")
		}
		out = append(out, ln)
	}
	return out
}

func (a *App) renderAgentFiles(ag *AgentsTab, height int) string {
	name := "—"
	if ag.Detail != nil {
		name = ag.Detail.ID
	}
	if len(ag.Files) == 0 {
		return a.box("AGENT FILES — "+name, StyleMuted.Render("No soul or skill files configured for this agent.")+"\n", height)
	}

	const (
		cursorW = 2
		kindW   = 6
	)
	inner := a.model.width - 2
	nameW := inner - cursorW - kindW - 4
	if nameW < 10 {
		nameW = 10
	}

	var b strings.Builder
	for i, f := range ag.Files {
		selected := i == ag.FilesIdx
		kind := pad(f.Kind, kindW)
		label := f.Name
		if f.Missing {
			label += "  " + StyleError.Render("(missing)")
		}
		label = pad(truncate(label, nameW), nameW)
		path := StyleMuted.Render(f.Path)
		cursor := "  "
		if selected {
			cursor = StyleFocusedArrow.Render("▶") + " "
			kind = StyleSelectedRow.Render(kind)
			label = StyleSelectedRow.Render(label)
		} else {
			kind = StyleAccent.Render(kind)
		}
		b.WriteString(cursor + " " + kind + "  " + label + "  " + path + "\n")
	}
	return a.box("AGENT FILES — "+name, b.String(), height)
}

func (a *App) renderAgentFileContent(ag *AgentsTab, height int) string {
	title := "FILE — " + valueOr(ag.FileName, ag.FilePath)
	if ag.FileRaw && isMarkdownFile(ag.FilePath) {
		title += " (raw)"
	}
	if ag.FileErr != "" {
		body := StyleError.Render("Could not read "+ag.FilePath+":") + "\n" + StyleMuted.Render(ag.FileErr) + "\n"
		return a.box(title, body, height)
	}

	lines := a.agentFileLines()
	if len(lines) == 0 {
		return a.box(title, StyleMuted.Render("(empty file)")+"\n", height)
	}

	rows := height - 2 // top + bottom borders
	if rows < 1 {
		rows = 1
	}
	start := clampScroll(ag.FileScroll, len(lines))
	end := start + rows
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	for i := start; i < end; i++ {
		b.WriteString(lines[i] + "\n")
	}
	return a.box(title, b.String(), height)
}

func (a *App) renderAgentActivity(ag *AgentsTab, height int) string {
	name := "—"
	if ag.Detail != nil {
		name = ag.Detail.ID
	} else if id, ok := a.selectedAgentID(); ok {
		name = id
	}
	if len(ag.Activity) == 0 {
		return a.box("AGENT ACTIVITY — "+name, StyleMuted.Render("No tasks recorded for this agent yet.")+"\n", height)
	}

	const (
		cursorW = 2
		numW    = 10
		statusW = 8
		durW    = 8
		whenW   = 11
	)
	inner := a.model.width - 2
	titleW := inner - cursorW - numW - statusW - durW - whenW - 5
	if titleW < 10 {
		titleW = 10
	}

	var b strings.Builder
	header := pad("", cursorW) + " " + pad("#", numW) + " " + pad("TASK", titleW) + " " + pad("STATUS", statusW) + " " + pad("DURATION", durW) + " " + "WHEN"
	b.WriteString(StyleTableHeader.Render(header) + "\n")

	rows := height - 3 // borders + header
	if rows < 1 {
		rows = 1
	}
	// Window the list so the cursor row stays visible.
	start := ag.ActivityIdx - rows/2
	if start > len(ag.Activity)-rows {
		start = len(ag.Activity) - rows
	}
	if start < 0 {
		start = 0
	}
	end := start + rows
	if end > len(ag.Activity) {
		end = len(ag.Activity)
	}
	for i := start; i < end; i++ {
		it := ag.Activity[i]
		selected := i == ag.ActivityIdx
		num := pad(truncate(valueOr(it.Number, "—"), numW), numW)
		title := pad(truncate(valueOr(it.Title, it.TaskID), titleW), titleW)
		status := taskStatusBadge(it.Status)
		dur := "—"
		if it.Duration > 0 {
			dur = it.Duration.Round(time.Second).String()
		}
		durStr := pad(dur, durW)
		when := taskWhen(it)
		cursor := "  "
		if selected {
			cursor = StyleFocusedArrow.Render("▶") + " "
			num = StyleSelectedRow.Render(num)
			title = StyleSelectedRow.Render(title)
			status = StyleSelectedRow.Render(status)
			durStr = StyleSelectedRow.Render(durStr)
			when = StyleSelectedRow.Render(when)
		} else {
			num = StyleAccent.Render(num)
			when = StyleMuted.Render(when)
		}
		b.WriteString(cursor + " " + num + " " + title + " " + status + " " + durStr + " " + when + "\n")
	}
	return a.box("AGENT ACTIVITY — "+name, b.String(), height)
}

// renderAgentTaskLogs shows the per-task logs of the task drilled into from an
// agent's activity list — the same view the Tasks tab offers.
func (a *App) renderAgentTaskLogs(ag *AgentsTab, height int) string {
	title := "TASK LOGS — " + valueOr(ag.LogsTaskID, "")
	if ag.LogsTask != nil {
		title = taskDetailLabel(ag.LogsTask)
	}
	if len(ag.TaskLogs) == 0 {
		body := StyleMuted.Render("No logs recorded for this task.")
		if a.model.loading {
			body = a.loadingLine("Loading logs…")
		}
		return a.box(title, body+"\n", height)
	}

	lines := a.agentTaskLogLines()
	rows := height - 2 // top + bottom borders
	if rows < 1 {
		rows = 1
	}
	// Follow mode: keep the viewport pinned to the tail; scrolling down to the
	// last page re-engages it (matching the G/end semantics).
	maxStart := pinToTail(len(lines), rows)
	if ag.TaskLogIdx >= maxStart {
		ag.TaskLogFollow = true
	}
	if ag.TaskLogFollow {
		ag.TaskLogIdx = maxStart
	}
	start := clampScroll(ag.TaskLogIdx, len(lines))
	end := start + rows
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	for i := start; i < end; i++ {
		b.WriteString(lines[i] + "\n")
	}
	return a.box(title, b.String(), height)
}

// agentStatusText returns a readable label for an agent status.
func agentStatusText(s string) string {
	switch s {
	case "active":
		return StyleSuccess.Render("running")
	case "stale":
		return StyleWarning.Render("stale")
	case "zombie":
		return StyleError.Render("zombie")
	case "error":
		return StyleError.Render("error")
	case "idle":
		return StyleMuted.Render("idle")
	default:
		return valueOr(s, "—")
	}
}

// successRateStyled colors a success rate: green high, yellow mid, red low.
func successRateStyled(rate float64) string {
	txt := fmt.Sprintf("%.0f%%", rate*100)
	switch {
	case rate >= 0.9:
		return StyleSuccess.Render(txt)
	case rate >= 0.6:
		return StyleWarning.Render(txt)
	default:
		return StyleError.Render(txt)
	}
}

func (a *App) renderLogsTab(height int) string {
	l := a.model.logsTab
	if l == nil || len(l.Logs) == 0 {
		body := StyleMuted.Render("No logs yet")
		if a.model.loading {
			body = a.loadingLine("Loading logs…")
		}
		return a.box("LOGS", body+"\n", height)
	}

	lines := a.logVisualLines()

	rows := height - 2 // top + bottom borders
	if rows < 1 {
		rows = 1
	}
	// Follow mode: keep the viewport pinned to the tail; scrolling down to the
	// last page re-engages it (matching the end-key semantics).
	maxStart := pinToTail(len(lines), rows)
	if l.Scrolled >= maxStart {
		l.Follow = true
	}
	if l.Follow {
		l.Scrolled = maxStart
	}
	start := l.Scrolled
	if start > len(lines)-1 {
		start = len(lines) - 1
	}
	if start < 0 {
		start = 0
	}
	end := start + rows
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	for i := start; i < end; i++ {
		b.WriteString(lines[i] + "\n")
	}
	return a.box("LOGS", b.String(), height)
}

// logVisualLines renders the service logs into display lines. When Wrap is on,
// long messages break across lines; otherwise each entry is a single line that
// can be scrolled horizontally via HScroll.
func (a *App) logVisualLines() []string {
	l := a.model.logsTab
	const prefixWidth = 15 // "15:04:05" + space + 5-char level + space
	indent := strings.Repeat(" ", prefixWidth)
	msgWidth := a.model.width - 2 - prefixWidth // inner minus prefix
	if msgWidth < 10 {
		msgWidth = 10
	}

	var out []string
	for _, entry := range l.Logs {
		ts := StyleMuted.Render(entry.Timestamp.Format("15:04:05"))
		level := levelStyle(entry.Level).Render(fmt.Sprintf("%-5s", entry.Level))
		msg := entry.Message

		if l.Wrap {
			wrapped := a.logMessageLines(msg, msgWidth)
			if len(wrapped) == 0 {
				wrapped = []string{""}
			}
			for j, w := range wrapped {
				if j == 0 {
					out = append(out, fmt.Sprintf("%s %s %s", ts, level, w))
				} else {
					out = append(out, indent+w)
				}
			}
		} else {
			// Single line; scroll the message horizontally by HScroll columns.
			flat := strings.ReplaceAll(strings.ReplaceAll(msg, "\t", "    "), "\n", " ")
			out = append(out, fmt.Sprintf("%s %s %s", ts, level, hScroll(flat, l.HScroll)))
		}
	}
	return out
}

// hScroll drops the first n runes of s (horizontal scroll for plain text).
func hScroll(s string, n int) string {
	if n <= 0 {
		return s
	}
	r := []rune(s)
	if n >= len(r) {
		return ""
	}
	return string(r[n:])
}

func (a *App) renderFooter() string {
	if a == nil || a.model == nil {
		return ""
	}
	updated := "—"
	if !a.model.lastRefresh.IsZero() {
		updated = time.Since(a.model.lastRefresh).Round(time.Second).String() + " ago"
	}
	var seg []string
	for _, f := range a.footerKeys() {
		seg = append(seg, StyleFooterKey.Render(" "+f.k+" ")+" "+StyleFooterLbl.Render(f.d))
	}
	left := strings.Join(seg, StyleFooterDim.Render("  "))
	right := StyleFooterDim.Render(a.footerStatus(updated))

	gap := a.model.width - lipgloss.Width(left) - lipgloss.Width(right) - 1
	if gap < 1 {
		// The right side carries what the operator has to act on — a pending
		// question, the approval count, how fresh the data is — while the left
		// only says what the keys do. On a cramped line the hints give way, not
		// the alert: clip them at the boundary and keep the status whole.
		avail := a.model.width - lipgloss.Width(right) - 2
		if avail < 0 {
			avail = 0
		}
		left = ansi.Truncate(left, avail, "…")
		gap = 1
	}
	line := " " + left + strings.Repeat(" ", gap) + right
	footer := fitLine(line, a.model.width)
	// The update notice is a second line rather than another segment on this
	// one: it is not a hint, and squeezing it in here would mean clipping either
	// it or the status the operator has to act on. View measures the footer with
	// lipgloss.Height, so a second line costs the content a row and nothing else.
	if notice := a.renderUpdateNotice(); notice != "" {
		footer += "\n" + notice
	}
	return footer
}

// fkey is one key/label pair shown in the footer.
type fkey struct{ k, d string }

// footerKeys returns the navigation hints for the current tab + sub-view.
func (a *App) footerKeys() []fkey {
	switch a.model.ActiveTab() {
	case "Tasks":
		if t := a.model.tasksTab; t != nil {
			switch t.View {
			case TaskViewDetail:
				return []fkey{{"esc", "back"}, {"↑/↓", "scroll"}, {"l", "logs"}, {"o", "open"}, {"p", "open PR"}, {"t", "transcript"}, {"R", "restart"}, {"C", "clear"}, {"r", "reload"}, {"q", "quit"}}
			case TaskViewLogs:
				return []fkey{{"esc", "back"}, {"d", "details"}, {"↑/↓", "scroll"}, {"o", "open"}, {"p", "open PR"}, {"t", "transcript"}, {"C", "clear"}, {"q", "quit"}}
			case TaskViewTranscript:
				label := "raw"
				if t.TranscriptRaw {
					label = "rendered"
				}
				return []fkey{{"esc", "back"}, {"↑/↓", "scroll"}, {"end", "follow"}, {"t", label}, {"r", "reload"}, {"q", "quit"}}
			case TaskViewWorkflow:
				if t.WorkflowShowLogs {
					return []fkey{{"esc", "back"}, {"↑/↓", "scroll"}, {"o", "open"}, {"p", "open PR"}, {"-/+", "split"}, {"q", "quit"}}
				}
				keys := []fkey{{"↑/↓", "step"}, {"enter/l", "logs"}, {"o", "open"}, {"p", "open PR"}, {"t", "transcript"}}
				if len(t.WorkflowInstances) > 1 {
					keys = append(keys, fkey{"[ ]", "workflow"})
				}
				return append(keys, fkey{"-/+", "split"}, fkey{"r", "refresh"}, fkey{"X", "stop"}, fkey{"R", "restart"}, fkey{"esc", "back"}, fkey{"q", "quit"})
			}
			if t.FilterActive {
				return []fkey{{"type", "filter"}, {"enter", "apply"}, {"esc", "cancel"}}
			}
			if a.model.statusPickerActive {
				return []fkey{{"↑/↓", "status"}, {"enter", "filter"}, {"esc", "cancel"}}
			}
		}
		return []fkey{{"↑/↓", "select"}, {"enter", "workflow"}, {"/", "filter"}, {"F", "status"}, {"T", "tickets-only"}, {"A", "approvals"}, {"s", "sort"}, {"S", "sort by"}, {"d", "details"}, {"o", "open"}, {"p", "open PR"}, {"t", "transcript"}, {"R", "restart"}, {"W", "run wf"}, {"C", "clear"}, {"D", "delete"}, {"tab", "switch"}, {"q", "quit"}}
	case "Workflows":
		if wt := a.model.workflowsTab; wt != nil && wt.Focus == WorkflowsViewSteps {
			return []fkey{{"↑/↓", "step"}, {"esc/←", "back"}, {"w", "window"}, {"H", "help"}, {"tab", "next tab"}, {"q", "quit"}}
		}
		return []fkey{{"↑/↓", "workflow"}, {"enter/→", "steps"}, {"W", "run now"}, {"w", "window"}, {"H", "help"}, {"tab", "next tab"}, {"q", "quit"}}
	case "Running":
		return []fkey{{"↑/↓", "select"}, {"enter", "workflow"}, {"o", "open"}, {"tab", "switch"}, {"r", "refresh"}, {"q", "quit"}}
	case "Agents":
		if ag := a.model.agentsTab; ag != nil {
			switch ag.View {
			case AgentViewDetail:
				return []fkey{{"esc", "back"}, {"f", "files"}, {"l", "activity"}, {"m", "model"}, {"r", "runner"}, {"w", "workers"}, {"q", "quit"}}
			case AgentViewActivity:
				return []fkey{{"esc", "back"}, {"↑/↓", "select"}, {"enter/l", "logs"}, {"o", "open"}, {"p", "open PR"}, {"t", "transcript"}, {"pgup/dn", "page"}, {"q", "quit"}}
			case AgentViewTaskLogs:
				return []fkey{{"esc", "back"}, {"↑/↓", "scroll"}, {"o", "open"}, {"p", "open PR"}, {"t", "transcript"}, {"home/end", "ends"}, {"r", "reload"}, {"q", "quit"}}
			case AgentViewFiles:
				return []fkey{{"esc", "back"}, {"↑/↓", "select"}, {"enter/l", "view"}, {"q", "quit"}}
			case AgentViewFileContent:
				keys := []fkey{{"esc", "back"}, {"↑/↓", "scroll"}, {"pgup/dn", "page"}, {"home/end", "ends"}}
				if isMarkdownFile(ag.FilePath) {
					label := "raw"
					if ag.FileRaw {
						label = "rendered"
					}
					keys = append(keys, fkey{"t", label})
				}
				return append(keys, fkey{"q", "quit"})
			}
		}
		return []fkey{{"↑/↓", "select"}, {"enter/l", "activity"}, {"d", "details"}, {"tab", "switch"}, {"r", "refresh"}, {"q", "quit"}}
	case "Logs":
		wrap := "wrap off"
		if a.model.logsTab != nil && a.model.logsTab.Wrap {
			wrap = "wrap on"
		}
		return []fkey{{"w", wrap}, {"←/→", "scroll"}, {"↑/↓", "lines"}, {"pgup/dn", "page"}, {"home/end", "ends"}, {"tab", "switch"}, {"q", "quit"}}
	case "Overview":
		return []fkey{{"tab", "next"}, {"⇧tab", "prev"}, {"A", "approvals"}, {"W", "run wf"}, {"w", "window"}, {"H", "help"}, {"r", "refresh"}, {"q", "quit"}}
	default: // Usage shares the Overview's navigation hints, but not its help key
		return []fkey{{"tab", "next"}, {"⇧tab", "prev"}, {"A", "approvals"}, {"W", "run wf"}, {"w", "window"}, {"r", "refresh"}, {"q", "quit"}}
	}
}

// footerStatus is the right-aligned status: last refresh + any scroll position.
func (a *App) footerStatus(updated string) string {
	pos := ""
	switch a.model.ActiveTab() {
	case "Tasks":
		if t := a.model.tasksTab; t != nil {
			switch t.View {
			case TaskViewLogs:
				if n := len(a.taskLogLines()); n > 0 {
					pos = fmt.Sprintf("line %d/%d   ", t.LogScroll+1, n)
				}
			case TaskViewDetail:
				if n := len(a.taskDetailLines(t)); n > 0 {
					pos = fmt.Sprintf("line %d/%d   ", t.DetailScroll+1, n)
				}
			}
		}
	case "Logs":
		if a.model.logsTab != nil {
			if n := len(a.logVisualLines()); n > 0 {
				pos = fmt.Sprintf("line %d/%d   ", a.model.logsTab.Scrolled+1, n)
			}
		}
	case "Agents":
		if ag := a.model.agentsTab; ag != nil {
			switch ag.View {
			case AgentViewActivity:
				if n := len(ag.Activity); n > 0 {
					pos = fmt.Sprintf("task %d/%d   ", ag.ActivityIdx+1, n)
				}
			case AgentViewTaskLogs:
				if n := len(a.agentTaskLogLines()); n > 0 {
					pos = fmt.Sprintf("line %d/%d   ", ag.TaskLogIdx+1, n)
				}
			case AgentViewFiles:
				if n := len(ag.Files); n > 0 {
					pos = fmt.Sprintf("file %d/%d   ", ag.FilesIdx+1, n)
				}
			case AgentViewFileContent:
				if n := len(a.agentFileLines()); n > 0 {
					pos = fmt.Sprintf("line %d/%d   ", ag.FileScroll+1, n)
				}
			}
		}
	}
	return a.questionBadge() + pos + "updated " + updated
}

// questionBadge is the wait-free half of auto-open: when something else owns the
// screen, pending questions turn into a footer to-do rather than a focus steal.
func (a *App) questionBadge() string {
	n := len(a.model.pendingQuestions)
	if n == 0 || a.model.questionActive {
		return ""
	}
	label := "question"
	if n != 1 {
		label = "questions"
	}
	return StyleWarning.Render(fmt.Sprintf("? %d %s   ", n, label))
}

// ── helpers ──────────────────────────────────────────────────────────────────

func levelStyle(level string) lipgloss.Style {
	switch level {
	case "ERROR":
		return StyleError
	case "WARN":
		return StyleWarning
	case "INFO":
		return StyleInfo
	default:
		return StyleMuted
	}
}

func valueOr(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

// fmtTokensShort renders a token count compactly (842, 1.2k, 3.4M); "—" for zero.
func fmtTokensShort(n int) string {
	if n <= 0 {
		// Table cells read better with an em dash than a zero.
		return "—"
	}
	return format.Tokens(n)
}

// tsTimeFmt is the fixed-width timestamp shown in step/instance table cells:
// month-day plus wall-clock, so a run that spans days (or midnight) is unambiguous.
const tsTimeFmt = "01-02 15:04:05"

// tsCell renders a single timestamp table cell, or "—" when absent.
func tsCell(t *time.Time) string {
	if t == nil {
		return "—"
	}
	return t.Format(tsTimeFmt)
}

// datedSpan renders "01-02 15:04:05 → 01-02 15:04:05" for a start/end pair, used
// in the one-line workflow rollup: an unfinished span ends with "…", an unstarted
// one is "—".
func datedSpan(start, end *time.Time) string {
	if start == nil {
		return "—"
	}
	e := "…"
	if end != nil {
		e = end.Format(tsTimeFmt)
	}
	return start.Format(tsTimeFmt) + " → " + e
}

// pad right-pads s with spaces to a minimum display width.
func pad(s string, width int) string {
	gap := width - lipgloss.Width(s)
	if gap > 0 {
		return s + strings.Repeat(" ", gap)
	}
	return s
}

func padLeft(s string, width int) string {
	gap := width - lipgloss.Width(s)
	if gap > 0 {
		return strings.Repeat(" ", gap) + s
	}
	return s
}

// taskStatusBadge renders a colored, fixed-width status label for a state from
// any of Apiary's layers: legacy execution statuses (success/failed/running,
// used by the Agents tab), InternalTask lifecycle states, workflow instance
// states, and step states.
//
// Colour is chosen from the canonical state (see internal/state), so a value
// written by any build is coloured correctly rather than falling through to
// muted grey. The label is still chosen per-value, because several canonical
// states need a shorter or more specific word to fit the 8-char column — and
// because "success" is kept verbatim for the Agents tab, where it is the
// execution status operators already know.
//
// The width is enforced by truncation, not just padding: before this, an
// unhandled value such as "interrupted" (11 chars) or "skipped_cached" (14)
// rendered at full length and pushed the row's remaining columns out of
// alignment.
func taskStatusBadge(status string) string {
	return taskStatusBadgeWidth(status, statusBadgeW)
}

// statusBadgeW is the width the lifecycle badge is designed for: badgeLabel picks
// words that fit it, and the detail panel and the Agents tab — the two places
// that show it outside the Tasks list — size their rows around it.
const statusBadgeW = 8

// taskStatusBadgeWidth is taskStatusBadge at an explicit width, for the one
// caller that has to fill a column wider than the badge's own: the Tasks list's
// STATUS column, whose width settings.dashboard.columns can raise. Every other
// caller keeps statusBadgeW, so a configured column cannot change what the
// detail panel or the Agents tab render.
func taskStatusBadgeWidth(status string, width int) string {
	canonical, reason := state.NormalizeWithReason(status)

	style := StyleMuted
	switch canonical {
	case state.Done:
		style = StyleSuccess
	case state.Failed:
		style = StyleError
	case state.Running, state.Blocked:
		// Blocked shares Running's colour: both mean "in flight", and the
		// operator's eye should separate them from settled work first, from
		// each other second.
		style = StyleWarning
	}

	return style.Render(pad(truncate(valueOr(badgeLabel(status, canonical, reason), "—"), width), width))
}

// taskSourceStatusBadge renders the Tasks list's STATUS column, which shows the
// bound source item's own status rather than Apiary's lifecycle state.
//
// The two answer different questions: the lifecycle state says what the engine
// is doing, which is one drill-down away and already on the detail panel, while
// the source status says whether the work is still live in the system it came
// from — the question a scan of the list is actually asking. So the source
// status takes the column and the lifecycle state keeps the detail panel, where
// both can be labelled and neither is ambiguous. A task with no source binding
// (or a source that exposes no status) has nothing to say here, and falls back
// to the lifecycle badge the column used to show.
//
// Colour is deliberately conservative. Only the two values whose meaning is the
// same in every source that emits them — open, closed — are coloured; anything
// else stays muted, because a source's vocabulary is arbitrary text we cannot
// interpret, and Jira's "In Review" is not Apiary's "running" no matter how
// tempting the mapping looks.
//
// The width is enforced by truncation, not just padding, for the same reason as
// in taskStatusBadge and more so: this is unbounded third-party text, so an
// unclipped "In Review by QA" would push the row's remaining columns out of
// alignment. The width is the caller's, because the only two callers want
// different things: the list passes its configured column width, while the
// detail panel passes the badge's own so a column setting cannot reshape a panel
// that has a layout of its own.
func taskSourceStatusBadge(it TaskItem, width int) string {
	if it.SourceStatus == "" {
		return taskStatusBadgeWidth(it.Status, width)
	}

	style := StyleMuted
	switch strings.ToLower(strings.TrimSpace(it.SourceStatus)) {
	case "closed":
		style = StyleSuccess // settled: the source considers the work finished
	case "open":
		style = StyleWarning // live: still actionable in the source
	}

	return style.Render(pad(truncate(it.SourceStatus, width), width))
}

// badgeLabel picks the ≤8-char word shown in a status badge.
//
// Blocked states are labelled by their reason rather than by the state, because
// "why is this parked" is the question an operator is actually asking; the bare
// word "blocked" is the fallback for a reason with no short form.
func badgeLabel(raw string, s state.State, reason state.Reason) string {
	// Every state now renders as its canonical name — the render-time renaming
	// table this function replaced is gone (#465). The Agents tab's legacy
	// "success" normalizes to "done" along with everything else.
	switch s {
	case state.Blocked:
		switch reason {
		case state.ReasonApproval:
			return "approval"
		case state.ReasonCI:
			return "waiting"
		case state.ReasonInterrupted:
			return "halted"
		}
		return "blocked"
	case state.Queued, state.Running, state.Done, state.Failed, state.Canceled, state.Skipped:
		return string(s)
	}

	// An unrecognised value: show it as it was stored rather than guessing.
	return raw
}

// taskWhen returns a short "when" description for a task list row.
// lastUpdate returns the most recent timestamp for a task — CompletedAt if
// set, otherwise StartedAt. Used for "updated" sort.
func lastUpdate(it TaskItem) *time.Time {
	if it.CompletedAt != nil {
		return it.CompletedAt
	}
	return it.StartedAt
}

func taskWhen(it TaskItem) string {
	if it.Status == "running" && it.StartedAt != nil {
		return time.Since(*it.StartedAt).Round(time.Second).String() + " ago"
	}
	if it.CompletedAt != nil {
		return it.CompletedAt.Format("01-02 15:04")
	}
	if it.StartedAt != nil {
		return it.StartedAt.Format("01-02 15:04")
	}
	return "—"
}

func truncate(s string, max int) string {
	if max < 1 {
		max = 1
	}
	if lipgloss.Width(s) <= max {
		return s
	}
	if max <= 1 {
		return "…"
	}
	return string([]rune(s)[:max-1]) + "…"
}

// wfMonitorPanelWidths returns the step-list (left) and detail/log (right)
// panel widths of the workflow monitor. Shared with logMsgWidth so the STEP
// LOGS panel wraps log lines to the panel it renders in instead of the full
// terminal width (which fitLine would then clip on the right).
// Split bounds for the monitor's two panels, as a percentage of the usable
// width. The minimums keep both panels wide enough to stay readable: the step
// list has a ~47-column layout and the log panel wraps its text to whatever it
// is given.
const (
	wfMonitorDefaultSplitPct = 40
	wfMonitorMinSplitPct     = 20
	wfMonitorMaxSplitPct     = 80
	wfMonitorSplitStepPct    = 5
)

func (a *App) wfMonitorPanelWidths() (leftW, rightW int) {
	totalW := a.model.width - 2
	pct := wfMonitorDefaultSplitPct
	if t := a.model.tasksTab; t != nil && t.WorkflowSplitPct != 0 {
		pct = t.WorkflowSplitPct
	}
	leftW = totalW * pct / 100
	rightW = totalW - leftW - 1
	if leftW < 20 {
		leftW = 20
	}
	return leftW, rightW
}

// adjustWorkflowSplit widens (delta > 0) or narrows the step-list panel,
// clamping to the readable range. Called from the monitor's -/+ keys.
func adjustWorkflowSplit(t *TasksTab, delta int) {
	pct := t.WorkflowSplitPct
	if pct == 0 {
		pct = wfMonitorDefaultSplitPct
	}
	pct += delta
	if pct < wfMonitorMinSplitPct {
		pct = wfMonitorMinSplitPct
	}
	if pct > wfMonitorMaxSplitPct {
		pct = wfMonitorMaxSplitPct
	}
	t.WorkflowSplitPct = pct
}

// renderWorkflowMonitor renders the live workflow instance monitor.
// Layout: left panel (step list) | right panel (step detail or logs).
func (a *App) renderWorkflowMonitor(t *TasksTab, height int) string {
	inst := t.WorkflowInstance
	if inst == nil {
		return a.box("WORKFLOW MONITOR", StyleMuted.Render("No workflow instance")+"\n", height)
	}

	leftW, rightW := a.wfMonitorPanelWidths()

	label := "WORKFLOW  " + StyleValueStrong.Render(inst.Workflow) + "  " + wfInstanceBadge(inst.State, inst.BlockedReason)
	// When the task fanned out to several workflows, show this one's chronological
	// position (oldest = 1) and a hint that [ / ] switch between them.
	if n := len(t.WorkflowInstances); n > 1 {
		label += "   " + StyleMuted.Render(fmt.Sprintf("workflow %d/%d · [ ] switch", n-t.WorkflowInstanceIdx, n))
	}
	// Which task this run belongs to. Without it the monitor shows a workflow id
	// and a step list with nothing saying what they are working on. It comes last
	// in the title and is truncated to whatever the box border leaves free, so a
	// narrow terminal loses characters of the title instead of its top border.
	if task := strings.TrimSpace(t.WorkflowTaskLabel); task != "" {
		if avail := a.model.width - lipgloss.Width(label) - 12; avail >= 12 {
			label += "   " + StyleMuted.Render("· "+truncate(task, avail))
		}
	}

	// ── left panel: step list ───────────────────────────────────────────────
	var left strings.Builder
	if inst.Message != "" {
		left.WriteString(StyleWarning.Render("  ⏸ "+inst.Message) + "\n")
	}
	bodyRows := height - 4
	if bodyRows < 1 {
		bodyRows = 1
	}

	// Header row
	// Column widths mirror the body rows below exactly (2 glyph + 17 step + 1 +
	// 13 agent + 3 + 10 state + 1), so every header sits over its own column.
	hdr := pad("", 2) + pad("STEP", 17) + " " + pad("AGENT", 13) + "   " + pad("STATE", 10) + " " + "DUR"
	left.WriteString(StyleTableHeader.Render(fitLine(hdr, leftW)) + "\n")
	bodyRows--

	// Windowed step list
	start := t.WorkflowStepIdx - bodyRows/2
	if start > len(inst.Steps)-bodyRows {
		start = len(inst.Steps) - bodyRows
	}
	if start < 0 {
		start = 0
	}
	end := start + bodyRows
	if end > len(inst.Steps) {
		end = len(inst.Steps)
	}

	for i := start; i < end; i++ {
		s := inst.Steps[i]
		selected := i == t.WorkflowStepIdx
		glyph := wfStepGlyph(s.State, s.BlockedReason)
		stepName := truncate(s.StepID, 17)
		agent := truncate(valueOr(s.Agent, "—"), 13)
		state := truncate(s.State, 10)
		dur := truncate(s.Duration, 8)

		// Columns are padded identically in both states so the selected row
		// stays aligned with its neighbours and the header; only the leading
		// glyph and the styling change. The selected marker is the same visual
		// width as the glyph it replaces, so nothing shifts sideways.
		cols := pad(stepName, 17) + " " + pad(agent, 13) + "   " + pad(state, 10) + " "
		var row string
		if selected {
			row = StyleFocusedArrow.Render("▶") + " " + StyleSelectedRow.Render(fitLine(cols+dur, leftW-2))
		} else {
			row = glyph + " " + cols + StyleMuted.Render(dur)
		}
		left.WriteString(fitLine(row, leftW) + "\n")
	}

	// ── right panel: step detail or logs ───────────────────────────────────
	var right strings.Builder
	if t.WorkflowShowLogs {
		// Log panel.
		right.WriteString(StyleTableHeader.Render(fitLine("STEP LOGS", rightW)) + "\n")
		lines := a.wfStepLogLines()
		logRows := height - 4
		if logRows < 1 {
			logRows = 1
		}
		// Follow mode: keep the panel pinned to the tail; scrolling down to the
		// last page re-engages it (matching the G/end semantics).
		maxStart := pinToTail(len(lines), logRows)
		if t.WorkflowLogScroll >= maxStart {
			t.WorkflowLogFollow = true
		}
		if t.WorkflowLogFollow {
			t.WorkflowLogScroll = maxStart
		}
		ls := t.WorkflowLogScroll
		if ls > len(lines)-1 {
			ls = len(lines) - 1
		}
		if ls < 0 {
			ls = 0
		}
		le := ls + logRows
		if le > len(lines) {
			le = len(lines)
		}
		for i := ls; i < le; i++ {
			right.WriteString(fitLine(lines[i], rightW) + "\n")
		}
		if len(lines) == 0 {
			if a.model.loading {
				right.WriteString(a.loadingLine("Loading logs…") + "\n")
			} else {
				right.WriteString(StyleMuted.Render("No logs for this step.") + "\n")
			}
		}
	} else if t.WorkflowStepIdx < len(inst.Steps) {
		// Detail panel for selected step.
		s := inst.Steps[t.WorkflowStepIdx]
		row2 := func(k, v string) {
			right.WriteString("  " + StyleLabel.Render(pad(k+":", 12)) + " " + v + "\n")
		}
		right.WriteString(StyleTableHeader.Render(fitLine(" "+s.StepID, rightW)) + "\n")
		row2("State", wfStepGlyph(s.State, s.BlockedReason)+" "+wfStateStyle(s.State, s.BlockedReason).Render(stepStateLabel(s.State, s.BlockedReason)))
		row2("Agent", valueOr(s.Agent, "—"))
		row2("Duration", valueOr(s.Duration, "—"))
		if s.Cached {
			row2("Cache", StyleMuted.Render("skipped (cached)"))
		}
		right.WriteString("\n")

		if s.TotalTokens > 0 {
			row2("Tokens", fmt.Sprintf("%s in / %s out / %s total", format.Tokens(s.InputTokens), format.Tokens(s.OutputTokens), format.Tokens(s.TotalTokens)))
			if s.CacheCreationTokens > 0 || s.CacheReadTokens > 0 {
				row2("Cache", fmt.Sprintf("%s write / %s read", format.Tokens(s.CacheCreationTokens), format.Tokens(s.CacheReadTokens)))
			}
			row2("Cost", format.USD(s.CostUSD))
			row2("Turns", fmt.Sprintf("%d turns / %d calls", s.NumTurns, s.NumToolCalls))
			right.WriteString("\n")
		}

		if s.Summary != "" {
			right.WriteString("  " + StyleLabel.Render("Summary:") + "\n")
			for _, line := range wrapPlain(s.Summary, rightW-4) {
				right.WriteString("    " + StyleMuted.Render(line) + "\n")
			}
			right.WriteString("\n")
		}

		if s.Output != "" {
			right.WriteString("  " + StyleLabel.Render("Output:") + "\n")
			outputLines := wrapPlain(s.Output, rightW-4)
			maxOut := height - lipgloss.Height(right.String()) - 2
			if maxOut < 1 {
				maxOut = 1
			}
			for i, line := range outputLines {
				if i >= maxOut {
					right.WriteString("    " + StyleMuted.Render("…") + "\n")
					break
				}
				right.WriteString("    " + line + "\n")
			}
		}

		if s.State == db.StepStateRunning || s.State == db.StepStatePassed || s.State == db.StepStateFailed || s.State == db.StepStateBlocked {
			right.WriteString("\n  " + StyleMuted.Render("enter/l: logs  X: stop workflow  R: restart workflow") + "\n")
		}
	} else {
		right.WriteString(StyleMuted.Render("  Select a step") + "\n")
	}

	// Render side-by-side within a single box by stitching lines.
	leftLines := strings.Split(strings.TrimRight(left.String(), "\n"), "\n")
	rightLines := strings.Split(strings.TrimRight(right.String(), "\n"), "\n")
	maxLines := len(leftLines)
	if len(rightLines) > maxLines {
		maxLines = len(rightLines)
	}

	sep := StyleBorder.Render("│")
	var body strings.Builder
	for i := 0; i < maxLines; i++ {
		l := ""
		if i < len(leftLines) {
			l = leftLines[i]
		}
		r := ""
		if i < len(rightLines) {
			r = rightLines[i]
		}
		body.WriteString(fitLine(l, leftW) + sep + fitLine(r, rightW) + "\n")
	}
	return a.box(label, body.String(), height)
}

// renderWorkflowsTab renders the static workflow config navigation tab.
// Layout: left workflow list | right panel with all steps always fully expanded.
// Every step always shows type, ID, agent, depends, if, and prompt — navigation
// just moves the highlight; nothing is hidden or revealed by cursor movement.
func (a *App) renderWorkflowsTab(height int) string {
	wt := a.model.workflowsTab
	if wt == nil || len(wt.Workflows) == 0 {
		return a.box(a.metricsBoxTitle("WORKFLOWS"), StyleMuted.Render("No workflows defined in config.")+"\n", height)
	}

	// Every figure in this tab belongs to this window; the summary and the
	// per-row hints below keep saying so even when the box title is shortened.
	window := a.model.metricsWindow

	totalW := a.model.width - 2
	leftW := 28
	rightW := totalW - leftW - 1
	if rightW < 1 {
		// A terminal narrower than the two panels leaves no room at all; the
		// divider below still draws, and box() clips the row to the terminal.
		rightW = 1
	}

	// ── left panel: workflow list, one duration hint line per row ──────────
	var left strings.Builder
	left.WriteString(StyleTableHeader.Render(fitLine("WORKFLOW", leftW)) + "\n")
	if wt.MetricsUnavailable {
		// Said once, above the list: repeating it per row would bury the ids.
		left.WriteString(StyleWarning.Render(fitLine("  metrics unavailable", leftW)) + "\n")
	}
	for i, wf := range wt.Workflows {
		selected := i == wt.SelectedIdx
		label := truncate(wf.ID, leftW-4)
		if selected && wt.Focus == WorkflowsViewList {
			left.WriteString(StyleSelectedRow.Render(fitLine(" ▶ "+label, leftW)) + "\n")
		} else if selected {
			left.WriteString(StyleAccent.Render(fitLine(" ● "+label, leftW)) + "\n")
		} else {
			left.WriteString(fitLine("   "+label, leftW) + "\n")
		}

		// The hint gets its own line rather than sharing the id's: 28 columns
		// cannot hold both a readable workflow id and a duration pair.
		if wt.MetricsUnavailable {
			continue
		}
		if hint := workflowDurationHint(wf.Durations, leftW-5); hint != "" {
			left.WriteString(fitLine("     "+StyleMuted.Render(hint), leftW) + "\n")
		} else {
			// No row is not a row of zeros: nothing finished in the window. The
			// window is part of the sentence so the absence is scoped — "no
			// runs" alone would read as all time.
			left.WriteString(fitLine("     "+StyleFooterDim.Render("no runs "+window.Label()), leftW) + "\n")
		}
	}

	// ── right panel: all steps always fully expanded ────────────────────────
	// Each step block has fixed height determined by its own data (not cursor),
	// so j/k navigation never shifts or reflows any content.
	var right strings.Builder
	if wt.SelectedIdx >= len(wt.Workflows) {
		// nothing to show
	} else {
		wf := wt.Workflows[wt.SelectedIdx]
		desc := valueOr(wf.Description, "(no description)")

		// Header: title, the window's distribution, divider.
		right.WriteString(StyleValueStrong.Render(wf.ID) + "  " + StyleMuted.Render(desc) + "\n")
		right.WriteString(workflowDurationsSummary(wf.Durations, wt.MetricsUnavailable, window, rightW) + "\n")
		right.WriteString(StyleMuted.Render(strings.Repeat("─", rightW)) + "\n")

		if len(wf.Steps) == 0 {
			right.WriteString(StyleMuted.Render("  No steps defined.") + "\n")
		} else {
			// Build all step lines up-front so we can compute scroll.
			type stepBlock struct {
				lines []string
				start int // line index within the body (after the 2-line header)
			}
			blocks := make([]stepBlock, 0, len(wf.Steps))
			cursor := 0

			for i, step := range wf.Steps {
				selected := i == wt.StepIdx && wt.Focus == WorkflowsViewSteps
				var bl []string

				// Line 1: cursor glyph + type badge + ID + agent.
				typeLabel := styleStepType(step.Type)
				headline := typeLabel + " " + StyleValueStrong.Render(step.ID)
				if step.Agent != "" {
					headline += "  " + StyleAccent.Render("→ "+step.Agent)
				}
				if selected {
					bl = append(bl,
						StyleFocusedArrow.Render("▶")+" "+StyleSelectedRow.Render(fitLine(ansi.Strip(headline), rightW-2)))
				} else {
					bl = append(bl, fitLine("  "+headline, rightW))
				}

				// The step's duration, only for a step that ran: a step nobody
				// reached in the window says nothing rather than "0 ran".
				if step.Durations != nil && step.Durations.Runs > 0 {
					bl = append(bl, "    "+StyleMuted.Render(stepDurationSummary(step.Durations)))
				}

				// Sub-lines: always rendered, height stable regardless of selection.
				if step.Condition != "" {
					bl = append(bl,
						"    "+StyleMuted.Render("if:      ")+truncate(step.Condition, rightW-16))
				}
				if step.Prompt != "" {
					promptW := rightW - 16
					pLines := wrapPlain(step.Prompt, promptW)
					for j, pl := range pLines {
						if j == 0 {
							bl = append(bl, "    "+StyleMuted.Render("prompt:  ")+pl)
						} else {
							bl = append(bl, "             "+pl)
						}
						if j >= 2 {
							bl = append(bl, "             "+StyleMuted.Render("…"))
							break
						}
					}
				}

				// Blank separator between steps (not after the last one).
				if i < len(wf.Steps)-1 {
					bl = append(bl, "")
				}

				blocks = append(blocks, stepBlock{lines: bl, start: cursor})
				cursor += len(bl)
			}

			// Auto-scroll: keep the selected step visible in the body window.
			// bodyRows = total visible lines minus the 3-line header (title,
			// today's summary, divider).
			bodyRows := height - 4 - 3
			if bodyRows < 1 {
				bodyRows = 1
			}
			if wt.Focus == WorkflowsViewSteps && wt.StepIdx < len(blocks) {
				b := blocks[wt.StepIdx]
				stepEnd := b.start + len(b.lines)
				if b.start < wt.StepScroll {
					wt.StepScroll = b.start
				}
				if stepEnd > wt.StepScroll+bodyRows {
					wt.StepScroll = stepEnd - bodyRows
				}
			}
			if wt.StepScroll < 0 {
				wt.StepScroll = 0
			}

			// Flatten and window.
			allLines := make([]string, 0, cursor)
			for _, b := range blocks {
				allLines = append(allLines, b.lines...)
			}
			lo := wt.StepScroll
			hi := lo + bodyRows
			if hi > len(allLines) {
				hi = len(allLines)
			}
			for i := lo; i < hi; i++ {
				right.WriteString(fitLine(allLines[i], rightW) + "\n")
			}

			// Scroll hint when content overflows.
			if len(allLines) > bodyRows {
				hint := fmt.Sprintf("(%d–%d / %d lines  j/k scroll)", lo+1, hi, len(allLines))
				right.WriteString(StyleMuted.Render(fitLine(hint, rightW)) + "\n")
			}
		}
	}

	// Stitch left + right side-by-side.
	leftLines := strings.Split(strings.TrimRight(left.String(), "\n"), "\n")
	rightLines := strings.Split(strings.TrimRight(right.String(), "\n"), "\n")
	maxLines := len(leftLines)
	if len(rightLines) > maxLines {
		maxLines = len(rightLines)
	}

	sep := StyleBorder.Render("│")
	var body strings.Builder
	for i := 0; i < maxLines; i++ {
		l := ""
		if i < len(leftLines) {
			l = leftLines[i]
		}
		r := ""
		if i < len(rightLines) {
			r = rightLines[i]
		}
		body.WriteString(fitLine(l, leftW) + sep + fitLine(r, rightW) + "\n")
	}
	return a.box(a.metricsBoxTitle("WORKFLOWS"), body.String(), height)
}

// formatCompactDuration is formatMetricDuration with the trailing ".0" dropped:
// the Workflows summary and hints put three or four figures on one line, where
// "54.0m" costs a column and reads no more precisely than "54m".
func formatCompactDuration(d time.Duration) string {
	s := formatMetricDuration(d.Milliseconds())
	// Only the "%.1f" forms end in a decimal and a one-character unit, and the
	// suffix is ASCII, so slicing the bytes at the tail is safe.
	if n := len(s); n >= 3 && s[n-3:n-1] == ".0" {
		return s[:n-3] + s[n-1:]
	}
	return s
}

// workflowDurationHint is the left panel's compact second line: the run count
// and the two p50s, "114 · 54m/4.4h" — active over wall, in that order, the
// same order the right panel spells out. It is meant to be compared between
// rows, not read as a full figure; the distribution lives on the right.
//
// When even that will not fit, the run count alone is the fallback: it still
// says the workflow finished something in the window, and a clipped
// "114 · 54m/4." would read as a different number.
func workflowDurationHint(d *db.WorkflowDurations, width int) string {
	if d == nil || d.Runs == 0 {
		return ""
	}
	hint := fmt.Sprintf("%d · %s/%s", d.Runs,
		formatCompactDuration(d.Active.P50), formatCompactDuration(d.Wall.P50))
	if lipgloss.Width(hint) <= width {
		return hint
	}
	return strconv.Itoa(d.Runs)
}

// stepDurationSummary is the one muted line under a step that ran in the
// window: its own interval as a distribution, not a mean. A step is the unit
// of execution, so there is no active/wall split to draw for it.
func stepDurationSummary(d *db.StepDurations) string {
	return fmt.Sprintf("ran %d · p50 %s · p90 %s", d.Runs,
		formatMetricDuration(d.Duration.P50.Milliseconds()),
		formatMetricDuration(d.Duration.P90.Milliseconds()))
}

// workflowDurationsSummary puts the run count first and then the two
// distributions side by side — active over wall — because their gap is the
// answer: a workflow that sat on CI for hours has a wall p50 far above its
// active p50, and one number alone would hide that.
//
// The line is built widest-first and takes the first layout that fits the
// panel: with the maxima, then without them, then without the p90s. Percentiles
// are shown rather than a mean because these distributions are heavy-tailed —
// a mean describes no run in particular. The run count and the active/wall
// split are never dropped; they are the comparison the tab exists for, so on a
// terminal too narrow for even the shortest layout the line is clipped rather
// than reduced to a single figure.
func workflowDurationsSummary(d *db.WorkflowDurations, unavailable bool, window MetricsWindow, width int) string {
	const indent = "  "
	if unavailable {
		return indent + StyleMuted.Render("metrics unavailable — the database could not be read")
	}
	if d == nil || d.Runs == 0 {
		// No finished run is not a run of zero seconds; the window scopes the
		// absence, or it would read as "never" on a seven-day window.
		return indent + StyleFooterDim.Render("no runs "+window.Label())
	}

	runs := "runs"
	if d.Runs == 1 {
		runs = "run"
	}
	half := func(sep, name string, s db.DurationStats, withMax, withP90 bool) string {
		out := StyleMuted.Render(sep+name+" p50 ") + StyleValueStrong.Render(formatCompactDuration(s.P50))
		if withP90 {
			out += StyleMuted.Render(" · p90 ") + StyleValueStrong.Render(formatCompactDuration(s.P90))
		}
		if withMax {
			out += StyleMuted.Render(" · max ") + StyleValueStrong.Render(formatCompactDuration(s.Max))
		}
		return out
	}
	line := func(withMax, withP90 bool) string {
		return indent + StyleValueStrong.Render(strconv.Itoa(d.Runs)) + StyleMuted.Render(" "+runs) +
			half(" · ", "active", d.Active, withMax, withP90) +
			half(" — ", "wall", d.Wall, withMax, withP90)
	}
	for _, layout := range [][2]bool{{true, true}, {false, true}, {false, false}} {
		if s := line(layout[0], layout[1]); lipgloss.Width(s) <= width {
			return s
		}
	}
	return line(false, false)
}

func styleStepType(t string) string {
	switch t {
	case "agent", "":
		return StyleInfo.Render("[agent]    ")
	case "approval":
		return StyleWarning.Render("[approval] ")
	case "foreach":
		return StyleAccent.Render("[foreach]  ")
	case "parallel":
		return StyleAccent.Render("[parallel] ")
	case "split":
		return StyleMuted.Render("[split]    ")
	default:
		return StyleMuted.Render("[" + pad(t, 9) + "]")
	}
}

// Run starts the dashboard.
func (a *App) Run() error {
	// Before bubbletea takes over stdin: any terminal query made after this
	// point never gets its answer back. See resolveMarkdownStyle.
	resolveMarkdownStyle()

	p := tea.NewProgram(a, tea.WithAltScreen())
	_, err := p.Run()
	return err
}
