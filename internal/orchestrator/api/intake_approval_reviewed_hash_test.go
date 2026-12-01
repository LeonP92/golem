package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/leonp92/golem/internal/orchestrator/api"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
)

func startRequest(t *testing.T, mux *http.ServeMux, cookie *http.Cookie, ticketID, reviewedHash string) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]string{"action": "start"}
	if reviewedHash != "" {
		payload["reviewed_body_hash"] = reviewedHash
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticketID+"/actions", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	withSession(req, cookie)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	return w
}

// Decision: pendingTicketIssueNumber hands out a distinct issue number per seeded
// ticket, since (repo_remote, issue_number) is unique.
var pendingTicketIssueNumber atomic.Int64

func seedPendingTicket(t *testing.T, h *api.Handlers, description string) db.Ticket {
	t.Helper()
	number := int(pendingTicketIssueNumber.Add(1))
	ticket := db.Ticket{
		RepoRemote: "https://github.com/org/repo", Title: "t", Branch: "b",
		Description: description, BodyHash: ghsync.HashDescription(description),
		Phase: "pending-approval", IssueNumber: &number,
	}
	if err := h.DB.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}
	return ticket
}

func ingestCommits(t *testing.T, h *api.Handlers, ticketID, newBody string) {
	t.Helper()
	if err := h.DB.Model(&db.Ticket{}).Where("id = ?", ticketID).
		Updates(map[string]any{
			"description": newBody,
			"body_hash":   ghsync.HashDescription(newBody),
		}).Error; err != nil {
		t.Fatalf("simulate ingest: %v", err)
	}
}

// Decision: binding the approval to the text read at POST time rather than
// render time fails open: an ingest pass committing new text between page
// render and the Approve click would be certified unreviewed. The window is
// however long a human reads, and nothing in the request says what was shown,
// so the page renders the body_hash, the approval submits it and actionStart
// requires it to still match inside its transaction.
func TestStartRefusesTextTheOperatorNeverSaw(t *testing.T) {
	h, mux, cookie := setupActionTest(t)
	h.RegisterTicketRoutes(mux)
	shem := seedShem(t, h, "reviewed-shem", "reviewedkey")

	const original = "the description a human read"
	const edited = "edited by a stranger"
	ticket := seedPendingTicket(t, h, original)

	var shown db.Ticket
	if err := h.DB.First(&shown, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("load ticket as the page would: %v", err)
	}
	reviewed := shown.BodyHash

	ingestCommits(t, h, ticket.ID, edited)

	w := startRequest(t, mux, cookie, ticket.ID, reviewed)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 — the approval must not certify text the operator never saw: %s",
			w.Code, w.Body.String())
	}
	if msg := w.Body.String(); !strings.Contains(strings.ToLower(msg), "reload") {
		t.Errorf("409 body = %q, want it to tell the operator to reload and re-read", strings.TrimSpace(msg))
	}

	var got db.Ticket
	if err := h.DB.First(&got, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if got.IntakeApproved {
		t.Error("intake_approved set despite the refusal")
	}
	if got.Phase != "pending-approval" {
		t.Errorf("phase = %q, want pending-approval — the refusal must roll the whole transaction back", got.Phase)
	}
	if got.ApprovedBodyHash != "" {
		t.Errorf("approved_body_hash = %q, want empty", got.ApprovedBodyHash)
	}
	if _, err := h.ClaimTicket(ticket.ID, shem.ID); err == nil {
		t.Error("ticket is claimable after a refused approval")
	}
	if got.BodyHash != ghsync.HashDescription(edited) {
		t.Errorf("body_hash = %q, want the ingest-written hash of the edited text", got.BodyHash)
	}
	var labels int64
	h.DB.Model(&db.GitHubOutbox{}).Where("ticket_id = ?", ticket.ID).Count(&labels)
	if labels != 0 {
		t.Errorf("outbox rows = %d, want 0 — a refused approval must queue nothing", labels)
	}

	if w := startRequest(t, mux, cookie, ticket.ID, ghsync.HashDescription(edited)); w.Code != http.StatusNoContent {
		t.Fatalf("re-approval after reload = %d, want 204: %s", w.Code, w.Body.String())
	}
	if err := h.DB.First(&got, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if !got.IntakeApproved || got.Phase != "unassigned" {
		t.Errorf("after re-approval: intake_approved=%v phase=%q, want true/unassigned",
			got.IntakeApproved, got.Phase)
	}
	if got.ApprovedBodyHash != got.BodyHash {
		t.Errorf("approved_body_hash = %q, body_hash = %q — want them equal", got.ApprovedBodyHash, got.BodyHash)
	}
	if _, err := h.ClaimTicket(ticket.ID, shem.ID); err != nil {
		t.Errorf("claim after re-approval: %v", err)
	}
}

func TestStartWithoutInterleavingApprovesInOneClick(t *testing.T) {
	h, mux, cookie := setupActionTest(t)
	h.RegisterTicketRoutes(mux)
	shem := seedShem(t, h, "plain-shem", "plainkey")

	ticket := seedPendingTicket(t, h, "an ordinary description")

	var shown db.Ticket
	if err := h.DB.First(&shown, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("load ticket as the page would: %v", err)
	}

	if w := startRequest(t, mux, cookie, ticket.ID, shown.BodyHash); w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", w.Code, w.Body.String())
	}

	var got db.Ticket
	if err := h.DB.First(&got, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if !got.IntakeApproved || got.Phase != "unassigned" {
		t.Errorf("intake_approved=%v phase=%q, want true/unassigned", got.IntakeApproved, got.Phase)
	}
	if got.ApprovedBodyHash != got.BodyHash {
		t.Errorf("approved_body_hash = %q, body_hash = %q — want them equal", got.ApprovedBodyHash, got.BodyHash)
	}
	if _, err := h.ClaimTicket(ticket.ID, shem.ID); err != nil {
		t.Errorf("claim after approval: %v", err)
	}
}

// Decision: TestStartRejectsAMissingOrWrongReviewedHash covers the rest of the contract.
// A start with no reviewed hash at all is the shape a page cached from before
// this change produces, and is also the shape any caller would use to opt out
// of the check — so it must be refused rather than treated as "no opinion".
func TestStartRejectsAMissingOrWrongReviewedHash(t *testing.T) {
	cases := []struct {
		name     string
		hashFor  func(current string) string
		wantCode int
	}{
		{
			name:     "no reviewed hash at all",
			hashFor:  func(string) string { return "" },
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "a hash of some other text",
			hashFor:  func(string) string { return ghsync.HashDescription("text that was never on this ticket") },
			wantCode: http.StatusConflict,
		},
		{
			name:     "a non-hash string",
			hashFor:  func(string) string { return "not-a-hash" },
			wantCode: http.StatusConflict,
		},
		{
			name:     "the current hash",
			hashFor:  func(current string) string { return current },
			wantCode: http.StatusNoContent,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, mux, cookie := setupActionTest(t)
			ticket := seedPendingTicket(t, h, "a description")

			w := startRequest(t, mux, cookie, ticket.ID, tc.hashFor(ticket.BodyHash))
			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.wantCode, w.Body.String())
			}

			var got db.Ticket
			if err := h.DB.First(&got, "id = ?", ticket.ID).Error; err != nil {
				t.Fatalf("reload ticket: %v", err)
			}
			wantApproved := tc.wantCode == http.StatusNoContent
			if got.IntakeApproved != wantApproved {
				t.Errorf("intake_approved = %v, want %v", got.IntakeApproved, wantApproved)
			}
		})
	}
}

// Decision: htmx serialises hx-vals into an urlencoded body for a POST, the
// shape the dashboard's control sends; it must keep coming from the BODY,
// never the query string.
func TestStartAcceptsTheReviewedHashFromAFormBody(t *testing.T) {
	h, mux, cookie := setupActionTest(t)
	ticket := seedPendingTicket(t, h, "a description")

	form := "action=start&reviewed_body_hash=" + ticket.BodyHash
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticket.ID+"/actions",
		strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	withSession(req, cookie)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204: %s", w.Code, w.Body.String())
	}

	// Decision: the same hash in the query string of an otherwise bodyless
	// POST must not work: that is the injected-form shape.
	other := seedPendingTicket(t, h, "another description")
	req = httptest.NewRequest(http.MethodPost,
		"/api/tickets/"+other.ID+"/actions?action=start&reviewed_body_hash="+other.BodyHash, nil)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	withSession(req, cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code == http.StatusNoContent {
		t.Error("a start supplied entirely in the query string was accepted")
	}
	var got db.Ticket
	h.DB.First(&got, "id = ?", other.ID)
	if got.IntakeApproved {
		t.Error("query-string start approved the ticket")
	}
}
