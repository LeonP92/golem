package ghsync_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
)

type failingDefaultBranchGH struct {
	*github.Fake
	remaining int
	err       error
	empty     bool
	calls     int
}

func (g *failingDefaultBranchGH) DefaultBranch(ctx context.Context, owner, repo string) (string, error) {
	g.calls++
	if g.remaining > 0 {
		g.remaining--
		if g.empty {
			return "", nil
		}
		return "", g.err
	}
	return g.Fake.DefaultBranch(ctx, owner, repo)
}

func TestCreateTicketUsesTheRepositoryDefaultBranch(t *testing.T) {
	for _, defaultBranch := range []string{"main", "master", "develop", "trunk"} {
		t.Run(defaultBranch, func(t *testing.T) {
			gdb, err := db.Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			repo := newRepo(t, gdb)
			f := github.NewFake()
			f.Default = defaultBranch
			f.AddIssue(github.Issue{Number: 7, Title: "t", Body: "b", State: "open",
				Labels: []string{"golem"}, UpdatedAt: time.Now()})

			if err := ghsync.NewSyncer(gdb, f).IngestRepo(context.Background(), repo); err != nil {
				t.Fatalf("IngestRepo: %v", err)
			}

			var ticket db.Ticket
			if err := gdb.First(&ticket, "issue_number = ?", 7).Error; err != nil {
				t.Fatalf("ingested ticket: %v", err)
			}
			if ticket.BaseBranch != defaultBranch {
				t.Errorf("base_branch = %q, want %q — the pull request would target the wrong branch",
					ticket.BaseBranch, defaultBranch)
			}
		})
	}
}

func TestCreateTicketRetriesWhenDefaultBranchFails(t *testing.T) {
	cases := []struct {
		name  string
		empty bool
	}{
		{name: "DefaultBranch returns an error"},
		{name: "DefaultBranch returns an empty name", empty: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gdb, err := db.Open(":memory:")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			repo := newRepo(t, gdb)
			f := github.NewFake()
			f.Default = "develop"
			f.AddIssue(github.Issue{Number: 7, Title: "t", Body: "b", State: "open",
				Labels: []string{"golem"}, UpdatedAt: time.Now()})
			gh := &failingDefaultBranchGH{
				Fake: f, remaining: 1, empty: tc.empty,
				err: errors.New("403 secondary rate limit"),
			}

			s := ghsync.NewSyncer(gdb, gh)
			if err := s.IngestRepo(context.Background(), repo); err != nil {
				t.Fatalf("IngestRepo: %v", err)
			}

			var n int64
			gdb.Model(&db.Ticket{}).Count(&n)
			if n != 0 {
				var got db.Ticket
				gdb.First(&got)
				t.Fatalf("ticket count = %d (base_branch=%q), want 0 — a ticket must not be created with a guessed base branch",
					n, got.BaseBranch)
			}

			var after db.GitHubRepo
			if err := gdb.First(&after, repo.ID).Error; err != nil {
				t.Fatalf("reload repo: %v", err)
			}
			if !strings.Contains(strings.ToLower(after.LastError), "default branch") {
				t.Errorf("LastError = %q, want it to name the default-branch lookup", after.LastError)
			}
			if after.LastIssueSync != nil {
				t.Errorf("LastIssueSync = %v, want nil — the cursor must not move past an issue that was never applied",
					*after.LastIssueSync)
			}

			if err := s.IngestRepo(context.Background(), repo); err != nil {
				t.Fatalf("second IngestRepo: %v", err)
			}
			var ticket db.Ticket
			if err := gdb.First(&ticket, "issue_number = ?", 7).Error; err != nil {
				t.Fatalf("ticket after retry: %v", err)
			}
			if ticket.BaseBranch != "develop" {
				t.Errorf("base_branch = %q, want develop", ticket.BaseBranch)
			}
			var recovered db.GitHubRepo
			gdb.First(&recovered, repo.ID)
			if recovered.LastError != "" {
				t.Errorf("LastError = %q, want cleared after the successful retry", recovered.LastError)
			}
		})
	}
}
