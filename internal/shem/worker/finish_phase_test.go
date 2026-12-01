package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leonp92/golem/internal/blog"
	"github.com/leonp92/golem/internal/evidence"
	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/shem/config"
)

func writeState(t *testing.T, dir, phase, sha string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	body, err := json.Marshal(map[string]string{"phase": phase, "sha": sha})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), body, 0o644); err != nil {
		t.Fatalf("write state: %v", err)
	}
}

func TestFinishWorkPhase(t *testing.T) {
	cfg := &config.Config{NoPush: true}
	claim := &client.ClaimResponse{TicketID: "t-1", Branch: "ticket/t-1"}

	tests := []struct {
		name        string
		localPhase  string
		writeState  bool
		wantMention []string
	}{
		{
			name:        "the agent stopped at the planning gate",
			localPhase:  "plan",
			writeState:  true,
			wantMention: []string{"did not complete", `"plan"`},
		},
		{
			name:        "the agent never ran golem ticket review",
			localPhase:  "implement",
			writeState:  true,
			wantMention: []string{"did not complete", `"implement"`},
		},
		{
			name:        "no local state at all",
			writeState:  false,
			wantMention: []string{"did not complete", "no readable ticket state"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.writeState {
				writeState(t, dir, tt.localPhase, "")
			}
			err := testExecutor(t).finishWorkPhase(context.Background(), cfg, nil, claim, dir, dir, "Implementation", claim.Branch)
			if err == nil {
				t.Fatalf("local phase %q was accepted as finished", tt.localPhase)
			}
			for _, want := range tt.wantMention {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

func TestToOrchestratorPhase(t *testing.T) {
	finished := map[string]bool{
		"review": true, "closed": true,
		"plan": false, "implement": false, "brainstorm": false, "": false,
	}
	for local, want := range finished {
		got := toOrchestratorPhase(local) == "ready-for-review"
		if got != want {
			t.Errorf("toOrchestratorPhase(%q) reads as finished=%v, want %v", local, got, want)
		}
	}
}

func TestFinishWorkPhaseDistinguishesAFailedGate(t *testing.T) {
	cfg := &config.Config{NoPush: true}
	claim := &client.ClaimResponse{TicketID: "t-1", Branch: "ticket/t-1"}

	dir := t.TempDir()
	writeState(t, dir, "needs-attention", "")
	err := testExecutor(t).finishWorkPhase(context.Background(), cfg, nil, claim, dir, dir, "Implementation", claim.Branch)
	if err == nil {
		t.Fatal("a failed gate was treated as success")
	}
	if strings.Contains(err.Error(), "did not complete") {
		t.Errorf("a failed gate is reported as an unfinished run: %v", err)
	}
	for _, want := range []string{"review gate did not pass", "reviewer attestation"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestPromptsDoNotAskTheAgentToRunTheReviewGate(t *testing.T) {
	prompts := map[string]string{
		"implement": buildImplementPrompt("t-1", "ticket/d-t-1", "d"),
		"revise":    buildRevisePrompt("t-1", "ticket/d-t-1", "d", "fb"),
	}
	for name, p := range prompts {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(p, "golem ticket review --ticket") {
				t.Error("the prompt still instructs the agent to run the review gate")
			}
			if !strings.Contains(p, "do NOT run golem ticket review") {
				t.Error("the prompt does not tell the agent the gate is run for it")
			}
			if !strings.Contains(p, "NOT run golem ticket close") {
				t.Error("the close instruction was lost")
			}
		})
	}
}

func TestFinishWorkPhaseKeepsEnvironmentEvidence(t *testing.T) {
	cfg := &config.Config{NoPush: true}
	claim := &client.ClaimResponse{TicketID: "t-1", Branch: "ticket/t-1"}
	dir := t.TempDir()
	writeState(t, dir, "needs-attention", "")
	w, err := blog.NewWriter(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	w.Append(blog.NewEntry("gate", blog.TypeStatus, evidence.EnvironmentMarker+" environment command=\"npm test\" exit=127\nnode: not found"))
	w.Close()
	err = testExecutor(t).finishWorkPhase(context.Background(), cfg, nil, claim, dir, dir, "Implementation", claim.Branch)
	if err == nil || !strings.HasPrefix(err.Error(), evidence.EnvironmentMarker) || !strings.Contains(err.Error(), "node: not found") {
		t.Fatalf("environment evidence lost: %v", err)
	}
	if !humanOnlyFailure(err.Error()) {
		t.Fatal("environment stop must stop automatic repair")
	}
}

func TestFinishWorkPhaseKeepsEnvironmentEvidenceInOverlongGateEntry(t *testing.T) {
	cfg := &config.Config{NoPush: true}
	claim := &client.ClaimResponse{TicketID: "t-1", Branch: "ticket/t-1"}
	dir := t.TempDir()
	writeState(t, dir, "needs-attention", "")
	w, err := blog.NewWriter(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	w.Append(blog.NewEntry("gate", blog.TypeStatus, strings.Repeat("ok \"case\"\n", 1<<18)+evidence.EnvironmentMarker+" environment command=\"npm test\" exit=127\nnode: not found"))
	w.Close()
	err = testExecutor(t).finishWorkPhase(context.Background(), cfg, nil, claim, dir, dir, "Implementation", claim.Branch)
	if err == nil || !strings.HasPrefix(err.Error(), evidence.EnvironmentMarker) || !strings.Contains(err.Error(), "node: not found") {
		t.Fatalf("environment evidence lost: %.300v", err)
	}
}

func TestFinishWorkPhaseKeepsLeadingMarkerInOverlongGateEntry(t *testing.T) {
	cfg := &config.Config{NoPush: true}
	claim := &client.ClaimResponse{TicketID: "t-1", Branch: "ticket/t-1"}
	dir := t.TempDir()
	writeState(t, dir, "needs-attention", "")
	w, err := blog.NewWriter(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	w.Append(blog.NewEntry("gate", blog.TypeStatus, evidence.EnvironmentMarker+" environment command=\"npm test\" exit=127\n"+strings.Repeat("npm ERR! \"x\"\n", 1<<17)+"node: not found"))
	w.Close()
	err = testExecutor(t).finishWorkPhase(context.Background(), cfg, nil, claim, dir, dir, "Implementation", claim.Branch)
	if err == nil || !strings.HasPrefix(err.Error(), evidence.EnvironmentMarker+" environment command=\"npm test\"") || !strings.Contains(err.Error(), "node: not found") {
		t.Fatalf("environment evidence lost: %.300v", err)
	}
}

func TestFinishWorkPhaseIgnoresMarkerQuotedMidLine(t *testing.T) {
	cfg := &config.Config{NoPush: true}
	claim := &client.ClaimResponse{TicketID: "t-1", Branch: "ticket/t-1"}
	dir := t.TempDir()
	writeState(t, dir, "needs-attention", "")
	w, err := blog.NewWriter(filepath.Join(dir, "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	w.Append(blog.NewEntry("gate", blog.TypeStatus, "FAIL: want \""+evidence.EnvironmentMarker+"\" in output"))
	w.Close()
	err = testExecutor(t).finishWorkPhase(context.Background(), cfg, nil, claim, dir, dir, "Implementation", claim.Branch)
	if err == nil || strings.HasPrefix(err.Error(), evidence.EnvironmentMarker) {
		t.Fatalf("a quoted marker stopped repair: %v", err)
	}
}
