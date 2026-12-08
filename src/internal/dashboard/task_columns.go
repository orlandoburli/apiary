package dashboard

import "github.com/orlandoburli/apiary/internal/config"

// The names settings.dashboard.columns accepts. They are the identifiers an
// operator writes in apiary.yaml, not the on-screen labels ("#", "TASK",
// "STEP", …), which are presentation and can change without breaking a config
// file that was written against the old ones.
const (
	taskColumnNumber = "number"
	taskColumnTitle  = "title"
	taskColumnStep   = "step"
	taskColumnStatus = "status"
	taskColumnWhen   = "when"
)

// The built-in layout of the Tasks list. settings.dashboard.columns can only
// narrow it: every entry is optional, and an absent one keeps these.
const (
	taskCursorW = 2
	// The # column is sized from the data. The floor keeps a list of short
	// references from looking cramped; the cap keeps one pathological reference
	// from collapsing TASK to its floor.
	taskNumberBaseW = 10
	taskNumberMaxW  = 40
	// Width of the progress column (formerly AGENT).
	taskStepW = 16
	// STATUS carries the bound source item's own status, which is unbounded
	// third-party text rather than one of Apiary's own states. At the 8 chars
	// this column used to have, the ordinary values were unreadable — Jira's "In
	// Review" rendered as "In Revi…" and "Waiting for QA" as "Waiting…", which
	// is the whole reason an operator looks at the column. 16 fits the
	// vocabulary of the sources that emit a status and costs TASK 8 columns it
	// can spare: a truncated title still says which task it is, a status that
	// cannot be read says nothing.
	taskStatusW = 16
	taskWhenW   = 11
	// TASK is the remainder, and this is the floor it is never squeezed below:
	// a table that keeps every other column but loses the title tells the
	// operator nothing about the work.
	taskTitleFloorW = 10
)

// taskColumnLayout is the resolved Tasks list table: one width per column, a
// zero width meaning the column is not rendered at all.
type taskColumnLayout struct {
	number int
	title  int
	step   int
	status int
	when   int
	// whenClipped reports whether WHEN should be truncated to its width. WHEN is
	// the trailing column and is not padded in the built-in layout, so a long
	// elapsed time ("23h59m59s ago") runs past the border rather than being cut.
	// Only a width the operator asked for clips it, so a list with no column
	// configuration renders exactly as it always has.
	whenClipped bool
}

// taskColumnWidths resolves the Tasks list's column widths for these rows.
//
// settings.dashboard.columns only narrows the built-in layout. An entry that is
// absent — or that names a column this table does not have — leaves the built-in
// width alone, because an unrecognised name is a typo in a config file and
// losing one column's settings is a far better outcome than a dashboard that
// will not open. A nil cfg (tests, and anything that constructs an App without
// one) means the built-in layout.
func (a *App) taskColumnWidths(items []TaskItem) taskColumnLayout {
	var configured map[string]config.DashboardColumn
	if a.cfg != nil {
		configured = a.cfg.Settings.Dashboard.Columns
	}

	// The # column used to be a fixed 10 chars, truncated from the tail. That
	// is fine for short references ("#412", "ERP-42") but a routine occurrence
	// id ("<routine>@<RFC3339 instant>", issue #472) is 29+ chars, and its
	// distinguishing part — the timestamp — is exactly what a tail-truncated
	// column cuts off. Size the column to the widest reference actually on
	// screen; the room comes out of TASK below, which already has its own
	// floor and is the more compressible of the two (a truncated title is
	// still readable; a routine reference missing its occurrence is not).
	// A configured width caps that rather than replacing it, so a short list
	// still gets a readable column.
	numW := taskNumberBaseW
	for _, it := range items {
		if n := len([]rune(valueOr(it.Number, "—"))); n > numW {
			numW = n
		}
	}
	if numW > taskNumberMaxW {
		numW = taskNumberMaxW
	}
	if w, ok := columnWidth(configured, taskColumnNumber); ok && numW > w {
		numW = w
	}

	layout := taskColumnLayout{
		number: numW,
		step:   taskStepW,
		status: taskStatusW,
		when:   taskWhenW,
	}
	if w, ok := columnWidth(configured, taskColumnStep); ok {
		layout.step = w
	}
	if w, ok := columnWidth(configured, taskColumnStatus); ok {
		layout.status = w
	}
	if w, ok := columnWidth(configured, taskColumnWhen); ok {
		layout.when = w
		layout.whenClipped = true
	}

	if columnHidden(configured, taskColumnNumber) {
		layout.number = 0
	}
	if columnHidden(configured, taskColumnStep) {
		layout.step = 0
	}
	if columnHidden(configured, taskColumnStatus) {
		layout.status = 0
	}
	if columnHidden(configured, taskColumnWhen) {
		layout.when = 0
		layout.whenClipped = false
	}
	titleHidden := columnHidden(configured, taskColumnTitle)

	// A width wider than the terminal is a mistake in the config rather than a
	// layout: clamp before summing, so an absurd value cannot push every other
	// column off screen (or overflow the arithmetic below). The floor of one
	// keeps a column the operator wants in a terminal too narrow to hold the
	// layout at all — the box clips the row, which is what it has always done,
	// rather than the column quietly disappearing.
	inner := a.model.width - 2
	limit := inner
	if limit < 1 {
		limit = 1
	}
	fixed := []*int{&layout.number, &layout.step, &layout.status, &layout.when}
	sum := 0
	for _, w := range fixed {
		if *w > limit {
			*w = limit
		}
		sum += *w
	}

	// TASK absorbs whatever the fixed columns leave, so they have to leave it
	// its floor. When they do not — a terminal too narrow for the layout, or a
	// configured width that leaves no room — shrink them in proportion rather
	// than dropping a column the operator asked to see; every visible column
	// keeps at least one character.
	cells := 1 // the cursor
	for _, w := range fixed {
		if *w > 0 {
			cells++
		}
	}
	floor := taskTitleFloorW
	if !titleHidden {
		cells++
	} else {
		floor = 0
	}
	gaps := cells - 1 // one space between each pair of rendered cells
	budget := inner - taskCursorW - gaps - floor
	if budget < 0 {
		budget = 0
	}
	if sum > budget {
		for _, w := range fixed {
			if *w == 0 {
				continue
			}
			scaled := *w * budget / sum
			if scaled < 1 {
				scaled = 1
			}
			*w = scaled
		}
		sum = 0
		for _, w := range fixed {
			sum += *w
		}
	}

	if !titleHidden {
		layout.title = inner - taskCursorW - sum - gaps
		if layout.title < taskTitleFloorW {
			layout.title = taskTitleFloorW
		}
		// The title is content-sized too (it is whatever is left), so a
		// configured width caps it rather than replacing it.
		if w, ok := columnWidth(configured, taskColumnTitle); ok && layout.title > w {
			layout.title = w
		}
	}

	return layout
}

// columnWidth returns the width settings.dashboard.columns asks for and whether
// it asked for one. A name this table does not have is ignored, so a typo costs
// the operator that entry and nothing else.
func columnWidth(cols map[string]config.DashboardColumn, name string) (int, bool) {
	col, ok := cols[name]
	if !ok || col.Width == nil || *col.Width <= 0 {
		return 0, false
	}
	return *col.Width, true
}

// columnHidden reports whether the operator dropped this column: explicitly, or
// by giving it a width of zero or less.
func columnHidden(cols map[string]config.DashboardColumn, name string) bool {
	col, ok := cols[name]
	if !ok {
		return false
	}
	return col.Hidden || (col.Width != nil && *col.Width <= 0)
}
