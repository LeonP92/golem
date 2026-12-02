package worker

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leonp92/golem/internal/agentenv"
	"github.com/leonp92/golem/internal/evidence"
	"github.com/leonp92/golem/internal/failure"
	"github.com/leonp92/golem/internal/models"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/shem/config"
	"github.com/leonp92/golem/internal/ticket"
)

type Executor interface {
	RunTicket(ctx context.Context, cfg *config.Config, c *client.Client, claim *client.ClaimResponse) error
}

type Worker struct {
	cfg          *config.Config
	client       *client.Client
	executor     Executor
	diagnoser    Diagnoser
	agent        *Agent
	wsc          *client.WSClient
	stop         chan struct{}
	mu           sync.Mutex
	running      map[string]context.CancelFunc
	breaker      *limitBreaker
	migrateTried map[string]time.Time
	migrating    atomic.Bool
	afterCapture func()
	remoteHas    func(ctx context.Context, repoPath, remote, branch, sha string) bool

	graphBuildMu sync.Mutex
}

func New(cfg *config.Config, c *client.Client, exec Executor, agent *Agent) *Worker {
	return &Worker{
		cfg:       cfg,
		client:    c,
		executor:  exec,
		agent:     agent,
		stop:      make(chan struct{}),
		running:   make(map[string]context.CancelFunc),
		breaker:   newLimitBreaker(),
		remoteHas: remoteHasCheckpoint,
	}
}

func (w *Worker) backend() string {
	if w.agent == nil || w.agent.Adapter == nil {
		return ""
	}
	return w.agent.Adapter.Name()
}

func (w *Worker) held() bool { return w.breaker.limited(w.backend()) }

func (w *Worker) syncLimit() {
	if until, err := w.client.BackendLimit(); err != nil {
		log.Printf("worker: backend limit: %v", err)
	} else if !until.IsZero() {
		w.breaker.trip(w.backend(), until)
	}
}

func (w *Worker) maxConcurrent() int {
	if w.cfg.MaxConcurrent > 0 {
		return w.cfg.MaxConcurrent
	}
	return 1
}

func (w *Worker) SetWSClient(wsc *client.WSClient) {
	w.wsc = wsc
}

func (w *Worker) Start() {
	repos := make([]string, len(w.cfg.Repos))
	for i, r := range w.cfg.Repos {
		repos[i] = r.NormalizedRemote
	}

	log.Printf("worker: registering with orchestrator (repos: %v)", repos)
	if _, err := w.client.Register(w.cfg.Name, repos, w.agent.Adapter.Name(), w.agent.Catalog); err != nil {
		log.Printf("worker: register error: %v", err)
	}
	w.syncLimit()

	assigned, assignedErr := w.client.GetAssigned()
	resumable, resumableErr := w.client.GetResumable()

	if assignedErr != nil {
		log.Printf("worker: get assigned error: %v", assignedErr)
	}
	if resumableErr != nil {
		log.Printf("worker: get resumable error: %v", resumableErr)
	}

	if len(assigned) == 0 {
		log.Printf("worker: no assigned tickets, waiting for work")
	} else {
		resumableIDs := make(map[string]bool, len(resumable))
		for _, r := range resumable {
			resumableIDs[r.TicketID] = true
		}
		log.Printf("worker: %d assigned ticket(s) on startup:", len(assigned))
		for _, t := range assigned {
			switch {
			case resumableIDs[t.TicketID]:
				log.Printf("worker:   %s — phase: %s — will resume", t.TicketID, t.Phase)
			case t.Phase == "revising":
				log.Printf("worker:   %s — phase: %s — will revise", t.TicketID, t.Phase)
			default:
				log.Printf("worker:   %s — phase: %s — waiting (no action needed)", t.TicketID, t.Phase)
			}
		}
	}

	for _, claim := range resumable {
		go w.tryResumeTicket(claim)
	}
	w.reviseAssigned(assigned)
	w.integrateAssigned(assigned)
	w.pollAttention()

	log.Printf("worker: poll loop started")
	go w.pollLoop()
}

func (w *Worker) reviseAssigned(assigned []client.AssignedTicket) {
	for _, t := range assigned {
		if t.Phase == "revising" {
			go w.tryReviseAndRun(t.TicketID)
		}
	}
}

func (w *Worker) tryResumeTicket(claim *client.ClaimResponse) {
	if w.held() {
		return
	}
	w.mu.Lock()
	if _, ok := w.running[claim.TicketID]; ok {
		w.mu.Unlock()
		return
	}
	if len(w.running) >= w.maxConcurrent() {
		w.mu.Unlock()
		log.Printf("worker: concurrency limit reached, skipping resume of ticket %s", claim.TicketID)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.running[claim.TicketID] = cancel
	w.mu.Unlock()

	resumePhase := resumeWorkerPhase(claim)
	if resumePhase == "" {
		log.Printf("worker: resuming ticket %s from the start (no checkpoint)", claim.TicketID)
	} else {
		log.Printf("worker: resuming ticket %s at phase %q", claim.TicketID, resumePhase)
		if err := w.client.PostPhase(claim.TicketID, resumePhase); err != nil {
			log.Printf("worker: resume: failed to reset phase for ticket %s: %v", claim.TicketID, err)
		}
	}

	defer func() {
		cancel()
		w.mu.Lock()
		delete(w.running, claim.TicketID)
		w.mu.Unlock()
	}()

	if w.executor != nil {
		if err := w.executor.RunTicket(ctx, w.cfg, w.client, claim); err != nil {
			if ctx.Err() != nil {
				return
			}
			w.failTicket(claim.TicketID, fmt.Errorf("resuming the ticket: %w", err))
		}
	}
}

func resumeWorkerPhase(claim *client.ClaimResponse) string {
	if claim.RetryPhase != "" {
		return retryWorkerPhase(claim.RetryPhase)
	}
	if claim.CheckpointPhase == nil {
		return ""
	}
	return nextPhaseAfterCheckpoint(*claim.CheckpointPhase)
}

func (w *Worker) failTicket(ticketID string, cause error) {
	log.Printf("worker: ticket %s error: %v", ticketID, cause)
	if failure.Classify(cause.Error()) == failure.UsageLimit {
		until := w.breaker.now().Add(2 * time.Minute)
		if at, ok := failure.ParseReset(cause.Error(), w.breaker.now()); ok {
			until = at
			if limit := w.breaker.now().Add(maxLocalHold); until.After(limit) {
				until = limit
			}
		}
		w.breaker.trip(w.backend(), until)
		if err := w.client.ReportBackendLimit(until); err != nil {
			log.Printf("worker: could not record the usage limit on the server: %v", err)
		}
	}
	if _, logErr := w.client.PostLog(ticketID, client.LogPayload{
		EntryType: "BLOCKER",
		FromRole:  "shem",
		Message:   cause.Error(),
	}); logErr != nil {
		log.Printf("worker: ticket %s: could not record the failure on the ticket: %v", ticketID, logErr)
	}
	if phaseErr := w.client.PostFailure(ticketID, cause.Error()); phaseErr != nil {
		log.Printf("worker: post phase error: %v", phaseErr)
	}
}

func (w *Worker) HandleMessage(msg ws.WSMessage) {
	switch msg.Type {
	case "ticket_available":
		if msg.TicketID != nil {
			go w.tryClaimAndRun(*msg.TicketID)
		}
	case "epic_plan":
		if msg.JobID != nil {
			go w.tryClaimPlanJob(*msg.JobID)
		}
	case "graph_build":
		if msg.Repo != "" {
			go w.runGraphBuild(msg.Repo)
		}
	case "ticket_requeued":
		if msg.TicketID != nil {
			log.Printf("worker: ticket %s requeued — stopping", *msg.TicketID)
			w.mu.Lock()
			if cancel, ok := w.running[*msg.TicketID]; ok {
				cancel()
			}
			w.mu.Unlock()
		}
	case "ticket_closed":
		if msg.TicketID != nil {
			log.Printf("worker: ticket %s closed — cleaning up", *msg.TicketID)
			w.mu.Lock()
			if cancel, ok := w.running[*msg.TicketID]; ok {
				cancel()
			}
			w.mu.Unlock()
			go w.cleanupTicket(msg.Repo, *msg.TicketID)
		}
	case "ticket_stop":
		if msg.TicketID != nil {
			log.Printf("worker: ticket %s stopped by a human — cancelling", *msg.TicketID)
			w.mu.Lock()
			if cancel, ok := w.running[*msg.TicketID]; ok {
				cancel()
			}
			w.mu.Unlock()
		}
	case "ticket_revise":
		if msg.TicketID != nil {
			go w.tryReviseAndRun(*msg.TicketID)
		}
	case "epic_resumed":
		if assigned, err := w.client.GetAssigned(); err == nil {
			w.integrateAssigned(assigned)
		}
	}
}

func (w *Worker) integrateAssigned(assigned []client.AssignedTicket) {
	for _, t := range assigned {
		if t.Phase != "ready-for-review" || t.EpicID == "" || t.Branch == "" || t.EpicIntegratedSHA != "" {
			continue
		}
		repoPath := repoLocalPath(w.cfg, t.RepoRemote)
		if repoPath == "" {
			continue
		}
		log.Printf("worker:   %s — phase: %s — epic child, re-running the integration lane", t.TicketID, t.Phase)
		claim := &client.ClaimResponse{
			TicketID:   t.TicketID,
			RepoRemote: t.RepoRemote,
			Epic:       &client.EpicClaim{EpicID: t.EpicID, NodeKey: t.EpicNodeKey},
		}
		if ex, ok := w.executor.(interface {
			IntegrateAssigned(ctx context.Context, cfg *config.Config, c *client.Client, claim *client.ClaimResponse, repoPath, branch string)
		}); ok {
			w.mu.Lock()
			select {
			case <-w.stop:
				w.mu.Unlock()
				return
			default:
			}
			if _, busy := w.running[t.TicketID]; busy || len(w.running) >= w.maxConcurrent() {
				w.mu.Unlock()
				continue
			}
			ctx, cancel := context.WithCancel(context.Background())
			w.running[t.TicketID] = cancel
			w.mu.Unlock()
			go func() {
				defer func() { cancel(); w.mu.Lock(); delete(w.running, t.TicketID); w.mu.Unlock() }()
				ex.IntegrateAssigned(ctx, w.cfg, w.client, claim, repoPath, t.Branch)
			}()

		}
	}
}

func (w *Worker) cleanupTicket(repoRemote, ticketID string) {
	repoPath := repoLocalPath(w.cfg, repoRemote)
	if repoPath == "" {
		log.Printf("worker: cleanup ticket %s: no local path for repo %q", ticketID, repoRemote)
		return
	}
	ticketDir := filepath.Join(repoPath, ".golem", "tickets", ticketID)
	worktreePath := filepath.Join(ticketDir, "worktree")
	branch := "ticket/" + ticketID
	if s, err := ticket.Load(ticketDir); err == nil && s.Branch != "" {
		branch = s.Branch
	}
	ctx := context.Background()
	if _, err := os.Stat(worktreePath); err == nil {
		if err := gitRun(ctx, repoPath, "worktree", "remove", worktreePath, "--force"); err != nil {
			log.Printf("worker: cleanup ticket %s: %v", ticketID, err)
			return
		}
	}
	_ = gitRun(ctx, repoPath, "branch", "-D", branch)
	log.Printf("worker: ticket %s cleaned up (worktree and branch removed)", ticketID)
}

func (w *Worker) tryClaimAndRun(ticketID string) {
	if w.held() {
		return
	}
	w.mu.Lock()
	if _, ok := w.running[ticketID]; ok {
		w.mu.Unlock()
		return
	}
	if len(w.running) >= w.maxConcurrent() {
		w.mu.Unlock()
		return
	}
	w.running[ticketID] = func() {}
	w.mu.Unlock()

	claim, err := w.client.ClaimTicket(ticketID)
	if err != nil {
		w.mu.Lock()
		delete(w.running, ticketID)
		w.mu.Unlock()
		if err != client.ErrNotAvailable {
			log.Printf("worker: claim ticket %s error: %v", ticketID, err)
		}
		return
	}

	log.Printf("worker: claimed ticket %s (%s)", ticketID, claim.RepoRemote)
	if w.held() {
		if err := w.client.ReleaseTicket(ticketID); err != nil {
			log.Printf("worker: release ticket %s: %v", ticketID, err)
		}
		w.mu.Lock()
		delete(w.running, ticketID)
		w.mu.Unlock()
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.running[ticketID] = cancel
	w.mu.Unlock()

	defer func() {
		cancel()
		w.mu.Lock()
		delete(w.running, ticketID)
		w.mu.Unlock()
	}()

	if w.executor != nil {
		if err := w.executor.RunTicket(ctx, w.cfg, w.client, claim); err != nil {
			if ctx.Err() != nil {
				log.Printf("worker: ticket %s stopped (context cancelled)", ticketID)
				return
			}
			w.failTicket(ticketID, err)
		} else {
			log.Printf("worker: ticket %s finished", ticketID)
		}
	}
}

func (w *Worker) tryReviseAndRun(ticketID string) {
	if w.held() {
		return
	}
	w.mu.Lock()
	if _, ok := w.running[ticketID]; ok {
		w.mu.Unlock()
		return
	}
	if len(w.running) >= w.maxConcurrent() {
		w.mu.Unlock()
		return
	}
	w.running[ticketID] = func() {}
	w.mu.Unlock()

	claim, err := w.client.ClaimRevision(ticketID)
	if err != nil {
		w.mu.Lock()
		delete(w.running, ticketID)
		w.mu.Unlock()
		if err != client.ErrNotAvailable {
			log.Printf("worker: revise-claim ticket %s error: %v", ticketID, err)
		}
		return
	}

	log.Printf("worker: claimed revision for ticket %s (%s)", ticketID, claim.RepoRemote)

	ctx, cancel := context.WithCancel(context.Background())
	w.mu.Lock()
	w.running[ticketID] = cancel
	w.mu.Unlock()

	defer func() {
		cancel()
		w.mu.Lock()
		delete(w.running, ticketID)
		w.mu.Unlock()
	}()

	if w.executor != nil {
		if err := w.executor.RunTicket(ctx, w.cfg, w.client, claim); err != nil {
			if ctx.Err() != nil {
				log.Printf("worker: ticket %s stopped (context cancelled)", ticketID)
				return
			}
			w.failTicket(ticketID, fmt.Errorf("revising the ticket: %w", err))
		} else {
			log.Printf("worker: ticket %s revision finished", ticketID)
		}
	}
}

func (w *Worker) pollLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			w.reclaimReaped()
			w.syncLimit()
			if w.held() && w.migrating.CompareAndSwap(false, true) {
				go func() {
					defer w.migrating.Store(false)
					w.migrateWaiting()
				}()
			}
			w.pollAttention()
			if assigned, err := w.client.GetAssigned(); err == nil {
				w.reviseAssigned(assigned)
				w.integrateAssigned(assigned)
			}
			if resumable, err := w.client.GetResumable(); err == nil {
				for _, claim := range resumable {
					go w.tryResumeTicket(claim)
				}
			}
			for _, r := range w.cfg.Repos {
				select {
				case <-w.stop:
					return
				default:
				}
				if w.held() {
					continue
				}
				id, err := w.client.GetAvailable(r.NormalizedRemote)
				if err != nil {
					log.Printf("worker: get available error: %v", err)
					continue
				}
				if id != nil {
					go w.tryClaimAndRun(*id)
				}
				job, err := w.client.GetAvailablePlanJob(r.NormalizedRemote)
				if err != nil {
					log.Printf("worker: get available plan jobs error: %v", err)
					continue
				}
				if job != nil {
					go w.tryClaimPlanJob(job.ID)
				}
			}
		}
	}
}

func (w *Worker) reclaimReaped() {
	w.mu.Lock()
	running := make(map[string]bool, len(w.running))
	for id := range w.running {
		running[id] = true
	}
	w.mu.Unlock()
	if len(running) == 0 {
		return
	}

	reaped, err := w.client.GetReaped()
	if err != nil {
		log.Printf("worker: get reaped tickets: %v", err)
		return
	}
	for _, id := range reaped {
		if !running[id] {
			continue
		}
		if err := w.client.Reclaim(id); err != nil {
			log.Printf("worker: reclaim ticket %s: %v", id, err)
			continue
		}
		log.Printf("worker: reclaimed ticket %s — the orchestrator released it on a missed heartbeat while it was still running here", id)
	}
}

func (w *Worker) Shutdown() {
	close(w.stop)
	w.mu.Lock()
	for _, cancel := range w.running {
		cancel()
	}
	w.mu.Unlock()

	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		idle := len(w.running) == 0
		w.mu.Unlock()
		if idle {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if err := w.client.Deregister(); err != nil {
		log.Printf("worker: deregister error: %v", err)
	}
}

func (w *Worker) runGraphBuild(remote string) {
	repoPath := repoLocalPath(w.cfg, remote)
	if repoPath == "" {
		w.reportGraphBuild(remote, fmt.Sprintf("this shem has no local path configured for %s", remote))
		return
	}

	w.graphBuildMu.Lock()
	defer w.graphBuildMu.Unlock()

	if err := evidence.CheckCheckout(repoPath); err != nil {
		w.reportGraphBuild(remote, err.Error())
		return
	}
	if err := agentenv.EnsureOwnership(repoPath); err != nil {
		log.Printf("worker: %v", err)
	}
	log.Printf("worker: building the code graph for %s in %s", remote, repoPath)
	args := w.agent.subcommandArgs([]string{"graph", "build", "--repo", repoPath},
		w.agent.StageModel(models.StageGraph))
	out, err := asGolemCLI(exec.Command("golem", args...)).CombinedOutput() //nolint:gosec
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		log.Printf("worker: graph build for %s failed: %v\n%s", remote, err, msg)
		w.reportGraphBuild(remote, msg)
		return
	}
	log.Printf("worker: graph build for %s finished", remote)
	w.reportGraphBuild(remote, "")
}

func (w *Worker) reportGraphBuild(remote, buildErr string) {
	if err := w.client.PostGraphBuildResult(remote, buildErr); err != nil {
		log.Printf("worker: could not report the graph build result for %s: %v", remote, err)
	}
}
