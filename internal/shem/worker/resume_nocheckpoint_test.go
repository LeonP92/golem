package worker_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/shem/config"
	"github.com/leonp92/golem/internal/shem/worker"
)

type recordingExecutor struct {
	claims chan *client.ClaimResponse
}

func (e *recordingExecutor) RunTicket(_ context.Context, _ *config.Config, _ *client.Client, claim *client.ClaimResponse) error {
	e.claims <- claim
	return nil
}

// Decision: the startup resume of a ticket with no checkpoint (a shem that
// died in its first phase): /api/tickets/resumable used to require a
// checkpoint, so widening it makes nil the normal case for precisely the
// stuck tickets, and an unguarded deref is a panic in a goroutine that takes
// the whole shem down.
func TestWorker_ResumesTicketWithNoCheckpoint(t *testing.T) {
	const ticketID = "uuid-no-checkpoint"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/api/tickets/resumable"):
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode([]client.ClaimResponse{{ //nolint:errcheck
				TicketID:   ticketID,
				Branch:     "ticket/no-checkpoint",
				RepoRemote: "r",
			}})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/register"):
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]uint{"shem_id": 1}) //nolint:errcheck
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	exec := &recordingExecutor{claims: make(chan *client.ClaimResponse, 1)}
	cfg := &config.Config{
		Orchestrator: srv.URL,
		APIKey:       "k",
		Name:         "n",
		Repos: []config.RepoConfig{
			{Path: t.TempDir(), Remote: "r", NormalizedRemote: "r"},
		},
	}
	w := worker.New(cfg, client.New(srv.URL, "k", "test-shem"), exec, testAgentFor(t, cfg))
	go w.Start()
	defer w.Shutdown()

	select {
	case got := <-exec.claims:
		if got.TicketID != ticketID {
			t.Errorf("resumed ticket %q, want %q", got.TicketID, ticketID)
		}
		// Decision: RunTicket branches on this: nil means "start the phase over",
		// non-nil means "skip everything up to here".
		if got.CheckpointPhase != nil {
			t.Errorf("claim reached the executor with checkpoint %q; it must stay nil "+
				"so RunTicket restarts the phase instead of skipping it", *got.CheckpointPhase)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout: a resumable ticket with no checkpoint was never run")
	}
}
