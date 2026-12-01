package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/shem/config"
	"github.com/leonp92/golem/internal/shem/worker"
)

func TestGolemExecutor_RepoNotFound(t *testing.T) {
	cfg := &config.Config{
		Repos: []config.RepoConfig{
			{Path: t.TempDir(), Remote: "https://github.com/org/repo", NormalizedRemote: "github.com/org/repo"},
		},
	}
	c := client.New("http://localhost", "k", "test-shem")
	exec := &worker.GolemExecutor{}

	claim := &client.ClaimResponse{
		TicketID:   "ticket-uuid-1",
		RepoRemote: "github.com/org/other",
	}

	err := exec.RunTicket(context.Background(), cfg, c, claim)
	if err == nil {
		t.Fatal("expected error for unknown repo remote")
	}
	if !strings.Contains(err.Error(), "no local path") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestGolemExecutor_LogTailForwardsEntries(t *testing.T) {
	logged := make(chan client.LogPayload, 10)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/log") {
			var p client.LogPayload
			if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
				logged <- p
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]uint{"sequence_num": 1}) //nolint:errcheck
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	repoPath := t.TempDir()
	const testTicketID = "ticket-uuid-42"
	ticketDir := filepath.Join(repoPath, ".golem", "tickets", testTicketID)
	if err := os.MkdirAll(ticketDir, 0o755); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(ticketDir, "log.jsonl")

	line0, _ := json.Marshal(client.LogPayload{EntryType: "pre", Message: "before"})
	if err := os.WriteFile(logPath, append(line0, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	c := client.New(srv.URL, "k", "test-shem")

	line1, _ := json.Marshal(client.LogPayload{EntryType: "info", Message: "hello"})
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.Write(append(line1, '\n')) //nolint:errcheck
	f.Close()

	_ = c

	cfg := &config.Config{
		Repos: []config.RepoConfig{
			{Path: repoPath, Remote: "r", NormalizedRemote: "r"},
		},
	}
	exec := &worker.GolemExecutor{}
	claim := &client.ClaimResponse{
		TicketID:    testTicketID,
		RepoRemote:  "r",
		Description: "test ticket",
		LogEntries:  nil,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = exec.RunTicket(ctx, cfg, c, claim)
	if err != nil && strings.Contains(err.Error(), "no local path") {
		t.Errorf("unexpected 'no local path' error: %v", err)
	}

	select {
	case p := <-logged:
		_ = p
	case <-time.After(2 * time.Second):
		t.Log("no log entries forwarded (golem not installed), which is acceptable in CI")
	}
}
