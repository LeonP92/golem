package admin_test

import (
	"context"
	"testing"
	"time"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/admin"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
)

func intPtr(n int) *int { return &n }

// Decision: covers which rows the backfill touches and which it must leave
// alone: tickets left with body_hash = "" by a mid-branch deployment are
// permanently unclaimable, and a quiet issue never heals itself.
func TestBackfillBodyHash(t *testing.T) {
	const desc = "the issue body a human read"
	hash := ghsync.HashDescription(desc)

	tests := []struct {
		name         string
		ticket       db.Ticket
		wantBodyHash string
		wantRepaired bool
	}{
		{
			name: "github-linked row with an empty body_hash is repaired",
			ticket: db.Ticket{
				ID: "t-empty", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "pending-approval", IssueNumber: intPtr(11),
			},
			wantBodyHash: hash,
			wantRepaired: true,
		},
		{
			name: "the S5 shape: approved, hash stamped, body_hash empty",
			ticket: db.Ticket{
				ID: "t-s5", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "unassigned", IssueNumber: intPtr(12),
				IntakeApproved: true, ApprovedBodyHash: hash,
			},
			wantBodyHash: hash,
			wantRepaired: true,
		},
		{
			name: "a row that already has a body_hash is never rewritten",
			ticket: db.Ticket{
				ID: "t-has", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: "something else entirely",
				Phase: "unassigned", IssueNumber: intPtr(13),
				BodyHash: hash,
			},
			wantBodyHash: hash,
			wantRepaired: false,
		},
		{
			name: "a ticket with no linked issue is left alone",
			ticket: db.Ticket{
				ID: "t-local", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "unassigned",
			},
			wantBodyHash: "",
			wantRepaired: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gdb := openTestDB(t)
			if err := gdb.Create(&tc.ticket).Error; err != nil {
				t.Fatalf("seed ticket: %v", err)
			}

			res, err := admin.BackfillBodyHash(gdb, false)
			if err != nil {
				t.Fatalf("BackfillBodyHash: %v", err)
			}
			wantRepaired := 0
			if tc.wantRepaired {
				wantRepaired = 1
			}
			if res.Repaired != wantRepaired {
				t.Errorf("Repaired = %d, want %d", res.Repaired, wantRepaired)
			}

			var got db.Ticket
			if err := gdb.First(&got, "id = ?", tc.ticket.ID).Error; err != nil {
				t.Fatalf("reload: %v", err)
			}
			if got.BodyHash != tc.wantBodyHash {
				t.Errorf("BodyHash = %q, want %q", got.BodyHash, tc.wantBodyHash)
			}
			// Decision: The backfill writes body_hash and nothing else. Writing either
			// of these would make unreviewed text claimable, which is the one
			// thing this tool must never be able to do.
			if got.IntakeApproved != tc.ticket.IntakeApproved {
				t.Errorf("IntakeApproved = %v, want %v (backfill must not touch it)",
					got.IntakeApproved, tc.ticket.IntakeApproved)
			}
			if got.ApprovedBodyHash != tc.ticket.ApprovedBodyHash {
				t.Errorf("ApprovedBodyHash = %q, want %q (backfill must not touch it)",
					got.ApprovedBodyHash, tc.ticket.ApprovedBodyHash)
			}
			if got.Phase != tc.ticket.Phase {
				t.Errorf("Phase = %q, want %q (backfill must not touch it)", got.Phase, tc.ticket.Phase)
			}
		})
	}
}

func TestBackfillBodyHashDryRunWritesNothing(t *testing.T) {
	gdb := openTestDB(t)
	if err := gdb.Create(&db.Ticket{
		ID: "t1", RepoRemote: "https://github.com/org/repo", Title: "t", Branch: "b",
		Description: "body", Phase: "pending-approval", IssueNumber: intPtr(11),
	}).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	dry, err := admin.BackfillBodyHash(gdb, true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if dry.Repaired != 1 {
		t.Fatalf("dry run Repaired = %d, want 1", dry.Repaired)
	}
	var got db.Ticket
	gdb.First(&got, "id = ?", "t1")
	if got.BodyHash != "" {
		t.Fatalf("dry run wrote BodyHash = %q, want it untouched", got.BodyHash)
	}

	wet, err := admin.BackfillBodyHash(gdb, false)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if wet.Repaired != dry.Repaired {
		t.Errorf("apply repaired %d rows, dry run predicted %d", wet.Repaired, dry.Repaired)
	}
}

// Decision: TestBackfillBodyHashIsIdempotent: a second run must find nothing to do,
// so an operator who is unsure whether it already ran can just run it again.
func TestBackfillBodyHashIsIdempotent(t *testing.T) {
	gdb := openTestDB(t)
	if err := gdb.Create(&db.Ticket{
		ID: "t1", RepoRemote: "https://github.com/org/repo", Title: "t", Branch: "b",
		Description: "body", Phase: "pending-approval", IssueNumber: intPtr(11),
	}).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	if _, err := admin.BackfillBodyHash(gdb, false); err != nil {
		t.Fatalf("first run: %v", err)
	}
	second, err := admin.BackfillBodyHash(gdb, false)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if second.Repaired != 0 {
		t.Errorf("second run repaired %d rows, want 0", second.Repaired)
	}
}

func TestBackfillBodyHashMakesTheS5TicketClaimableAgain(t *testing.T) {
	gdb := openTestDB(t)
	const desc = "reviewed text"
	if err := gdb.Create(&db.Ticket{
		ID: "t1", RepoRemote: "https://github.com/org/repo", Title: "t", Branch: "b",
		Description: desc, Phase: "unassigned", IssueNumber: intPtr(11),
		IntakeApproved: true, ApprovedBodyHash: ghsync.HashDescription(desc),
	}).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	var before int64
	gdb.Model(&db.Ticket{}).
		Where("issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash)").
		Count(&before)
	if before != 0 {
		t.Fatalf("the stuck ticket already satisfies the claim predicate (%d); nothing to prove", before)
	}

	if _, err := admin.BackfillBodyHash(gdb, false); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	var after int64
	gdb.Model(&db.Ticket{}).
		Where("issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash)").
		Count(&after)
	if after != 1 {
		t.Fatalf("ticket still fails the claim predicate after the backfill (%d), want 1", after)
	}
}

// Decision: couples the backfill to ingest: if it hashed different bytes it
// would write a value the gate rejects while reporting success. Run a real
// ingest, blank the column, run the backfill, and require the byte-identical
// value.
func TestBackfillWritesExactlyWhatIngestWouldHave(t *testing.T) {
	tests := []struct {
		name  string
		title string
		body  string
	}{
		{name: "title and body", title: "Add rate limiting", body: "on the login endpoint"},
		{name: "title only", title: "Add a --json flag", body: ""},
		{name: "body with blank lines", title: "Flaky test", body: "first\n\nsecond"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gdb := openTestDB(t)
			repo := db.GitHubRepo{
				RepoRemote: "https://github.com/org/repo",
				Owner:      "org", Name: "repo", Enabled: true, Label: "golem",
			}
			if err := gdb.Create(&repo).Error; err != nil {
				t.Fatalf("seed repo: %v", err)
			}
			f := github.NewFake()
			f.Default = "main"
			f.AddIssue(github.Issue{
				Number: 7, Title: tc.title, Body: tc.body, State: "open",
				UpdatedAt: time.Now(), Labels: []string{"golem"},
			})
			if err := ghsync.NewSyncer(gdb, f).IngestRepo(context.Background(), &repo); err != nil {
				t.Fatalf("IngestRepo: %v", err)
			}

			var ingested db.Ticket
			if err := gdb.First(&ingested).Error; err != nil {
				t.Fatalf("load ticket: %v", err)
			}
			if ingested.BodyHash == "" {
				t.Fatal("ingest wrote no body_hash; this test has nothing to compare against")
			}

			if err := gdb.Model(&db.Ticket{}).Where("id = ?", ingested.ID).
				Update("body_hash", "").Error; err != nil {
				t.Fatalf("blank body_hash: %v", err)
			}

			res, err := admin.BackfillBodyHash(gdb, false)
			if err != nil {
				t.Fatalf("BackfillBodyHash: %v", err)
			}
			if res.Repaired != 1 {
				t.Fatalf("Repaired = %d, want 1", res.Repaired)
			}

			var repaired db.Ticket
			if err := gdb.First(&repaired, "id = ?", ingested.ID).Error; err != nil {
				t.Fatalf("reload: %v", err)
			}
			if repaired.BodyHash != ingested.BodyHash {
				t.Errorf("backfill wrote %q, ingest had written %q — the gate compares "+
					"against this and would refuse the ticket",
					repaired.BodyHash, ingested.BodyHash)
			}
			if repaired.BodyHash != ghsync.HashDescription(repaired.Description) {
				t.Error("backfilled body_hash does not hash the row's own description")
			}
		})
	}
}

// Decision: an approved ticket from a build with intake_approved but no hash
// columns migrates with empty hashes; the claim predicate refuses it and no
// human action clears intake_approved, so the backfill performs applyIssue's
// re-gate: back to pending-approval for one human re-read. It approves
// nothing.
func TestBackfillRegatesTheMigratedApprovalWithNoHash(t *testing.T) {
	const desc = "TEXT NOBODY BOUND AN APPROVAL TO"
	shemID := uint(7)

	tests := []struct {
		name    string
		ticket  db.Ticket
		wantRe  bool
		wantPh  string
		wantApp bool
	}{
		{
			name: "unclaimed F1 shape is re-gated",
			ticket: db.Ticket{
				ID: "f1-unclaimed", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "unassigned", IssueNumber: intPtr(77), IntakeApproved: true,
			},
			wantRe: true, wantPh: "pending-approval", wantApp: false,
		},
		{
			name: "claimed F1 shape is left to the running shem",
			ticket: db.Ticket{
				ID: "f1-claimed", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "implement", IssueNumber: intPtr(78), IntakeApproved: true,
				AssignedShem: &shemID,
			},
			wantRe: false, wantPh: "implement", wantApp: true,
		},
		{
			name: "closed F1 shape stays closed",
			ticket: db.Ticket{
				ID: "f1-closed", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "closed", IssueNumber: intPtr(79), IntakeApproved: true,
			},
			wantRe: false, wantPh: "closed", wantApp: true,
		},
		{
			name: "a real approval is not disturbed",
			ticket: db.Ticket{
				ID: "f1-real", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "unassigned", IssueNumber: intPtr(80), IntakeApproved: true,
				ApprovedBodyHash: ghsync.HashDescription(desc),
				BodyHash:         ghsync.HashDescription(desc),
			},
			wantRe: false, wantPh: "unassigned", wantApp: true,
		},
		{
			name: "a web-form ticket has no provenance to re-gate",
			ticket: db.Ticket{
				ID: "f1-webform", RepoRemote: "https://github.com/org/repo",
				Title: "t", Branch: "b", Description: desc,
				Phase: "unassigned", IntakeApproved: true,
			},
			wantRe: false, wantPh: "unassigned", wantApp: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gdb := openTestDB(t)
			if err := gdb.Create(&tt.ticket).Error; err != nil {
				t.Fatalf("seed: %v", err)
			}
			res, err := admin.BackfillBodyHash(gdb, false)
			if err != nil {
				t.Fatalf("backfill: %v", err)
			}
			wantRegated := 0
			if tt.wantRe {
				wantRegated = 1
			}
			if res.Regated != wantRegated {
				t.Errorf("Regated = %d, want %d", res.Regated, wantRegated)
			}
			var got db.Ticket
			if err := gdb.First(&got, "id = ?", tt.ticket.ID).Error; err != nil {
				t.Fatalf("re-read: %v", err)
			}
			if got.Phase != tt.wantPh {
				t.Errorf("phase = %q, want %q", got.Phase, tt.wantPh)
			}
			if got.IntakeApproved != tt.wantApp {
				t.Errorf("intake_approved = %v, want %v", got.IntakeApproved, tt.wantApp)
			}
			if tt.wantRe && got.ApprovedBodyHash != "" {
				t.Errorf("approved_body_hash = %q, want cleared", got.ApprovedBodyHash)
			}
		})
	}
}

// Decision: after the backfill the stranded row is back in the state the
// Approve control can act on: body_hash stamped from its description and
// intake_approved false so actionStart's WHERE matches.
func TestBackfillRegateLeavesTheTicketApprovableAgain(t *testing.T) {
	gdb := openTestDB(t)
	const desc = "text the F1 upgrade left unbound"
	if err := gdb.Create(&db.Ticket{
		ID: "f1-recover", RepoRemote: "https://github.com/org/repo",
		Title: "t", Branch: "b", Description: desc, Phase: "unassigned",
		IssueNumber: intPtr(81), IntakeApproved: true,
	}).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}

	var claimable int64
	gdb.Model(&db.Ticket{}).
		Where("id = ? AND (issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash))", "f1-recover").
		Count(&claimable)
	if claimable != 0 {
		t.Fatalf("the migrated row satisfies the claim predicate before the repair; nothing to prove")
	}

	if _, err := admin.BackfillBodyHash(gdb, false); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	var got db.Ticket
	if err := gdb.First(&got, "id = ?", "f1-recover").Error; err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if got.IntakeApproved {
		t.Error("intake_approved still true; actionStart will refuse with errNotStartable")
	}
	if got.Phase != "pending-approval" {
		t.Errorf("phase = %q, want pending-approval", got.Phase)
	}
	if got.BodyHash != ghsync.HashDescription(got.Description) {
		t.Errorf("body_hash = %q, want H(description) = %q; actionStart would refuse with errStaleReview",
			got.BodyHash, ghsync.HashDescription(got.Description))
	}
}

// Decision: pins the line the subcommand prints, because the release note
// quotes it verbatim.
func TestBackfillResultString(t *testing.T) {
	tests := []struct {
		name string
		res  admin.BackfillResult
		want string
	}{
		{
			name: "dry run",
			res:  admin.BackfillResult{Scanned: 4, Repaired: 4, Regated: 2, DryRun: true},
			want: "backfill body_hash: scanned 4 ticket(s), would repair 4, would return 2 unbound approval(s) for re-review",
		},
		{
			name: "applied",
			res:  admin.BackfillResult{Scanned: 4, Repaired: 4, Regated: 2},
			want: "backfill body_hash: scanned 4 ticket(s), repaired 4, returned 2 unbound approval(s) for re-review",
		},
		{
			name: "nothing to do",
			res:  admin.BackfillResult{},
			want: "backfill body_hash: scanned 0 ticket(s), repaired 0, returned 0 unbound approval(s) for re-review",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.res.String(); got != tt.want {
				t.Errorf("String() = %q,\n            want %q", got, tt.want)
			}
		})
	}
}
