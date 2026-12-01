package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/api"
	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"github.com/leonp92/golem/internal/orchestrator/sse"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
)

// Decision: a single connection so all goroutines share the in-memory state;
// each extra connection would get its own empty in-memory database.
func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatalf("gdb.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	return gdb
}

func seedTestShem(t *testing.T, gdb *gorm.DB, name, plainKey string) db.Shem {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(plainKey), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	shem := db.Shem{Name: name, APIKeyHash: string(hash), Repos: `["https://github.com/org/repo"]`, Status: "online"}
	if err := gdb.Create(&shem).Error; err != nil {
		t.Fatalf("create shem: %v", err)
	}
	return shem
}

func TestConcurrentClaim_ExactlyOneWinner(t *testing.T) {
	gdb := openTestDB(t)

	const n = 20
	shems := make([]db.Shem, n)
	for i := range shems {
		shems[i] = seedTestShem(t, gdb, fmt.Sprintf("shem-%d", i), fmt.Sprintf("key-%d", i))
	}

	ticket := db.Ticket{
		RepoRemote:  "https://github.com/org/repo",
		Branch:      "ticket/concurrent",
		Description: "concurrent claim test",
		Phase:       "unassigned",
	}
	if err := gdb.Create(&ticket).Error; err != nil {
		t.Fatalf("create ticket: %v", err)
	}

	h := api.NewHandlers(gdb, ws.NewHub(), sse.NewBroker())

	wins := make([]bool, n)
	var wg sync.WaitGroup
	for i := range wins {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := h.ClaimTicket(ticket.ID, shems[idx].ID)
			wins[idx] = err == nil
		}(i)
	}
	wg.Wait()

	count := 0
	for _, w := range wins {
		if w {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 winner, got %d", count)
	}

	var got db.Ticket
	gdb.First(&got, "id = ?", ticket.ID)
	if got.Phase != "claimed" {
		t.Errorf("expected phase=claimed, got %q", got.Phase)
	}
	if got.AssignedShem == nil {
		t.Error("expected assigned_shem to be set")
	}
}

func TestHeartbeatMonitor_RequeuesAndNewShemClaims(t *testing.T) {
	gdb := openTestDB(t)

	old := time.Now().Add(-3 * time.Minute)
	deadShem := db.Shem{
		Name:          "dead-shem",
		APIKeyHash:    "x",
		Repos:         `["https://github.com/org/repo"]`,
		Status:        "online",
		LastHeartbeat: &old,
	}
	if err := gdb.Create(&deadShem).Error; err != nil {
		t.Fatalf("create dead shem: %v", err)
	}

	ticket := db.Ticket{
		RepoRemote:   "https://github.com/org/repo",
		Branch:       "ticket/recovery",
		Description:  "recovery test",
		Phase:        "implement",
		AssignedShem: &deadShem.ID,
	}
	if err := gdb.Create(&ticket).Error; err != nil {
		t.Fatalf("create ticket: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	hub := ws.NewHub()
	ws.StartHeartbeatMonitor(ctx, gdb, hub, 50*time.Millisecond, 60*time.Second)
	time.Sleep(200 * time.Millisecond)

	var got db.Ticket
	gdb.First(&got, "id = ?", ticket.ID)
	if got.Phase != "unassigned" {
		t.Fatalf("expected unassigned after shem death, got %q", got.Phase)
	}
	if got.AssignedShem != nil {
		t.Error("expected assigned_shem to be nil after requeue")
	}

	liveShem := seedTestShem(t, gdb, "live-shem", "livekey")
	h := api.NewHandlers(gdb, hub, sse.NewBroker())
	claim, err := h.ClaimTicket(ticket.ID, liveShem.ID)
	if err != nil {
		t.Fatalf("live shem could not claim recovered ticket: %v", err)
	}
	if claim.TicketID != ticket.ID {
		t.Errorf("expected ticket_id=%s, got %s", ticket.ID, claim.TicketID)
	}
	if claim.CheckpointPhase != nil {
		t.Errorf("expected nil CheckpointPhase (fresh ticket), got %v", claim.CheckpointPhase)
	}
}

func TestLogForwarding_SSEDeliversInSequenceOrder(t *testing.T) {
	gdb := openTestDB(t)

	shem := seedTestShem(t, gdb, "log-shem", "logkey")
	ticket := db.Ticket{
		RepoRemote:   "https://github.com/org/repo",
		Branch:       "ticket/log-forward",
		Description:  "log forwarding test",
		Phase:        "implement",
		AssignedShem: &shem.ID,
	}
	if err := gdb.Create(&ticket).Error; err != nil {
		t.Fatalf("create ticket: %v", err)
	}

	broker := sse.NewBroker()
	h := api.NewHandlers(gdb, ws.NewHub(), broker)
	mux := http.NewServeMux()
	h.RegisterLogRoutes(mux)

	// Decision: Subscribe before posting so we don't miss any events.
	ch, cancel := broker.Subscribe(ticket.ID)
	defer cancel()

	messages := []string{"alpha", "beta", "gamma"}
	for _, msg := range messages {
		body, _ := json.Marshal(map[string]string{
			"entry_type": "STATUS",
			"from_role":  "developer",
			"message":    msg,
		})
		url := fmt.Sprintf("/api/tickets/%s/log", ticket.ID)
		req := httptest.NewRequest(http.MethodPost, url, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer logkey")
		req.Header.Set("X-Shem-Name", "log-shem")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("POST log %q: expected 200, got %d: %s", msg, w.Code, w.Body.String())
		}
	}

	received := make([]sse.LogEntryEvent, 0, len(messages))
	timeout := time.After(2 * time.Second)
	for len(received) < len(messages) {
		select {
		case evt := <-ch:
			received = append(received, evt)
		case <-timeout:
			t.Fatalf("timed out waiting for SSE events; received %d/%d", len(received), len(messages))
		}
	}

	for i, evt := range received {
		wantSeq := uint(i + 1)
		if evt.SequenceNum != wantSeq {
			t.Errorf("event[%d]: expected sequence_num=%d, got %d", i, wantSeq, evt.SequenceNum)
		}
		if evt.Message != messages[i] {
			t.Errorf("event[%d]: expected message=%q, got %q", i, messages[i], evt.Message)
		}
	}
}

// Decision: covers the issue -> ticket -> phase -> GitHub write loop across
// package boundaries: api tests stop at an enqueued outbox row, ghsync tests
// start from a hand-built one, and nothing else proves the handoff between
// them.
type githubTestEnv struct {
	h      *api.Handlers
	mux    *http.ServeMux
	cookie *http.Cookie
	shem   db.Shem
	apiKey string
}

func newGitHubTestEnv(t *testing.T, gdb *gorm.DB) *githubTestEnv {
	t.Helper()
	h := api.NewHandlers(gdb, ws.NewHub(), sse.NewBroker())
	mux := http.NewServeMux()
	h.RegisterHumanRoutes(mux)
	h.RegisterTicketRoutes(mux)
	h.RegisterGitHubRoutes(mux)

	user := db.User{Username: "gh-e2e-admin", PasswordHash: "x"}
	if err := gdb.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	rec := httptest.NewRecorder()
	if err := auth.CreateSession(gdb, rec, user.ID, false); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("no session cookie returned")
	}

	const apiKey = "gh-e2e-key"
	shem := seedTestShem(t, gdb, "gh-e2e-shem", apiKey)
	return &githubTestEnv{h: h, mux: mux, cookie: cookies[0], shem: shem, apiKey: apiKey}
}

func (e *githubTestEnv) doAction(t *testing.T, ticketID, action string) int {
	t.Helper()
	payload := map[string]string{"action": action}
	if action == "start" {
		// Decision: the approval control submits the body_hash its page was
		// rendered from, so actionStart can refuse text the operator never
		// saw.
		var shown db.Ticket
		if err := e.h.DB.First(&shown, "id = ?", ticketID).Error; err != nil {
			t.Fatalf("read ticket %s as the page would: %v", ticketID, err)
		}
		payload["reviewed_body_hash"] = shown.BodyHash
	}
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticketID+"/actions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(e.cookie)
	// Decision: The dashboard sends this header on every htmx request (see
	// layout.html); auth.RequireCSRF refuses the POST without it.
	req.Header.Set(auth.CSRFHeader, auth.CSRFTokenForSession(e.cookie.Value))
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w.Code
}

func (e *githubTestEnv) doPhase(t *testing.T, ticketID, phase string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"phase": phase})
	req := httptest.NewRequest(http.MethodPatch, "/api/tickets/"+ticketID+"/phase", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.apiKey)
	req.Header.Set("X-Shem-Name", e.shem.Name)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w.Code
}

func (e *githubTestEnv) doClaim(t *testing.T, ticketID string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticketID+"/claim", nil)
	req.Header.Set("Authorization", "Bearer "+e.apiKey)
	req.Header.Set("X-Shem-Name", e.shem.Name)
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w.Code
}

func (e *githubTestEnv) doBranchPushed(t *testing.T, ticketID string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/tickets/"+ticketID+"/branch-pushed", bytes.NewReader(nil))
	req.Header.Set("Authorization", "Bearer "+e.apiKey)
	req.Header.Set("X-Shem-Name", e.shem.Name)
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w.Code
}

// Decision: a newly ingested GitHub ticket starts pending-approval and is not
// claimable until a human releases it via the start action, so this test
// exercises the gate.
func TestGitHubIssueToTicketToComment(t *testing.T) {
	gdb := openTestDB(t)

	repo := db.GitHubRepo{RepoRemote: "https://github.com/org/repo",
		Owner: "org", Name: "repo", Enabled: true, Label: "golem"}
	if err := gdb.Create(&repo).Error; err != nil {
		t.Fatalf("seed repo: %v", err)
	}

	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, Title: "Add rate limiting",
		Body: "details", State: "open", UpdatedAt: time.Now(),
		HTMLURL: "https://github.com/org/repo/issues/7",
		Labels:  []string{"golem"}})

	s := ghsync.NewSyncer(gdb, f)
	ctx := context.Background()

	if err := s.IngestRepo(ctx, &repo); err != nil {
		t.Fatalf("IngestRepo: %v", err)
	}
	var ticket db.Ticket
	if err := gdb.First(&ticket, "issue_number = ?", 7).Error; err != nil {
		t.Fatalf("ticket not created: %v", err)
	}
	if ticket.Phase != "pending-approval" {
		t.Fatalf("phase = %q, want pending-approval", ticket.Phase)
	}
	if ticket.IntakeApproved {
		t.Fatal("a newly ingested ticket must not start approved")
	}

	env := newGitHubTestEnv(t, gdb)

	// Decision: the gate is asserted through the real claim endpoint, not the
	// phase column: otherwise an enforced gate is indistinguishable from a
	// phase nobody checks.
	if code := env.doClaim(t, ticket.ID); code != http.StatusConflict {
		t.Fatalf("claim before start status = %d, want 409 — a pending-approval "+
			"ticket must not be claimable", code)
	}
	var stillGated db.Ticket
	if err := gdb.First(&stillGated, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if stillGated.Phase != "pending-approval" || stillGated.AssignedShem != nil {
		t.Fatalf("ticket mutated by a refused claim: phase=%q assigned_shem=%v",
			stillGated.Phase, stillGated.AssignedShem)
	}

	// Decision: A human releases the ticket through the real HTTP action dispatcher —
	// the only writer of IntakeApproved.
	if code := env.doAction(t, ticket.ID, "start"); code != http.StatusNoContent {
		t.Fatalf("start action status = %d, want 204", code)
	}
	if err := gdb.First(&ticket, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if ticket.Phase != "unassigned" {
		t.Fatalf("phase after start = %q, want unassigned", ticket.Phase)
	}
	if !ticket.IntakeApproved || ticket.ApprovedBodyHash != ticket.BodyHash {
		t.Fatal("start must approve the ticket against its current body hash")
	}

	if _, err := env.h.ClaimTicket(ticket.ID, env.shem.ID); err != nil {
		t.Fatalf("ClaimTicket: %v", err)
	}

	if code := env.doPhase(t, ticket.ID, "implement"); code != http.StatusNoContent {
		t.Fatalf("phase update status = %d, want 204", code)
	}

	if err := s.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	issue, err := f.GetIssue(ctx, "org", "repo", 7)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !issue.HasLabel("golem:implement") {
		t.Errorf("labels = %v, want golem:implement", issue.Labels)
	}
	if got := f.CommentsFor(7); len(got) != 1 {
		t.Fatalf("comments = %v, want exactly one", got)
	}

	if err := s.Drain(ctx); err != nil {
		t.Fatalf("second Drain: %v", err)
	}
	if got := f.CommentsFor(7); len(got) != 1 {
		t.Errorf("comment count = %d after a second drain, want 1", len(got))
	}
}

// Decision: github.Fake's FailNext fails only the single next call, so it
// cannot model an outage lasting across several Drain calls and passes.
type outageClient struct {
	*github.Fake
	down bool
}

var errOutage = errors.New("dial tcp: connection refused")

func (c *outageClient) GetIssue(ctx context.Context, owner, repo string, number int) (github.Issue, error) {
	if c.down {
		return github.Issue{}, errOutage
	}
	return c.Fake.GetIssue(ctx, owner, repo, number)
}

func (c *outageClient) AddLabel(ctx context.Context, owner, repo string, number int, label string) error {
	if c.down {
		return errOutage
	}
	return c.Fake.AddLabel(ctx, owner, repo, number, label)
}

func (c *outageClient) RemoveLabel(ctx context.Context, owner, repo string, number int, label string) error {
	if c.down {
		return errOutage
	}
	return c.Fake.RemoveLabel(ctx, owner, repo, number, label)
}

func (c *outageClient) CreateComment(ctx context.Context, owner, repo string, number int, body string) error {
	if c.down {
		return errOutage
	}
	return c.Fake.CreateComment(ctx, owner, repo, number, body)
}

func (c *outageClient) SetIssueState(ctx context.Context, owner, repo string, number int, state string) error {
	if c.down {
		return errOutage
	}
	return c.Fake.SetIssueState(ctx, owner, repo, number, state)
}

func (c *outageClient) CreatePullRequest(ctx context.Context, owner, repo, head, base, title, body string, draft bool) (github.PullRequest, error) {
	if c.down {
		return github.PullRequest{}, errOutage
	}
	return c.Fake.CreatePullRequest(ctx, owner, repo, head, base, title, body, draft)
}

func TestGitHubOutageDoesNotLosePhaseTransitions(t *testing.T) {
	gdb := openTestDB(t)
	repo := db.GitHubRepo{RepoRemote: "https://github.com/org/repo",
		Owner: "org", Name: "repo", Enabled: true, Label: "golem"}
	if err := gdb.Create(&repo).Error; err != nil {
		t.Fatalf("seed repo: %v", err)
	}

	env := newGitHubTestEnv(t, gdb)
	n := 7
	shemID := env.shem.ID
	ticket := db.Ticket{ID: "t1", RepoRemote: repo.RepoRemote, Title: "t",
		Branch: "ticket/t-t1", BaseBranch: "main", Description: "d",
		Phase: "claimed", IssueNumber: &n, AssignedShem: &shemID, IntakeApproved: true}
	if err := gdb.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	client := &outageClient{Fake: github.NewFake()}
	client.AddIssue(github.Issue{Number: 7, State: "open", Labels: []string{"golem"}})
	s := ghsync.NewSyncer(gdb, client)
	ctx := context.Background()

	// Decision: Two phase transitions happen while GitHub is unreachable — the
	// ticket's lifecycle does not stall on GitHub's availability.
	client.down = true
	for _, phase := range []string{"plan", "implement"} {
		if code := env.doPhase(t, ticket.ID, phase); code != http.StatusNoContent {
			t.Fatalf("phase update to %s status = %d, want 204", phase, code)
		}
		if err := s.Drain(ctx); err != nil {
			t.Fatalf("Drain during outage (%s): %v", phase, err)
		}
	}
	if got := client.CommentsFor(7); len(got) != 0 {
		t.Fatalf("comment delivered despite the outage: %v", got)
	}

	var afterOutage db.Ticket
	if err := gdb.First(&afterOutage, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if afterOutage.Phase != "implement" {
		t.Fatalf("ticket phase = %q, want implement — a GitHub outage must not stall phase transitions", afterOutage.Phase)
	}

	var pending int64
	if err := gdb.Model(&db.GitHubOutbox{}).
		Where("ticket_id = ? AND done_at IS NULL", ticket.ID).Count(&pending).Error; err != nil {
		t.Fatalf("count pending rows: %v", err)
	}
	if pending != 4 {
		t.Fatalf("pending outbox rows = %d, want 4 — nothing should be lost", pending)
	}

	client.down = false
	if err := gdb.Model(&db.GitHubOutbox{}).
		Where("ticket_id = ? AND done_at IS NULL", ticket.ID).
		Update("next_attempt", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatalf("reset backoff: %v", err)
	}
	if err := s.Drain(ctx); err != nil {
		t.Fatalf("Drain after recovery: %v", err)
	}

	if got := client.CommentsFor(7); len(got) != 2 {
		t.Fatalf("comments = %v, want both queued comments delivered on recovery", got)
	}
	issue, err := client.GetIssue(ctx, "org", "repo", 7)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !issue.HasLabel("golem:implement") {
		t.Errorf("labels = %v, want golem:implement", issue.Labels)
	}

	var done int64
	if err := gdb.Model(&db.GitHubOutbox{}).
		Where("ticket_id = ? AND done_at IS NOT NULL", ticket.ID).Count(&done).Error; err != nil {
		t.Fatalf("count done rows: %v", err)
	}
	if done != 4 {
		t.Fatalf("done outbox rows = %d, want 4", done)
	}

	if err := s.Drain(ctx); err != nil {
		t.Fatalf("second Drain after recovery: %v", err)
	}
	if got := client.CommentsFor(7); len(got) != 2 {
		t.Errorf("comment count = %d after a second post-recovery drain, want 2", len(got))
	}
}

// Decision: closes the gap between api's TestPRQueuedWhenBothConditionsHold
// (stops at one queued row) and ghsync's TestDrainPullRequest (starts from a
// hand-built row): the real endpoints, then a drain to the fake, prove
// exactly one pull request with its number and URL recorded.
func TestReadyForReviewWithPushedBranchDeliversPRExactlyOnce(t *testing.T) {
	gdb := openTestDB(t)
	repo := db.GitHubRepo{RepoRemote: "https://github.com/org/repo",
		Owner: "org", Name: "repo", Enabled: true, Label: "golem"}
	if err := gdb.Create(&repo).Error; err != nil {
		t.Fatalf("seed repo: %v", err)
	}

	env := newGitHubTestEnv(t, gdb)
	n := 7
	shemID := env.shem.ID
	ticket := db.Ticket{ID: "t2", RepoRemote: repo.RepoRemote, Title: "Add rate limiting",
		Branch: "ticket/add-rate-limiting-t2", BaseBranch: "main", Description: "d",
		Phase: "implement", IssueNumber: &n, AssignedShem: &shemID}
	if err := gdb.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, State: "open", Labels: []string{"golem"}})
	s := ghsync.NewSyncer(gdb, f)
	ctx := context.Background()

	if code := env.doPhase(t, ticket.ID, "ready-for-review"); code != http.StatusNoContent {
		t.Fatalf("phase update status = %d, want 204", code)
	}
	if code := env.doBranchPushed(t, ticket.ID); code != http.StatusNoContent {
		t.Fatalf("branch-pushed status = %d, want 204", code)
	}

	if err := s.Drain(ctx); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	prs := f.PRsSnapshot()
	if len(prs) != 1 {
		t.Fatalf("PRs created = %d, want exactly 1", len(prs))
	}

	var got db.Ticket
	if err := gdb.First(&got, "id = ?", ticket.ID).Error; err != nil {
		t.Fatalf("reload ticket: %v", err)
	}
	if got.PRNumber == nil || *got.PRNumber != prs[0].Number {
		t.Errorf("ticket.PRNumber = %v, want %d recorded from the created PR", got.PRNumber, prs[0].Number)
	}
	if got.PRURL == "" {
		t.Error("ticket.PRURL not recorded")
	}

	if err := s.Drain(ctx); err != nil {
		t.Fatalf("second Drain: %v", err)
	}
	if prs := f.PRsSnapshot(); len(prs) != 1 {
		t.Errorf("PRs after second drain = %d, want still 1", len(prs))
	}
}
