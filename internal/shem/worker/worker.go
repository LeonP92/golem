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

	// Decision: graphBuildMu serialises `golem graph build` runs on this shem. Two of
	// them over one checkout would fight over the graph index, and the
	// orchestrator's claim cannot prevent that on its own across a shem
	// restart.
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

// Decision: held reports whether this shem's backend is limited right now. A held shem
// claims, resumes and revises nothing: every such run would fail instantly and
// spend a ticket's attempts.
func (w *Worker) held() bool { return w.breaker.limited(w.backend()) }

// Decision: syncLimit learns this shem's limit from the server, which stores it on the
// shem row. That keeps the breaker correct across a restart.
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
	// Decision: Learn a standing usage limit before any resume or revision goroutine starts,
	// so a restarted shem does not run an agent straight into the limit.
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
				// Decision: reviseAssigned below picks these up. Saying "no action
				// needed" here was how the stranding looked in the log for
				// as long as it went unnoticed, and it would now be a lie.
				log.Printf("worker:   %s — phase: %s — will revise", t.TicketID, t.Phase)
			default:
				log.Printf("worker:   %s — phase: %s — waiting (no action needed)", t.TicketID, t.Phase)
			}
		}
	}

	for _, claim := range resumable {
		go w.tryResumeTicket(claim)
	}
	// Decision: a ticket already in revising is owed a revision whether or
	// not this shem saw the ticket_revise push, which is transient (sent
	// once, lost to a restart or dropped connection) and nothing else
	// recovered it. The PHASE is the instruction; the push only makes it
	// prompt.
	w.reviseAssigned(assigned)
	// Decision: A ready-for-review epic child on this shem was finished but maybe
	// never merged — the shem can have died anywhere between the push and
	// the receipt. The lane is idempotent at every step, so re-running it
	// for a child whose receipt already landed costs one gate check.
	w.integrateAssigned(assigned)
	w.pollAttention()

	log.Printf("worker: poll loop started")
	go w.pollLoop()
}

// Decision: reviseAssigned starts a revision for every assigned ticket sitting in
// revising. Safe to call repeatedly: tryReviseAndRun skips a ticket already
// running here, and revise-claim refuses one this shem does not own or that
// has since moved on.
func (w *Worker) reviseAssigned(assigned []client.AssignedTicket) {
	for _, t := range assigned {
		if t.Phase == "revising" {
			go w.tryReviseAndRun(t.TicketID)
		}
	}
}

// Decision: tryResumeTicket resumes a ticket that was mid-execution when the shem last
// died. Unlike tryClaimAndRun it skips the claim step — the ticket is already
// owned by this shem.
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

	// Decision: CheckpointPhase is nil when the shem died during the first
	// phase; those tickets are resumable too, and dereferencing it
	// unconditionally would panic the shem on startup for exactly them. There
	// is no phase to reset to: RunTicket's nil-checkpoint branch starts at
	// brainstorm and posts that phase itself.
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

// Decision: resumeWorkerPhase returns the next phase a resumed ticket will execute.
// A saved checkpoint is a completed phase, so ordinary resumes continue
// after it; an explicit retry takes precedence and resumes that phase itself.
func resumeWorkerPhase(claim *client.ClaimResponse) string {
	if claim.RetryPhase != "" {
		return retryWorkerPhase(claim.RetryPhase)
	}
	if claim.CheckpointPhase == nil {
		return ""
	}
	return nextPhaseAfterCheckpoint(*claim.CheckpointPhase)
}

// Decision: the phase change used to be the only trace: the error went only
// to the shem's stdout, so the dashboard showed a red badge above a log whose
// last line was the pre-failure step. BLOCKER rather than STATUS: it is the
// entry type the UI renders as a problem, which is what the badge claims.
func (w *Worker) failTicket(ticketID string, cause error) {
	log.Printf("worker: ticket %s error: %v", ticketID, cause)
	if failure.Classify(cause.Error()) == failure.UsageLimit {
		// Decision: Hold the backend now and record it on the server, so a restart
		// holds too even when no ticket wait follows.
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
		// Decision: Best effort, and reported: if this fails the operator is back to
		// an unexplained badge, so the shem log should say why.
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
		// Decision: Serialised per repository by graphBuildMu: the orchestrator claims
		// the slot before broadcasting, so a second request for the same repo
		// is refused there — but a shem restart could overlap with a
		// still-running build, and two `golem graph build` runs over one
		// checkout would fight over the index.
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
		// Decision: A human interrupted this ticket. Cancel the run immediately;
		// the orchestrator has already moved it to stopped, so nothing
		// here will pick it up again.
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
		// Decision: Children whose lane wait spanned the pause are owed another pass.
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
	// Decision: Not workspace.Remove: that runs git as root, and this repo is the agent's.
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
	// Decision: Reserve a slot with a placeholder before releasing the lock.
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
		// Decision: The backend became limited between the claim and the run. Nothing
		// has started, so give the ticket back without spending anything.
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

// Decision: tryReviseAndRun resumes a ticket already owned by this shem that has
// moved to revising (a human requested changes on ready-for-review).
// On 409 (ErrNotAvailable — e.g. requeued before this shem reconnected)
// it returns silently, same as tryClaimAndRun.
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
			// Decision: Self-heal: work whose notification was lost, or that never
			// had one, is picked up here rather than waiting for a restart
			// or a person.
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
			// Decision: Resumable too, not only at startup. A ticket restored to an
			// active phase — a human clicking "Start again" on a stopped
			// one — was otherwise invisible until the process restarted,
			// because nothing dispatches on that transition and the loop
			// only asked for revising and unassigned work.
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
				// Decision: Plan jobs self-heal the same way: a job whose push was
				// lost is found here, and a dead shem's job becomes
				// claimable again once its lease goes stale.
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

// Decision: the reaper judges a shem dead from a stale heartbeat alone and a
// live shem can miss heartbeats (e.g. the orchestrator's database stalling);
// tickets went to unassigned while agents kept running, the poll loop skipped
// them as running, and each run finished into ticket not owned and redid its
// phase. A reaped ticket NOT running here is left alone: a normal claim
// resumes it from its checkpoint.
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

// Decision: Shutdown signals all running tickets to stop, waits up to 10 minutes for
// them to exit, then deregisters. Polling stops before cancellation, so it
// cannot create fresh work while shutdown is waiting.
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

// Decision: runGraphBuild runs `golem graph build` for one repository and reports the
// outcome, which is what the repos view displays.
//
// The error text is the agent's own — agentrunner reports both of the vendor
// CLI's streams — so a failure an operator can act on ("Failed to
// authenticate", a missing permission) reaches the page rather than an exit
// status.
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
		// Decision: CombinedOutput rather than the error alone: `golem graph build`
		// prints why it failed and exits 1, so the exit status on its own
		// would tell an operator nothing.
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

// Decision: reportGraphBuild posts the outcome, and says so locally if it cannot. A
// dropped report leaves the row reading "building…" until it goes stale,
// which is recoverable but confusing, so it is worth a line in the log.
func (w *Worker) reportGraphBuild(remote, buildErr string) {
	if err := w.client.PostGraphBuildResult(remote, buildErr); err != nil {
		log.Printf("worker: could not report the graph build result for %s: %v", remote, err)
	}
}
