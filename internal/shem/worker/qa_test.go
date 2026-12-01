package worker

import (
	"context"
	"github.com/leonp92/golem/internal/agentrunner"
	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/ticket"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQAEvidenceForKeepsOnlyTheCurrentHead(t *testing.T) {
	dir := t.TempDir()
	if got := qaEvidenceFor(dir, "abc"); got != "" {
		t.Errorf("no file must give no evidence, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, qaEvidenceFile), []byte("## QA evidence at head=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := qaEvidenceFor(dir, "abc"); !strings.Contains(got, "head=abc") {
		t.Errorf("matching head lost its evidence: %q", got)
	}
	if got := qaEvidenceFor(dir, "def"); got != "" {
		t.Errorf("evidence for another head must be dropped, got %q", got)
	}
}

func TestQAConfigIsOffWithoutAConfigFile(t *testing.T) {
	if cfg := qaConfig(t.TempDir()); cfg.Enabled || cfg.AfterReview {
		t.Errorf("missing config must leave QA off, got %+v", cfg)
	}
}

func TestQAConfigReadsTheQABlock(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".golem"), 0o755); err != nil {
		t.Fatal(err)
	}
	yml := "backend: claude-code\nqa:\n  enabled: true\n  after_review: true\n"
	if err := os.WriteFile(filepath.Join(repo, ".golem", "config.yaml"), []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg := qaConfig(repo); !cfg.Enabled || !cfg.AfterReview {
		t.Errorf("qa block not read: %+v", cfg)
	}
}

func TestQAPromptAndTesterEvidence(t *testing.T) {
	repo, _, _, _ := pushFixture(t)
	base := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repo, "feature.sh"), []byte("echo feature\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "feature.sh")
	git(t, repo, "commit", "-m", "feature")
	head := strings.TrimSpace(git(t, repo, "rev-parse", "HEAD"))
	ticketDir := t.TempDir()
	state := ticket.State{ID: "q", BranchBaseSHA: base}
	if err := state.Save(ticketDir); err != nil {
		t.Fatal(err)
	}
	claim := &client.ClaimResponse{Description: "feature criteria"}
	prompt, err := buildQAPrompt(context.Background(), claim, repo, repo, ticketDir, head)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"QA Role", "SCENARIO:", head, "+echo feature", "feature criteria"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("qa prompt lacks %q", want)
		}
	}

	// The tester sees QA evidence recorded at this head, and only this head.
	if err := os.WriteFile(filepath.Join(ticketDir, qaEvidenceFile), []byte("## QA evidence at head="+head+"\nqa-marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tp, err := buildTesterPrompt(context.Background(), "tester role", claim, repo, ticketDir, head)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tp, "qa-marker") {
		t.Error("tester prompt lacks the QA evidence")
	}
}

// scriptedAdapter answers each agent by the role text in its prompt.
type scriptedAdapter struct {
	agentrunner.Adapter
	propose, worker, qa string
}

func (scriptedAdapter) Name() string { return "scripted" }

func (a scriptedAdapter) RunPhase(_ context.Context, _, prompt string, out io.Writer, _ string) error {
	reply := a.propose
	switch {
	case strings.Contains(prompt, "Worker reply to QA"):
		reply = a.worker
	case strings.Contains(prompt, "RESPONSE: REVISE"):
		reply = a.qa
	}
	_, err := io.WriteString(out, reply)
	return err
}

func runQAFixture(t *testing.T, ad scriptedAdapter, testerOn bool) (string, error) {
	t.Helper()
	repo, worktree, _, _ := pushFixture(t)
	base := strings.TrimSpace(git(t, repo, "rev-parse", "main"))
	ticketDir := filepath.Dir(worktree)
	state := ticket.State{ID: "t1", BranchBaseSHA: base}
	if err := state.Save(ticketDir); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{}") }))
	defer srv.Close()
	e := &GolemExecutor{Agent: &Agent{Adapter: ad}}
	claim := &client.ClaimResponse{TicketID: "t1-aaaaaaaa", Description: "smoke", TesterRequired: testerOn}
	err := e.runQAStage(context.Background(), client.New(srv.URL, "k", "s"), claim, repo, ticketDir, "m")
	head := strings.TrimSpace(git(t, worktree, "rev-parse", "HEAD"))
	return qaEvidenceFor(ticketDir, head), err
}

func TestQAExchange(t *testing.T) {
	tests := []struct {
		name         string
		ad           scriptedAdapter
		wantErr      bool
		wantEvidence string
		noTester     bool
	}{
		{"all pass needs no exchange",
			scriptedAdapter{propose: "SCENARIO: ok | true"}, false, "all scenarios passed", false},
		{"worker agrees: failure goes to the tester as evidence",
			scriptedAdapter{propose: "SCENARIO: bad | exit 1", worker: "VERDICT: AGREE\nthe code is wrong"}, false, "agrees", false},
		{"worker agrees and no tester will judge it: a person decides",
			scriptedAdapter{propose: "SCENARIO: bad | exit 1", worker: "VERDICT: AGREE"}, true, "agrees", true},
		{"worker disputes and QA drops",
			scriptedAdapter{propose: "SCENARIO: bad | exit 1", worker: "VERDICT: DISPUTE\nwrong port", qa: "RESPONSE: DROP"}, false, "dropped", false},
		{"worker disputes and QA revises to a passing scenario",
			scriptedAdapter{propose: "SCENARIO: bad | exit 1", worker: "VERDICT: DISPUTE", qa: "RESPONSE: REVISE\nSCENARIO: fixed | true"}, false, "revised", false},
		{"worker disputes and QA holds: a person decides",
			scriptedAdapter{propose: "SCENARIO: bad | exit 1", worker: "VERDICT: DISPUTE", qa: "RESPONSE: HOLD"}, true, "stands by", false},
		{"revised scenario still failing runs out of rounds",
			scriptedAdapter{propose: "SCENARIO: bad | exit 1", worker: "VERDICT: DISPUTE", qa: "RESPONSE: REVISE\nSCENARIO: still | exit 2"}, true, "still failing", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evidence, err := runQAFixture(t, tt.ad, !tt.noTester)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if !strings.Contains(evidence, tt.wantEvidence) {
				t.Errorf("evidence lacks %q:\n%s", tt.wantEvidence, evidence)
			}
		})
	}
}
