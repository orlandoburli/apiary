package dashboard

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/orlandoburli/apiary/internal/db"
)

// The message is context for a decision, not the decision. A long one used to
// fill whatever the terminal had left, so the sheet changed shape with every
// request and the outcomes — the part that answers the gate — slid down the
// screen. It is now a fixed preview, however long the message is.
func TestApprovalMessageIsBoundedAndPointsAtTheFullText(t *testing.T) {
	for _, n := range []int{4, 40, 400} {
		a := newFormApp()
		a.model.width, a.model.height = 100, 40
		req := fieldRequest()
		req.Message = strings.Repeat("A decision-relevant sentence about the release.\n", n)
		a.openApprovalForm(req)

		if got := len(a.approvalMessageLines(1000)); got > approvalMessagePreviewLines {
			t.Fatalf("message of %d lines renders %d preview rows, want at most %d",
				n, got, approvalMessagePreviewLines)
		}
		out := stripANSI(a.renderApprovalForm(""))
		if !strings.Contains(out, "more lines") || !strings.Contains(out, "apiary approvals wf-1:gate") {
			t.Fatalf("message of %d lines does not point at the full text:\n%s", n, out)
		}
		// The answers are what the sheet exists for; a long message must not
		// cost them their place on screen.
		for _, want := range []string{"Outcomes", "approve", "Rollout strategy", "Reason (optional)"} {
			if !strings.Contains(out, want) {
				t.Fatalf("message of %d lines pushed %q off the sheet:\n%s", n, want, out)
			}
		}
	}
}

// A message that fits is shown whole: the pointer is for what was dropped, not
// decoration on every sheet.
func TestApprovalMessageShortEnoughIsShownWhole(t *testing.T) {
	a := newFormApp()
	a.openApprovalForm(&db.ApprovalRequest{ID: "wf:gate", Message: "Ship 2.4?"})

	got := a.approvalMessageLines(1000)
	if len(got) != 1 {
		t.Fatalf("preview = %d rows, want the single line of the message: %q", len(got), got)
	}
	if out := stripANSI(a.renderApprovalForm("")); strings.Contains(out, "more lines") {
		t.Fatalf("a message that fits should not claim there is more:\n%s", out)
	}
}

// A terminal too short for even the preview still gets the answers: the preview
// is the section that gives way, never the outcomes or the key hints.
func TestApprovalMessageYieldsToAShortTerminal(t *testing.T) {
	a := newFormApp()
	a.model.width, a.model.height = 100, 20
	a.openApprovalForm(&db.ApprovalRequest{
		ID:      "wf:gate",
		Message: strings.Repeat("- a bullet\n", 40),
	})

	if got := a.approvalMessageLines(1); len(got) != 1 {
		t.Fatalf("budget 1 = %d rows, want 1", len(got))
	}
	if got := a.approvalMessageLines(0); got != nil {
		t.Fatalf("budget 0 = %q, want nothing", got)
	}
	if got := lipgloss.Height(a.renderApprovalForm("")); got > a.model.height {
		t.Fatalf("dialog is %d lines tall, taller than the %d-line terminal", got, a.model.height)
	}
}

// Enter pushes the answer from every row of the sheet. It used to select the
// outcome under the cursor instead, which meant the key that submits from the
// reason does nothing on the row above it — the operator has to know which row
// they are on to answer a gate.
func TestApprovalSheetEnterSubmitsFromEveryRow(t *testing.T) {
	rows := []struct {
		name  string
		focus int
		idx   int
	}{
		{"outcome", approvalFocusOutcome, 0},
		{"field", approvalFocusFields, 0},
		{"reason", approvalFocusReason, 0},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			a := newFormApp()
			req := fieldRequest()
			// No required field is left blank, so a submit really is a submit.
			a.openApprovalForm(req)
			a.model.approvalDraft["change_ticket"] = "OPS-482"
			a.model.approvalFocus = row.focus
			a.model.approvalIdx = row.idx

			_, cmd := a.handleApprovalFormKey("enter")
			if cmd == nil {
				t.Fatalf("enter on the %s row should submit", row.name)
			}
			if a.model.approvalActive {
				t.Fatalf("submitting from the %s row should close the sheet", row.name)
			}
		})
	}
}

// Enter sends the ● the operator selected, never the ▶ row the cursor happens
// to be parked on. Walking the outcomes to reach the reason moves the cursor
// over rows nobody chose; submitting one of those would answer the gate with a
// decision that was never made.
func TestApprovalSheetEnterSubmitsTheSelectionNotTheCursor(t *testing.T) {
	sock, captured := startApprovalSocket(t)
	a := newFormApp()
	a.socketPath = sock
	a.openApprovalFormWith(&db.ApprovalRequest{
		ID: "wf:gate",
		Outcomes: []db.ApprovalOutcome{
			{Value: "ship"},
			{Value: "hold", Fail: true},
		},
	}, "approve")

	a.handleApprovalFormKey("down") // cursor on "hold", selection still "ship"
	if a.model.approvalCursor != 1 || a.model.approvalOutcome != 0 {
		t.Fatalf("cursor=%d selected=%d, want the cursor moved and the selection kept",
			a.model.approvalCursor, a.model.approvalOutcome)
	}

	_, cmd := a.handleApprovalFormKey("enter")
	if cmd == nil {
		t.Fatal("enter should submit")
	}
	cmd()

	payload := <-captured
	if payload["outcome"] != "ship" {
		t.Fatalf("outcome = %v, want the selected 'ship', not the row under the cursor", payload["outcome"])
	}
}

// The footer is the only discoverability the sheet has, so it has to state both
// halves of the split: space chooses, enter pushes.
func TestApprovalKeyHintsStateSelectAndSubmit(t *testing.T) {
	hints := stripANSI(approvalKeyHints())
	for _, want := range []string{"space", "select", "submit", "esc", "cancel"} {
		if !strings.Contains(hints, want) {
			t.Errorf("key hints are missing %q: %q", want, hints)
		}
	}
	// Enter must not be advertised as a per-row key any more.
	if strings.Contains(hints, "on an outcome") || strings.Contains(hints, "on a field") {
		t.Errorf("hints still describe enter as row-dependent: %q", hints)
	}
}

// Enter is one key with one meaning, so the sheet must not swallow it anywhere:
// the digits still jump to an outcome, and esc still records nothing.
func TestApprovalSheetEscStillCancelsAfterEnterChange(t *testing.T) {
	a := newFormApp()
	a.openApprovalForm(fieldRequest())
	if _, cmd := a.handleApprovalFormKey("esc"); cmd != nil {
		t.Fatal("esc must not send a response")
	}
	if a.model.approvalActive {
		t.Fatal("esc should close the sheet")
	}
}

// A required field left blank still blocks the submit, which is what keeps a
// one-key submit from answering a half-filled gate.
func TestApprovalSheetEnterKeepsTheValidationGuard(t *testing.T) {
	a := newFormApp()
	a.openApprovalForm(fieldRequest())
	a.model.approvalFocus = approvalFocusOutcome

	if _, cmd := a.handleApprovalFormKey("enter"); cmd != nil {
		t.Fatal("enter must not submit an incomplete form")
	}
	if !a.model.approvalActive || a.model.approvalErr == "" {
		t.Fatalf("an invalid submit should keep the sheet open with a message (active=%v err=%q)",
			a.model.approvalActive, a.model.approvalErr)
	}
}

// ctrl+s still submits: it is what muscle memory from before the split reaches
// for, and keeping it costs nothing.
func TestApprovalSheetCtrlSStillSubmits(t *testing.T) {
	a := newFormApp()
	a.openApprovalFormWith(fieldRequest(), "reject")
	if _, cmd := a.handleApprovalFormKey("ctrl+s"); cmd == nil {
		t.Fatal("ctrl+s should still submit")
	}
}

// Space on the reason and on a typed field is still text, not a select gesture.
func TestApprovalSheetSpaceIsTextOutsideTheOutcomes(t *testing.T) {
	a := newFormApp()
	a.openApprovalForm(fieldRequest())
	a.model.approvalFocus = approvalFocusReason
	a.handleApprovalFormKey(" ")
	if a.model.approvalReason != " " {
		t.Fatalf("reason = %q, want a typed space", a.model.approvalReason)
	}
	if !a.model.approvalActive {
		t.Fatal("space must not submit: the sheet should still be open")
	}

	a.model.approvalFocus = approvalFocusFields
	a.model.approvalIdx = 1 // the string field
	a.handleApprovalFormKey(" ")
	if a.model.approvalDraft["change_ticket"] != " " {
		t.Fatalf("field = %q, want a typed space", a.model.approvalDraft["change_ticket"])
	}
}

// The sheet must keep owning the global letter keys: a note typed into a field
// may not run q (quit) or o (open a browser).
func TestApprovalSheetStillOwnsGlobalKeys(t *testing.T) {
	a := &App{model: &Model{width: 100, height: 40, tabs: []string{"Overview", "Tasks"}, activeTab: 1}}
	a.openApprovalForm(fieldRequest())
	a.model.approvalFocus = approvalFocusFields
	a.model.approvalIdx = 1

	for _, key := range []string{"q", "o", "t", "p"} {
		if _, cmd := a.handleKeyMsg(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}); cmd != nil {
			t.Fatalf("%q fired a global binding while the form was open", key)
		}
		if !a.model.approvalActive {
			t.Fatalf("%q closed the form", key)
		}
	}
}
