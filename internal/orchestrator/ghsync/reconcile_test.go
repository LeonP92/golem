package ghsync_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"gorm.io/gorm"
)

func seedTicketOnly(t *testing.T, gdb *gorm.DB, phase string) {
	t.Helper()
	tk := db.Ticket{ID: "t1", RepoRemote: "https://github.com/org/repo",
		Title: "t", Branch: "ticket/t-t1", BaseBranch: "main", Description: "d",
		Phase: phase, IssueNumber: intPtr(7)}
	if err := gdb.Create(&tk).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}
}

func TestReconcileAppliesPhaseLabel(t *testing.T) {
	tests := []struct {
		name          string
		phase         string
		initialLabels []string
		wantPresent   []string
		wantAbsent    []string
	}{
		{
			name:          "restores a missing phase label",
			phase:         "implement",
			initialLabels: []string{"golem"},
			wantPresent:   []string{"golem:implement", "golem"},
		},
		{
			name:          "replaces a stale phase label without touching foreign labels",
			phase:         "implement",
			initialLabels: []string{"golem", "golem:plan", "bug"},
			wantPresent:   []string{"golem:implement", "golem", "bug"},
			wantAbsent:    []string{"golem:plan"},
		},
		{
			name:          "applies golem:pending-approval for a ticket still gated on human review",
			phase:         "pending-approval",
			initialLabels: []string{"golem"},
			wantPresent:   []string{"golem:pending-approval", "golem"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gdb, err := db.Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			repo := newRepo(t, gdb)
			seedTicketOnly(t, gdb, tt.phase)

			f := github.NewFake()
			f.AddIssue(github.Issue{Number: 7, State: "open", Labels: tt.initialLabels})

			s := ghsync.NewSyncer(gdb, f)
			if err := s.ReconcileRepo(context.Background(), repo); err != nil {
				t.Fatalf("ReconcileRepo: %v", err)
			}

			issue, ok := f.IssueByNumber(7)
			if !ok {
				t.Fatal("issue 7 vanished")
			}
			for _, want := range tt.wantPresent {
				if !issue.HasLabel(want) {
					t.Errorf("missing label %q; have %v", want, issue.Labels)
				}
			}
			for _, notWant := range tt.wantAbsent {
				if issue.HasLabel(notWant) {
					t.Errorf("unexpected label %q present; have %v", notWant, issue.Labels)
				}
			}
		})
	}
}

func TestReconcileClosesIssueForClosedTicket(t *testing.T) {
	tests := []struct {
		name             string
		initialState     string
		wantStateChanged bool
	}{
		{name: "open issue is closed to match the ticket", initialState: "open", wantStateChanged: true},
		{name: "already-closed issue is left alone", initialState: "closed", wantStateChanged: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gdb, err := db.Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			repo := newRepo(t, gdb)
			seedTicketOnly(t, gdb, "closed")

			f := github.NewFake()
			f.AddIssue(github.Issue{Number: 7, State: tt.initialState,
				Labels: []string{"golem", "golem:plan"}})

			s := ghsync.NewSyncer(gdb, f)
			if err := s.ReconcileRepo(context.Background(), repo); err != nil {
				t.Fatalf("ReconcileRepo: %v", err)
			}

			issue, _ := f.GetIssue(context.Background(), "org", "repo", 7)
			if issue.State != "closed" {
				t.Errorf("issue state = %q, want closed", issue.State)
			}
			if !issue.HasLabel("golem:plan") || !issue.HasLabel("golem") {
				t.Errorf("labels = %v, want golem:plan and golem to survive — "+
					"closing a ticket must never touch labels", issue.Labels)
			}

			called := false
			for _, c := range f.CallsSnapshot() {
				if c == "SetIssueState" {
					called = true
				}
			}
			if called != tt.wantStateChanged {
				t.Errorf("SetIssueState called = %v, want %v", called, tt.wantStateChanged)
			}
		})
	}
}

func TestReconcileNeverSendsOneShotEvents(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo := newRepo(t, gdb)
	seedTicketOnly(t, gdb, "implement")

	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, State: "open", Labels: []string{"golem", "golem:plan"}})

	s := ghsync.NewSyncer(gdb, f)
	if err := s.ReconcileRepo(context.Background(), repo); err != nil {
		t.Fatalf("ReconcileRepo: %v", err)
	}

	if got := f.CommentsFor(7); len(got) != 0 {
		t.Errorf("comments = %v, want none — comments are outbox-owned, not reconcilable", got)
	}
	if got := f.PRsSnapshot(); len(got) != 0 {
		t.Errorf("pull requests = %v, want none — PRs are outbox-owned, not reconcilable", got)
	}
	for _, c := range f.CallsSnapshot() {
		if c == "CreateComment" || c == "CreatePullRequest" {
			t.Errorf("reconcile called %s — comments and PRs must never be re-sent by reconcile", c)
		}
	}
}

func TestReconcileLogsLabelRemovalButKeepsReconciling(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo := newRepo(t, gdb)
	seedTicketOnly(t, gdb, "implement")

	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, State: "open", Labels: []string{}})

	s := ghsync.NewSyncer(gdb, f)
	if err := s.ReconcileRepo(context.Background(), repo); err != nil {
		t.Fatalf("ReconcileRepo: %v", err)
	}

	var got db.Ticket
	if err := gdb.First(&got, "id = ?", "t1").Error; err != nil {
		t.Fatalf("load ticket: %v", err)
	}
	if got.Phase != "implement" {
		t.Errorf("phase = %q, want implement — removing the trigger label must not cancel work", got.Phase)
	}

	issue, _ := f.GetIssue(context.Background(), "org", "repo", 7)
	if !issue.HasLabel("golem:implement") {
		t.Error("golem:implement not applied despite the missing trigger label — removal must not halt reconciliation")
	}
}

func TestReconcileNeverTouchesIntakeGateFields(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo := newRepo(t, gdb)

	bodyHash := ghsync.HashDescription("some body")
	tk := db.Ticket{
		ID: "t1", RepoRemote: "https://github.com/org/repo",
		Title: "t", Branch: "ticket/t-t1", BaseBranch: "main",
		Description: "some body", Phase: "pending-approval",
		IssueNumber:      intPtr(7),
		IntakeApproved:   false,
		ApprovedBodyHash: "",
		BodyHash:         bodyHash,
	}
	if err := gdb.Create(&tk).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, State: "open", Labels: []string{"golem"}})

	s := ghsync.NewSyncer(gdb, f)
	if err := s.ReconcileRepo(context.Background(), repo); err != nil {
		t.Fatalf("ReconcileRepo: %v", err)
	}

	var got db.Ticket
	if err := gdb.First(&got, "id = ?", "t1").Error; err != nil {
		t.Fatalf("load ticket: %v", err)
	}
	if got.Phase != "pending-approval" {
		t.Errorf("phase = %q, want pending-approval — reconcile must never release a gated ticket", got.Phase)
	}
	if got.IntakeApproved {
		t.Error("IntakeApproved = true — reconcile must never touch the intake gate")
	}
	if got.ApprovedBodyHash != "" {
		t.Errorf("ApprovedBodyHash = %q, want empty — reconcile must never touch it", got.ApprovedBodyHash)
	}
	if got.BodyHash != bodyHash {
		t.Errorf("BodyHash = %q, want unchanged %q — reconcile must never touch it", got.BodyHash, bodyHash)
	}

	issue, _ := f.GetIssue(context.Background(), "org", "repo", 7)
	if !issue.HasLabel("golem:pending-approval") {
		t.Error("golem:pending-approval not applied to a gated ticket's issue")
	}
}

func TestReconcileTicketFailureDoesNotAbortRepo(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo := newRepo(t, gdb)
	seedTicketOnly(t, gdb, "implement")

	missing := db.Ticket{ID: "t2", RepoRemote: "https://github.com/org/repo",
		Title: "gone", Branch: "ticket/gone-t2", BaseBranch: "main",
		Description: "d", Phase: "implement", IssueNumber: intPtr(99)}
	if err := gdb.Create(&missing).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}

	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, State: "open", Labels: []string{"golem"}})

	s := ghsync.NewSyncer(gdb, f)
	if err := s.ReconcileRepo(context.Background(), repo); err != nil {
		t.Fatalf("ReconcileRepo: want nil despite one ticket's issue lookup failing, got %v", err)
	}

	issue, _ := f.GetIssue(context.Background(), "org", "repo", 7)
	if !issue.HasLabel("golem:implement") {
		t.Error("the other ticket was not reconciled after an unrelated ticket's issue lookup failed")
	}
}

func TestReconcileWrapsQueryError(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo := newRepo(t, gdb)
	if err := gdb.Exec("DROP TABLE tickets").Error; err != nil {
		t.Fatalf("drop table: %v", err)
	}

	s := ghsync.NewSyncer(gdb, github.NewFake())
	err = s.ReconcileRepo(context.Background(), repo)
	if err == nil {
		t.Fatal("ReconcileRepo: want error after tickets table dropped, got nil")
	}
	if !strings.Contains(err.Error(), "query linked tickets") {
		t.Errorf("error = %q, want it to mention %q", err.Error(), "query linked tickets")
	}
}

func TestIngestRepoAppliesReconcileAfterSuccess(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	repo := newRepo(t, gdb)
	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, Title: "t", Body: "d", State: "open",
		UpdatedAt: time.Now(), Labels: []string{"golem"}})

	s := ghsync.NewSyncer(gdb, f)
	if err := s.IngestRepo(context.Background(), repo); err != nil {
		t.Fatalf("IngestRepo: %v", err)
	}

	issue, _ := f.GetIssue(context.Background(), "org", "repo", 7)
	if !issue.HasLabel("golem:pending-approval") {
		t.Error("IngestRepo did not reconcile the newly created ticket's phase label")
	}
}

func TestIngestRepoStillReconcilesAfterPartialFailure(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := gdb.Exec(`
CREATE TRIGGER golem_test_fail_insert_reconcile
BEFORE INSERT ON tickets
WHEN NEW.title = 'boom-title'
BEGIN
    SELECT RAISE(ABORT, 'simulated write failure');
END;
`).Error; err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	repo := newRepo(t, gdb)

	older := time.Now().Add(-time.Hour)
	newer := time.Now()
	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 1, Title: "boom-title", State: "open",
		UpdatedAt: older, Labels: []string{"golem"}})
	f.AddIssue(github.Issue{Number: 2, Title: "ok-title", State: "open",
		UpdatedAt: newer, Labels: []string{"golem"}})

	s := ghsync.NewSyncer(gdb, f)
	if err := s.IngestRepo(context.Background(), repo); err != nil {
		t.Fatalf("IngestRepo: %v", err)
	}

	var got db.GitHubRepo
	if err := gdb.First(&got, repo.ID).Error; err != nil {
		t.Fatalf("reload repo: %v", err)
	}
	if got.LastIssueSync != nil {
		t.Errorf("LastIssueSync = %v, want nil — a partial failure must still not advance the cursor with reconcile wired in", *got.LastIssueSync)
	}

	issue, _ := f.GetIssue(context.Background(), "org", "repo", 2)
	if !issue.HasLabel("golem:pending-approval") {
		t.Error("the successfully-ingested ticket was not reconciled after a partial page failure")
	}
}

func TestIngestRepoReconcilesOnNotModifiedOnlyWhenOutboxIsParked(t *testing.T) {
	tests := []struct {
		name               string
		seedParkedRow      bool
		wantGetIssueCalled bool
	}{
		{name: "no parked outbox rows: reconcile is skipped", seedParkedRow: false, wantGetIssueCalled: false},
		{name: "a parked outbox row: reconcile still runs despite the 304", seedParkedRow: true, wantGetIssueCalled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gdb, err := db.Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			repo := newRepo(t, gdb)
			cursor := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := gdb.Model(repo).Updates(map[string]any{
				"last_issue_sync": cursor, "etag": "match-me",
			}).Error; err != nil {
				t.Fatalf("seed cursor/etag: %v", err)
			}
			repo.LastIssueSync = &cursor
			repo.ETag = "match-me"

			seedTicketOnly(t, gdb, "implement")

			if tt.seedParkedRow {
				row := db.GitHubOutbox{
					TicketID: "t1", Kind: ghsync.KindLabel,
					Payload:        `{"phase":"implement"}`,
					IdempotencyKey: ghsync.LabelKey("t1", "implement", 1),
					Attempts:       ghsync.MaxAttempts,
					NextAttempt:    time.Now().Add(-time.Hour),
				}
				if err := gdb.Create(&row).Error; err != nil {
					t.Fatalf("seed parked outbox row: %v", err)
				}
			}

			f := github.NewFake()
			f.ETag = "match-me"
			f.AddIssue(github.Issue{Number: 7, Title: "t", State: "open",
				UpdatedAt: time.Now(), Labels: []string{"golem"}})

			s := ghsync.NewSyncer(gdb, f)
			if err := s.IngestRepo(context.Background(), repo); err != nil {
				t.Fatalf("IngestRepo: %v", err)
			}

			called := false
			for _, c := range f.CallsSnapshot() {
				if c == "GetIssue" {
					called = true
				}
			}
			if called != tt.wantGetIssueCalled {
				t.Errorf("GetIssue called = %v, want %v", called, tt.wantGetIssueCalled)
			}
		})
	}
}
