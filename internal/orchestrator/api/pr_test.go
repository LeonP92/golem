package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leonp92/golem/internal/orchestrator/api"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"gorm.io/gorm"
)

func setupPRTest(t *testing.T) (*api.Handlers, *http.ServeMux) {
	t.Helper()
	h, mux := setupTicketTest(t)
	h.RegisterGitHubRoutes(mux)
	return h, mux
}

func prTestRequest(t *testing.T, method, url, shemName, apiKey string, body []byte) *http.Request {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, url, reader)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("X-Shem-Name", shemName)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func doPhaseUpdateTo(t *testing.T, mux *http.ServeMux, ticketID, shemName, apiKey, phase string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"phase": phase})
	req := prTestRequest(t, http.MethodPatch, "/api/tickets/"+ticketID+"/phase", shemName, apiKey, body)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w.Code
}

func doBranchPushed(t *testing.T, mux *http.ServeMux, ticketID, shemName, apiKey string) int {
	t.Helper()
	req := prTestRequest(t, http.MethodPost, "/api/tickets/"+ticketID+"/branch-pushed", shemName, apiKey, nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w.Code
}

// Decision: the PR is enqueued exactly once regardless of whether the phase
// transition or the branch-pushed callback comes first, because both share
// ghsync.PRKey(ticketID) as idempotency key.
func TestPRQueuedWhenBothConditionsHold(t *testing.T) {
	tests := []struct {
		name    string
		order   string
		wantPRs int64
	}{
		{name: "phase then push", order: "phase-first", wantPRs: 1},
		{name: "push then phase", order: "push-first", wantPRs: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, mux := setupPRTest(t)
			shem := seedShem(t, h, "pr-shem", "prkey")

			n := 7
			ticket := db.Ticket{
				RepoRemote:   "https://github.com/org/repo",
				Title:        "Add rate limiting",
				Branch:       "ticket/add-rate-limiting-t1",
				BaseBranch:   "main",
				Description:  "d",
				Phase:        "implement",
				AssignedShem: &shem.ID,
				IssueNumber:  &n,
			}
			if err := h.DB.Create(&ticket).Error; err != nil {
				t.Fatalf("seed ticket: %v", err)
			}

			phase := func() {
				if code := doPhaseUpdateTo(t, mux, ticket.ID, "pr-shem", "prkey", "ready-for-review"); code != http.StatusNoContent {
					t.Fatalf("phase status = %d", code)
				}
			}
			push := func() {
				if code := doBranchPushed(t, mux, ticket.ID, "pr-shem", "prkey"); code != http.StatusNoContent {
					t.Fatalf("push status = %d", code)
				}
			}

			if tt.order == "phase-first" {
				phase()
				push()
			} else {
				push()
				phase()
			}

			var prs int64
			h.DB.Model(&db.GitHubOutbox{}).Where("kind = ?", ghsync.KindPR).Count(&prs)
			if prs != tt.wantPRs {
				t.Errorf("pr rows = %d, want %d", prs, tt.wantPRs)
			}

			var row db.GitHubOutbox
			if err := h.DB.First(&row, "kind = ?", ghsync.KindPR).Error; err != nil {
				t.Fatalf("load pr row: %v", err)
			}
			for _, want := range []string{"ticket/add-rate-limiting-t1", "main", "Closes #7"} {
				if !strings.Contains(row.Payload, want) {
					t.Errorf("pr payload missing %q: %s", want, row.Payload)
				}
			}
			if row.IdempotencyKey != ghsync.PRKey(ticket.ID) {
				t.Errorf("idempotency key = %q, want %q", row.IdempotencyKey, ghsync.PRKey(ticket.ID))
			}
		})
	}
}

func TestNoPRWhenBranchNeverPushed(t *testing.T) {
	h, mux := setupPRTest(t)
	shem := seedShem(t, h, "pr-shem-nopush", "prkeynopush")

	n := 7
	ticket := db.Ticket{
		RepoRemote:   "https://github.com/org/repo",
		Title:        "t",
		Branch:       "ticket/t-t1",
		BaseBranch:   "main",
		Description:  "d",
		Phase:        "implement",
		AssignedShem: &shem.ID,
		IssueNumber:  &n,
	}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	if code := doPhaseUpdateTo(t, mux, ticket.ID, "pr-shem-nopush", "prkeynopush", "ready-for-review"); code != http.StatusNoContent {
		t.Fatalf("status = %d", code)
	}

	var prs int64
	h.DB.Model(&db.GitHubOutbox{}).Where("kind = ?", ghsync.KindPR).Count(&prs)
	if prs != 0 {
		t.Errorf("pr rows = %d with no branch pushed, want 0", prs)
	}
}

func TestNoPRForUnlinkedTicket(t *testing.T) {
	h, mux := setupPRTest(t)
	shem := seedShem(t, h, "pr-shem-unlinked", "prkeyunlinked")

	ticket := db.Ticket{
		RepoRemote:   "https://github.com/org/repo",
		Title:        "t",
		Branch:       "ticket/unlinked-t1",
		BaseBranch:   "main",
		Description:  "d",
		Phase:        "implement",
		AssignedShem: &shem.ID,
	}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	if code := doBranchPushed(t, mux, ticket.ID, "pr-shem-unlinked", "prkeyunlinked"); code != http.StatusNoContent {
		t.Fatalf("push status = %d", code)
	}
	if code := doPhaseUpdateTo(t, mux, ticket.ID, "pr-shem-unlinked", "prkeyunlinked", "ready-for-review"); code != http.StatusNoContent {
		t.Fatalf("phase status = %d", code)
	}

	var prs int64
	h.DB.Model(&db.GitHubOutbox{}).Where("kind = ?", ghsync.KindPR).Count(&prs)
	if prs != 0 {
		t.Errorf("pr rows = %d for unlinked ticket, want 0", prs)
	}

	var updated db.Ticket
	if err := h.DB.First(&updated, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if !updated.BranchPushed {
		t.Error("branch_pushed not recorded for unlinked ticket")
	}
}

func TestBranchPushed_WrongShem_Conflict(t *testing.T) {
	h, mux := setupPRTest(t)
	owner := seedShem(t, h, "pr-owner", "ownerkey")
	seedShem(t, h, "pr-intruder", "intruderkey")

	n := 9
	ticket := db.Ticket{
		RepoRemote:   "https://github.com/org/repo",
		Title:        "t",
		Branch:       "ticket/wrong-shem-t1",
		BaseBranch:   "main",
		Description:  "d",
		Phase:        "ready-for-review",
		AssignedShem: &owner.ID,
		IssueNumber:  &n,
	}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	code := doBranchPushed(t, mux, ticket.ID, "pr-intruder", "intruderkey")
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", code)
	}

	var updated db.Ticket
	if err := h.DB.First(&updated, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if updated.BranchPushed {
		t.Error("branch_pushed set by a non-owning shem")
	}

	var prs int64
	h.DB.Model(&db.GitHubOutbox{}).Where("kind = ?", ghsync.KindPR).Count(&prs)
	if prs != 0 {
		t.Errorf("pr rows = %d after a rejected branch-pushed, want 0", prs)
	}
}

func TestBranchPushed_UnknownTicket_Conflict(t *testing.T) {
	h, mux := setupPRTest(t)
	seedShem(t, h, "pr-shem-missing", "prkeymissing")

	code := doBranchPushed(t, mux, "does-not-exist", "pr-shem-missing", "prkeymissing")
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", code)
	}
}

// Decision: updatePhase used to read the ticket before its transaction and
// decide the PR precondition from a stale BranchPushed=false snapshot; a
// branch-pushed commit in the gap left phase=ready-for-review AND
// branch_pushed=true with zero PR rows, never recovered. The interleaving is
// reproduced deterministically by hooking GORM's query callback: it fires
// once after the first non-transactional read of this ticket and injects a
// committed branch-pushed call; once the fix removes that read the hook never
// fires and the test falls back to calling branch-pushed afterwards.
func TestUpdatePhaseRace_ConcurrentBranchPushed_StillQueuesOnePR(t *testing.T) {
	h, mux := setupPRTest(t)
	shem := seedShem(t, h, "race-shem", "racekey")

	n := 11
	ticket := db.Ticket{
		RepoRemote:   "https://github.com/org/repo",
		Title:        "Race regression",
		Branch:       "ticket/race-t1",
		BaseBranch:   "main",
		Description:  "d",
		Phase:        "implement",
		AssignedShem: &shem.ID,
		IssueNumber:  &n,
	}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	var fired bool
	const hookName = "pr_race_test:inject_branch_pushed"
	if err := h.DB.Callback().Query().After("gorm:query").Register(hookName, func(tx *gorm.DB) {
		if fired {
			return
		}
		dest, ok := tx.Statement.Dest.(*db.Ticket)
		if !ok || dest.ID != ticket.ID {
			return
		}
		// Decision: never intercept a read inside an open transaction: a
		// competing write from inside it would deadlock against the very
		// transaction.
		if _, inTx := tx.Statement.ConnPool.(gorm.TxCommitter); inTx {
			return
		}
		fired = true
		if code := doBranchPushed(t, mux, ticket.ID, "race-shem", "racekey"); code != http.StatusNoContent {
			t.Fatalf("injected branch-pushed status = %d", code)
		}
	}); err != nil {
		t.Fatalf("register race hook: %v", err)
	}
	defer func() {
		if err := h.DB.Callback().Query().Remove(hookName); err != nil {
			t.Logf("remove race hook: %v", err)
		}
	}()

	if code := doPhaseUpdateTo(t, mux, ticket.ID, "race-shem", "racekey", "ready-for-review"); code != http.StatusNoContent {
		t.Fatalf("phase status = %d", code)
	}
	if !fired {
		if code := doBranchPushed(t, mux, ticket.ID, "race-shem", "racekey"); code != http.StatusNoContent {
			t.Fatalf("push status = %d", code)
		}
	}
	// Decision: disarm before the verification reads, which also match a
	// ticket lookup by ID and would trigger a third unwanted injection.
	if err := h.DB.Callback().Query().Remove(hookName); err != nil {
		t.Fatalf("remove race hook: %v", err)
	}

	var final db.Ticket
	if err := h.DB.First(&final, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if final.Phase != "ready-for-review" || !final.BranchPushed {
		t.Fatalf("both preconditions must be true: phase=%q branch_pushed=%v", final.Phase, final.BranchPushed)
	}

	var prs int64
	h.DB.Model(&db.GitHubOutbox{}).Where("kind = ?", ghsync.KindPR).Count(&prs)
	if prs != 1 {
		t.Errorf("pr rows = %d, want exactly 1 once both preconditions are true", prs)
	}
}

// Decision: An epic child never gets a pull request: the shem-side lane merges it
// into the run's target ref directly, and the add-on's only run-level
// write is the final pull request (see ghsync.EnqueueFinalPR).
func TestNoPRForEpicChild(t *testing.T) {
	h, mux := setupPRTest(t)
	h.RegisterEpicRoutes(mux)
	shem := seedShem(t, h, "pr-shem", "prkey")
	e := seedRunningEpic(t, h.DB)
	child := epicChild(t, h.DB, e.ID, "A")
	h.DB.Model(&db.Ticket{}).Where("id = ?", child.ID).
		Updates(map[string]any{"assigned_shem": shem.ID, "phase": "implement"})

	if code := doBranchPushed(t, mux, child.ID, "pr-shem", "prkey"); code != http.StatusNoContent {
		t.Fatalf("push status = %d", code)
	}
	if code := doPhaseUpdateTo(t, mux, child.ID, "pr-shem", "prkey", "ready-for-review"); code != http.StatusNoContent {
		t.Fatalf("phase status = %d", code)
	}
	var rows int64
	h.DB.Model(&db.GitHubOutbox{}).Where("kind = ? AND ticket_id = ?", ghsync.KindPR, child.ID).Count(&rows)
	if rows != 0 {
		t.Fatal("a pull request was queued for an epic child")
	}
}
