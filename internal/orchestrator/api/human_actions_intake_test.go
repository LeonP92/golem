package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
)

// Decision: the intake approval gate: start is the only way a GitHub-sourced
// ticket becomes claimable, and the other actions must not release one by a
// side door. start moves a pending-approval ticket to unassigned; any other
// phase must 409 and leave the phase untouched.
func TestStartActionReleasesPendingApprovalTicket(t *testing.T) {
	n := 42
	someShem := uint(99)
	tests := []struct {
		name           string
		phase          string
		issueNumber    *int
		intakeApproved bool
		assignedShem   *uint
		wantStatus     int
		wantPhase      string
	}{
		{name: "unapproved, linked, pending-approval -> released",
			phase: "pending-approval", issueNumber: &n, intakeApproved: false,
			wantStatus: http.StatusNoContent, wantPhase: "unassigned"},
		// Decision: the guard is provenance-based (issue_number set,
		// intake_approved false, not closed), not phase-based, so a ticket
		// stranded outside pending-approval by close/needs-attention/requeue
		// recovers: it must succeed, not 409.
		{name: "unapproved, linked, stranded in needs-attention -> recovered",
			phase: "needs-attention", issueNumber: &n, intakeApproved: false,
			wantStatus: http.StatusNoContent, wantPhase: "unassigned"},
		{name: "already approved and unassigned -> conflict, unchanged",
			phase: "unassigned", issueNumber: &n, intakeApproved: true,
			wantStatus: http.StatusConflict, wantPhase: "unassigned"},
		{name: "already approved mid-execution -> conflict, unchanged",
			phase: "implement", issueNumber: &n, intakeApproved: true,
			wantStatus: http.StatusConflict, wantPhase: "implement"},
		// Decision: claimed AND unapproved must still 409: a guard checking
		// only intake_approved made this state startable, moving the phase to
		// unassigned with assigned_shem still set so a second shem could
		// claim the same ticket.
		{name: "claimed AND unapproved, mid-execution -> conflict, unchanged (double-claim guard)",
			phase: "implement", issueNumber: &n, intakeApproved: false, assignedShem: &someShem,
			wantStatus: http.StatusConflict, wantPhase: "implement"},
		{name: "not linked to a GitHub issue -> conflict, unchanged",
			phase: "unassigned", issueNumber: nil, intakeApproved: false,
			wantStatus: http.StatusConflict, wantPhase: "unassigned"},
		{name: "closed -> conflict, unchanged even though unapproved",
			phase: "closed", issueNumber: &n, intakeApproved: false,
			wantStatus: http.StatusConflict, wantPhase: "closed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, mux, cookie := setupActionTest(t)

			// Decision: every case submits the matching hash so each
			// exercises the guard it was written for rather than stopping at
			// the reviewed-hash check.
			ticket := db.Ticket{RepoRemote: "r", Branch: "b", Description: "d",
				BodyHash: ghsync.HashDescription("d"),
				Phase:    tt.phase, IssueNumber: tt.issueNumber, IntakeApproved: tt.intakeApproved,
				AssignedShem: tt.assignedShem}
			h.DB.Create(&ticket)

			w := postAction(t, mux, cookie, ticket.ID, map[string]string{
				"action": "start", "reviewed_body_hash": ticket.BodyHash,
			})

			if w.Code != tt.wantStatus {
				t.Fatalf("expected %d, got %d: %s", tt.wantStatus, w.Code, w.Body.String())
			}

			var got db.Ticket
			h.DB.First(&got, "id = ?", ticket.ID)
			if got.Phase != tt.wantPhase {
				t.Errorf("phase = %q, want %q", got.Phase, tt.wantPhase)
			}
			if tt.assignedShem != nil {
				if got.AssignedShem == nil || *got.AssignedShem != *tt.assignedShem {
					t.Errorf("assigned_shem = %v, want unchanged %d", got.AssignedShem, *tt.assignedShem)
				}
			}
		})
	}
}

// Decision: an unlinked ticket 409s before reaching enqueueGitHubPhase, which
// is covered by the not-linked case of
// TestStartActionReleasesPendingApprovalTicket.
func TestStartActionEnqueuesGitHubLabelWrite(t *testing.T) {
	h, mux, cookie := setupActionTest(t)

	n := 7
	ticket := db.Ticket{RepoRemote: "https://github.com/org/repo", Branch: "b",
		Description: "d", BodyHash: ghsync.HashDescription("d"),
		Phase: "pending-approval", IssueNumber: &n}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	w := postAction(t, mux, cookie, ticket.ID, map[string]string{
		"action": "start", "reviewed_body_hash": ticket.BodyHash,
	})

	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", w.Code, w.Body.String())
	}

	var rows []db.GitHubOutbox
	h.DB.Where("ticket_id = ?", ticket.ID).Find(&rows)
	kinds := map[string]int{}
	for _, row := range rows {
		kinds[row.Kind]++
	}
	if kinds[ghsync.KindLabel] != 1 {
		t.Errorf("label rows = %d, want 1", kinds[ghsync.KindLabel])
	}
}

// Decision: guards a second door around the intake approval gate: requeue is
// a generic unstick action, not a substitute for the human review start
// performs; it must 409 on pending-approval and leave the database phase
// untouched.
func TestRequeueActionRejectsPendingApprovalTicket(t *testing.T) {
	h, mux, cookie := setupActionTest(t)

	ticket := seedActionTicket(t, h, "pending-approval")

	w := postAction(t, mux, cookie, ticket.ID, map[string]string{"action": "requeue"})

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}

	var got db.Ticket
	h.DB.First(&got, "id = ?", ticket.ID)
	if got.Phase != "pending-approval" {
		t.Errorf("phase = %q, want unchanged pending-approval", got.Phase)
	}
}

// Decision: needs-attention is a laundering door: pending-approval ->
// needs-attention -> requeue -> unassigned would release a never-reviewed
// ticket via two POSTs; it must 409 and leave the phase unchanged.
func TestNeedsAttentionActionRejectsPendingApprovalTicket(t *testing.T) {
	h, mux, cookie := setupActionTest(t)

	ticket := seedActionTicket(t, h, "pending-approval")

	w := postAction(t, mux, cookie, ticket.ID, map[string]string{"action": "needs-attention"})

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", w.Code, w.Body.String())
	}

	var got db.Ticket
	h.DB.First(&got, "id = ?", ticket.ID)
	if got.Phase != "pending-approval" {
		t.Errorf("phase = %q, want unchanged pending-approval", got.Phase)
	}
}

// Decision: a missing ticket is 404, not misreported as the 409 the
// pending-approval guard returns on RowsAffected == 0.
func TestNeedsAttentionAction_MissingTicketReturns404(t *testing.T) {
	_, mux, cookie := setupActionTest(t)

	body, _ := json.Marshal(map[string]string{"action": "needs-attention"})
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/does-not-exist/actions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, cookie)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}
