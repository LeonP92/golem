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
	if got.BodyHash != ghsync.HashDescription("new text") {
		t.Errorf("body_hash = %q, want the ingest-written hash of %q — actionStart must not write body_hash",
			got.BodyHash, "new text")
	}
	if _, err := h.ClaimTicket(ticket.ID, shem.ID); err == nil {
		t.Error("ticket is claimable after a refused approval")
	}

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
