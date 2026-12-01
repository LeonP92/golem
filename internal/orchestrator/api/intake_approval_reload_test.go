package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"gorm.io/gorm"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
)

// Decision: runs apply once right after the first SELECT on the tickets
// table, standing in for a concurrent ghsync.applyIssue commit landing
// between a handler's pre-transaction read and its transaction: the only way
// to force that READ COMMITTED interleaving deterministically.
func interleaveOnceAfterTicketRead(t *testing.T, gdb *gorm.DB, apply func(gdb *gorm.DB)) {
	t.Helper()
	var once sync.Once
	name := "test:interleave_after_ticket_read"
	err := gdb.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "tickets" {
			return
		}
		once.Do(func() { apply(gdb) })
	})
	if err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() {
		if err := gdb.Callback().Query().Remove(name); err != nil {
			t.Errorf("remove callback: %v", err)
		}
	})
}

// Decision: the reviewed-hash check must be made against the row re-read
// INSIDE the transaction, and a mismatch must refuse cleanly and recoverably.
// Comparing against the pre-transaction snapshot would see the old hash on
// both sides, pass and approve the new text, failing open; only an
// interleaving inside the request catches that.
func TestActionStartChecksTheReviewedHashInsideItsOwnTransaction(t *testing.T) {
	h, mux, cookie := setupActionTest(t)
	h.RegisterTicketRoutes(mux)
	shem := seedShem(t, h, "reload-shem", "reloadkey")

	number := 61
	ticket := db.Ticket{
		RepoRemote: "https://github.com/org/repo", Title: "t", Branch: "b",
		Description: "old text", BodyHash: ghsync.HashDescription("old text"),
		Phase: "pending-approval", IssueNumber: &number,
	}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}
	reviewed := ticket.BodyHash

	interleaveOnceAfterTicketRead(t, h.DB, func(gdb *gorm.DB) {
		gdb.Model(&db.Ticket{}).Where("id = ?", ticket.ID).Updates(map[string]any{
			"description": "new text",
			"body_hash":   ghsync.HashDescription("new text"),
		})
	})

	body, _ := json.Marshal(map[string]string{
		"action": "start", "reviewed_body_hash": reviewed,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticket.ID+"/actions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, cookie)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("start status = %d, want 409 — the text changed inside the request: %s",
			w.Code, w.Body.String())
	}

	var got db.Ticket
	if err := h.DB.First(&got, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if got.IntakeApproved || got.ApprovedBodyHash != "" || got.Phase != "pending-approval" {
		t.Errorf("after the refusal: intake_approved=%v approved_body_hash=%q phase=%q, want false/empty/pending-approval",
			got.IntakeApproved, got.ApprovedBodyHash, got.Phase)
	}
	// Decision: body_hash is owned by ingest alone. actionStart must never write it:
	// stamping both hashes from one read is what would make new, unreviewed
	// text claimable.
	if got.BodyHash != ghsync.HashDescription("new text") {
		t.Errorf("body_hash = %q, want the ingest-written hash of %q — actionStart must not write body_hash",
			got.BodyHash, "new text")
	}
	if _, err := h.ClaimTicket(ticket.ID, shem.ID); err == nil {
		t.Error("ticket is claimable after a refused approval")
	}

	// Decision: Recovery is a reload, and the approval it produces leaves the ticket
	// genuinely claimable — the liveness half of I5.
	body, _ = json.Marshal(map[string]string{
		"action": "start", "reviewed_body_hash": ghsync.HashDescription("new text"),
	})
	req = httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticket.ID+"/actions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("re-approval after reload = %d, want 204: %s", w.Code, w.Body.String())
	}
	if err := h.DB.First(&got, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if got.ApprovedBodyHash != got.BodyHash {
		t.Errorf("approved_body_hash = %q, body_hash = %q — want them equal", got.ApprovedBodyHash, got.BodyHash)
	}
	if _, err := h.ClaimTicket(ticket.ID, shem.ID); err != nil {
		t.Errorf("claim after re-approval: %v — the released ticket is not claimable", err)
	}
}

// Decision: actionClose took a plain pre-transaction read and decided from
// it, inside the transaction, whether the ticket had a linked issue to close;
// the same defect class as the stale approval snapshot.
func TestActionCloseDecidesFromItsOwnTransaction(t *testing.T) {
	h, mux, cookie := setupActionTest(t)

	ticket := db.Ticket{
		RepoRemote: "https://github.com/org/repo", Title: "t", Branch: "b",
		Description: "d", Phase: "implement",
	}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	interleaveOnceAfterTicketRead(t, h.DB, func(gdb *gorm.DB) {
		gdb.Model(&db.Ticket{}).Where("id = ?", ticket.ID).
			Update("issue_number", 62)
	})

	body, _ := json.Marshal(map[string]string{"action": "close"})
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticket.ID+"/actions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, cookie)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("close status = %d, want 204: %s", w.Code, w.Body.String())
	}

	var closes int64
	h.DB.Model(&db.GitHubOutbox{}).
		Where("ticket_id = ? AND kind = ?", ticket.ID, ghsync.KindClose).Count(&closes)
	if closes != 1 {
		t.Errorf("close_issue rows = %d, want 1 — the close decision came from a superseded snapshot", closes)
	}
}
