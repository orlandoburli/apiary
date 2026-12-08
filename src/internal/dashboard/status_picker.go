package dashboard

import (
	"fmt"
	"sort"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// The status filter picker (Shift+F on the Tasks list).
//
// The STATUS column shows the bound source item's own status, which is
// arbitrary third-party text — GitHub's open/closed, a Jira status name, a
// Plane state name. There is no vocabulary to cycle through and no word to
// type, so the filter is chosen from what the list can actually show: a dialog
// over the statuses present, mirroring the workflow picker's treatment.
//
// "All statuses" is the first row so the filter can be cleared from the same
// place it was set, which is the only way back to the unfiltered list once a
// status is chosen.

// statusPickerAll is the picker's clear-the-filter row. It is not a status, so
// it can never collide with one: a source that genuinely calls a state "all
// statuses" would be shown verbatim and remain filterable.
//
// The collision is avoided by POSITION, not by the text: the clear row is
// always the first one (index 0), so a source status that happens to be
// spelled "all statuses" sits at a later index and is selected by its index
// rather than by its string. Comparing the string instead would make that
// source's status unreachable — picking either of the two rows would clear
// the filter.
const statusPickerAll = "all statuses"

// statusPickerAllIndex is the row that clears the filter. It is a position,
// not a label: see statusPickerAll.
const statusPickerAllIndex = 0

// openStatusPicker shows the picker over the statuses the list has seen, and
// reports whether it opened. With nothing loaded yet there is nothing to choose,
// and the caller says so rather than leaving an advertised key silently dead.
func (a *App) openStatusPicker() bool {
	t := a.model.tasksTab
	if t == nil || len(t.StatusChoices) == 0 {
		return false
	}
	opts := append([]string{statusPickerAll}, t.StatusChoices...)
	a.model.statusPickerActive = true
	a.model.statusPickerOpts = opts
	a.model.statusPickerIdx = 0
	for i, o := range opts {
		if o == t.StatusFilter {
			a.model.statusPickerIdx = i
		}
	}
	return true
}

func (a *App) closeStatusPicker() {
	a.model.statusPickerActive = false
	a.model.statusPickerIdx = 0
	a.model.statusPickerOpts = nil
}

// handleStatusPickerKey consumes every key while the picker is open, the same
// way the workflow picker and the confirm modal do: a half-open overlay that let
// navigation through would move the task cursor underneath it.
func (a *App) handleStatusPickerKey(key string) (tea.Model, tea.Cmd) {
	opts := a.model.statusPickerOpts
	if len(opts) == 0 {
		a.closeStatusPicker()
		return a, nil
	}
	if a.model.statusPickerIdx >= len(opts) {
		a.model.statusPickerIdx = len(opts) - 1
	}

	switch key {
	case "up", "k":
		if a.model.statusPickerIdx > 0 {
			a.model.statusPickerIdx--
		}
	case "down", "j":
		if a.model.statusPickerIdx < len(opts)-1 {
			a.model.statusPickerIdx++
		}
	case "home", "g":
		a.model.statusPickerIdx = 0
	case "end", "G":
		a.model.statusPickerIdx = len(opts) - 1
	case "enter":
		// The clear row is identified by its position, not by its text: a
		// source status spelled "all statuses" must stay filterable, so the
		// row that clears the filter is the first one and nothing else.
		isAll := a.model.statusPickerIdx == statusPickerAllIndex
		chosen := opts[a.model.statusPickerIdx]
		a.closeStatusPicker()
		if t := a.model.tasksTab; t != nil {
			if isAll {
				chosen = ""
			}
			if chosen == t.StatusFilter {
				return a, nil // already filtered that way: nothing to re-query
			}
			t.StatusFilter = chosen
			t.SelectedIdx = 0
			return a, a.resetTaskList(t)
		}
	case "esc":
		a.closeStatusPicker()
	}
	return a, nil
}

// noteTaskStatuses folds the statuses of a page that just landed into the
// picker's choices.
//
// It is a union, not a replacement: with a status filter on, the query returns
// only rows that already match, so replacing would leave the picker offering
// nothing but the status the operator just chose — a filter you cannot change
// without first clearing it. A status that has since disappeared from the table
// is harmless: picking it simply yields an empty list, which the box says how
// to undo.
func (a *App) noteTaskStatuses(items []TaskItem) {
	t := a.model.tasksTab
	if t == nil {
		return
	}
	seen := make(map[string]bool, len(t.StatusChoices)+len(items))
	for _, s := range t.StatusChoices {
		seen[s] = true
	}
	added := false
	for _, it := range items {
		s := displayedTaskStatus(it)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		t.StatusChoices = append(t.StatusChoices, s)
		added = true
	}
	if added {
		// Sorted so the picker's rows are stable between openings; a source's
		// vocabulary has no natural order and an unsorted list would reshuffle
		// as pages arrive.
		sort.Strings(t.StatusChoices)
	}
}

// statusChoiceCounts counts how many loaded rows show each displayed status, so
// the picker can say whether a row is worth picking at all.
func statusChoiceCounts(items []TaskItem) map[string]int {
	counts := map[string]int{}
	for _, it := range items {
		if s := displayedTaskStatus(it); s != "" {
			counts[s]++
		}
	}
	return counts
}

// renderStatusPicker overlays the picker, centred like the workflow picker. The
// header states what the filter does, because a status column that shows a
// source's own vocabulary is not self-explanatory.
func (a *App) renderStatusPicker(view string) string {
	opts := a.model.statusPickerOpts
	var history []TaskItem
	active := ""
	if t := a.model.tasksTab; t != nil {
		history = t.History
		active = t.StatusFilter
	}
	counts := statusChoiceCounts(history)

	// Cap the visible list so a source with a long status vocabulary cannot
	// outgrow the screen; scroll it around the selection.
	const maxRows = 12
	start := 0
	if len(opts) > maxRows && a.model.statusPickerIdx >= maxRows {
		start = a.model.statusPickerIdx - maxRows + 1
	}
	end := min(start+maxRows, len(opts))

	rows := make([]string, 0, maxRows+1)
	for i := start; i < end; i++ {
		label := opts[i]
		// A status with no loaded row is still offered — it is in the table, the
		// current filter just is not showing it — so it gets no count rather
		// than a zero that reads as "none exist".
		//
		// The clear row is recognised by position (see statusPickerAll): a
		// source status spelled "all statuses" is a real status and gets its
		// count like any other.
		if n := counts[label]; i != statusPickerAllIndex && n > 0 {
			label = fmt.Sprintf("%s  %d", label, n)
		}
		line := "  " + label
		if i == a.model.statusPickerIdx {
			line = StyleFooterKey.Render(" ▸ " + label + " ")
		} else if opts[i] == active && active != "" {
			line = StyleAccent.Render("  " + label)
		}
		rows = append(rows, line)
	}
	if end < len(opts) {
		rows = append(rows, StyleFooterDim.Render(fmt.Sprintf("  … %d more", len(opts)-end)))
	}

	dialog := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(ColorWarning).
		Padding(1, 3).
		Width(52).
		Render(
			lipgloss.JoinVertical(lipgloss.Left,
				StyleBoxTitle.Render(" Filter by status "),
				StyleFooterDim.Render("the status the STATUS column shows"),
				"",
				strings.Join(rows, "\n"),
				"",
				StyleFooterKey.Render(" ↑↓ ")+" "+StyleFooterLbl.Render("select")+"  "+
					StyleFooterKey.Render(" ⏎ ")+" "+StyleFooterLbl.Render("filter")+"  "+
					StyleFooterKey.Render(" esc ")+" "+StyleFooterLbl.Render("cancel"),
			),
		)

	topPad := (a.model.height - lipgloss.Height(dialog)) / 2
	if topPad < 0 {
		topPad = 0
	}
	return strings.Repeat("\n", topPad) +
		lipgloss.NewStyle().Width(a.model.width).Align(lipgloss.Center).Render(dialog)
}
