package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/leonp92/golem/internal/agentenv"
	"github.com/leonp92/golem/internal/blog"
	"github.com/leonp92/golem/internal/boundctx"
	"github.com/leonp92/golem/internal/evidence"
	"github.com/leonp92/golem/internal/forge"
	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/shem/config"
	"gopkg.in/yaml.v3"
)

type GolemExecutor struct {
	repoMu      sync.Map
	integrating sync.Map
	Agent       *Agent
	// Decision: nil means forge.Git{}; tests substitute a fake. The worker
	// depends on the operation, not on the git CLI.
	Forge forge.Forge
}

func (e *GolemExecutor) repoMutex(repoPath string) *sync.Mutex {
	v, _ := e.repoMu.LoadOrStore(repoPath, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func (e *GolemExecutor) initRepo(ctx context.Context, repoPath, graphModel string) error {
	mu := e.repoMutex(repoPath)
	mu.Lock()
	defer mu.Unlock()
	return e.ensureRepoReady(ctx, repoPath, graphModel)
}

// Decision: tickets are NOT closed automatically; humans close via the UI.
func (e *GolemExecutor) RunTicket(ctx context.Context, cfg *config.Config, c *client.Client, claim *client.ClaimResponse) error {
	repoPath := repoLocalPath(cfg, claim.RepoRemote)
	if repoPath == "" {
		return fmt.Errorf("no local path for repo %q", claim.RepoRemote)
	}

	// Decision: cloned here, not only on the checkpoint-resume path:
	// CloneIfMissing was reachable solely from RecoverTicket, so a repository
	// the shem had never seen was never cloned for a fresh ticket (the /repos
	// mount exists, so nothing complained until git worktree add failed).
	// Fatal rather than a warning: without a repository every later step
	// fails, and failing here names the cause.
	if err := CloneIfMissing(ctx, repoPath, repoCloneRemote(cfg, claim.RepoRemote)); err != nil {
		return fmt.Errorf("preparing %s: %w", repoPath, err)
	}

	// Decision: Right after the clone: every later repo command runs as the agent
	// (asAgent) and needs to own the repo. No-op without an agent account.
	if err := evidence.CheckCheckout(repoPath); err != nil {
		return err
	}
	if err := agentenv.EnsureOwnership(repoPath); err != nil {
		log.Printf("executor: %v", err)
	}

	// Decision: before initRepo, which invokes the agent: an untrusted
	// workspace makes Claude Code ignore the repository's permission
	// allow-list. Failure is logged, not returned: an untrusted workspace
	// degrades rather than breaking, and is not worth failing a ticket.
	if err := e.Agent.Adapter.PrepareHost(repoPath); err != nil {
		log.Printf("executor: could not prepare the host for %s: %v", repoPath, err)
	}

	if err := e.initRepo(ctx, repoPath, e.claimModel(c, claim, models.StageGraph)); err != nil {
		log.Printf("executor: repo pre-flight warning: %v", err)
	}

	ticketID := claim.TicketID
	ticketDir := filepath.Join(repoPath, ".golem", "tickets", ticketID)
	logPath := filepath.Join(ticketDir, "log.jsonl")

	if cfg.NoPush || strings.HasPrefix(claim.RepoRemote, "local://") {
		setPushURL(repoPath, repoPath)
		defer setPushURL(repoPath, "")
	}

	startPhase := "brainstorm"
	if claim.RetryPhase != "" && !startsFromTheTop(claim) {
		postStatus(c, ticketID, "Retrying "+claim.RetryPhase+" from the saved branch checkpoint")
		startPhase = retryWorkerPhase(claim.RetryPhase)
		if startPhase == "" {
			return fmt.Errorf("unsupported retry phase %q", claim.RetryPhase)
		}
		if claim.CheckpointPhase != nil && claim.CheckpointSHA != nil {
			recoveryClaim := *claim
			if startPhase == "revising" {
				recoveryClaim.CheckpointPhase = &startPhase
			}
			if err := RecoverTicketForRetry(ctx, &recoveryClaim, cfg, e.Agent.Adapter.WorktreeSetup); err != nil {
				return fmt.Errorf("retry recovery failed: %w", err)
			}
		}
		if startPhase != "revising" {
			if err := runGolemAdvance(ctx, repoPath, ticketID, startPhase); err != nil {
				return fmt.Errorf("restore local ticket phase for retry: %w", err)
			}
		}
		if err := c.PostPhase(ticketID, startPhase); err != nil {
			if errors.Is(err, client.ErrNotOwner) {
				return nil
			}
			return fmt.Errorf("set retry phase: %w", err)
		}
	} else if claim.CheckpointPhase != nil {
		postStatus(c, ticketID, "Resuming from checkpoint: "+*claim.CheckpointPhase)
		if err := RecoverTicket(ctx, claim, cfg, e.Agent.Adapter.WorktreeSetup); err != nil {
			return fmt.Errorf("recovery failed: %w", err)
		}
		startPhase = *claim.CheckpointPhase
		// Decision: a checkpoint records a phase that COMPLETED and PASSED
		// its gate (validation, and in manual mode a human approval), so the
		// next phase always starts; an approval still open for it is picked
		// up by gatedPhase.
		if startPhase == "brainstorm" || startPhase == "plan" {
			startPhase = nextPhaseAfterCheckpoint(startPhase)
			postStatus(c, ticketID, "Resuming validated "+*claim.CheckpointPhase+" — continuing at "+startPhase)
		}
	} else {
		// Decision: Fresh orchestrator ticket (no checkpoint). Always start from brainstorm.
		// If the ticket directory already exists (e.g. after a requeue) reuse the
		// existing worktree instead of trying to create it again.
		postStatus(c, ticketID, "Initializing repository…")
		if _, statErr := os.Stat(ticketDir); os.IsNotExist(statErr) {
			baseFallback, accept := "", []string(nil)
			if claim.Epic != nil {
				baseFallback, accept = claim.Epic.BaseFallback, claim.Epic.AcceptanceCommands
			}
			if err := e.runGolemTicketNew(ctx, repoPath, ticketID, claim.Branch, claim.Description, baseFetchRemote(cfg.NoPush, claim.RepoRemote), claim.BaseBranch, baseFallback, accept); err != nil {
				return fmt.Errorf("golem ticket new: %w", err)
			}
		}
		if phErr := c.PostPhase(claim.TicketID, "brainstorm"); phErr != nil {
			if errors.Is(phErr, client.ErrNotOwner) {
				log.Printf("executor: ticket %s was requeued, stopping", claim.TicketID)
				return nil
			}
			log.Printf("executor: post phase error: %v", phErr)
		}
	}

	if err := e.prepareWorktree(ctx, cfg, claim.RepoRemote, ticketDir); err != nil {
		return err
	}

	// Decision: Start log-tail before any agent invocations so we capture all entries.
	stopTail := make(chan struct{})
	tailDone := make(chan struct{})
	go func() {
		defer close(tailDone)
		tailLog(logPath, claim.TicketID, len(claim.LogEntries), c, stopTail)
	}()
	defer func() {
		close(stopTail)
		<-tailDone
	}()

	// Decision: Phase loop: brainstorm → plan → implement. Validation gates each step; a
	// ticket in manual-approval mode also waits for a human after brainstorm
	// and after plan (gatedPhase). A failed validation parks the ticket in
	// needs-attention rather than waiting.
	for phase := startPhase; ; {
		switch phase {
		case "brainstorm", "plan":
			if stop, err := e.runDesignPhase(ctx, c, claim, repoPath, ticketDir, designPhases[phase]); err != nil {
				return err
			} else if stop {
				return nil
			}
			phase = nextPhaseAfterCheckpoint(phase)

		case "implement":
			model := e.claimModel(c, claim, models.StageImplement)
			postPhaseStart(c, ticketID, e.Agent.Adapter.Name(), model, "implement")
			postCurrentHeadCheckpoint(ctx, c, ticketID, "implement", filepath.Join(ticketDir, "worktree"))
			feedback := consumeFeedback(ctx, c, ticketID)
			prompt := withHumanFeedback(buildImplementPrompt(ticketID, claim.Branch, claim.Description), feedback)
			if err := e.runPhase(ctx, repoPath, prompt, ticketDir, "implement", model); err != nil {
				return err
			}
			e.observe(ctx, c, repoPath, ticketDir, ticketID, claim.BaseBranch, e.claimModel(c, claim, models.StageObserve))
			e.selfVerify(ctx, c, claim, repoPath, ticketDir, ticketID, model)
			if err := e.reviewWithQA(ctx, c, claim, repoPath, ticketDir); err != nil {
				return err
			}
			return e.finishWorkPhase(ctx, cfg, c, claim, repoPath, ticketDir, "Implementation", claim.Branch)

		case "revising":
			feedback := consumeFeedback(ctx, c, claim.TicketID)
			postCurrentHeadCheckpoint(ctx, c, ticketID, "revising", filepath.Join(ticketDir, "worktree"))
			// Decision: make origin/<base> current before the agent runs: a
			// revision asked for by the PR monitor may be "no longer merges
			// into main", and the fix is git merge origin/main, which needs
			// that ref local and current. The agent runs token-free and
			// cannot fetch; root fetches into the Golem-owned mirror with the
			// credential, bundles it, and the agent fetches from the bundle.
			// Best effort: a revision about something else must not fail
			// because the base could not be refreshed.
			if claim.BaseBranch != "" {
				if err := fetchBranchForAgent(ctx, repoPath, claim.RepoRemote, claim.BaseBranch); err != nil {
					log.Printf("executor: refresh origin/%s for %s: %v", claim.BaseBranch, ticketID, err)
				}
			}
			model := e.claimModel(c, claim, models.StageRevise)
			postPhaseStart(c, ticketID, e.Agent.Adapter.Name(), model, "revise")
			if err := e.runPhase(ctx, repoPath, buildRevisePrompt(ticketID, claim.Branch, claim.Description, feedback), ticketDir, "revise", model); err != nil {
				return err
			}
			e.observe(ctx, c, repoPath, ticketDir, ticketID, claim.BaseBranch, e.claimModel(c, claim, models.StageObserve))
			e.selfVerify(ctx, c, claim, repoPath, ticketDir, ticketID, model)
			if err := e.reviewWithQA(ctx, c, claim, repoPath, ticketDir); err != nil {
				return err
			}
			// Decision: Previously defaulted an unreadable state to "ready-for-review",
			// so a revise run that left no state reported success outright.
			return e.finishWorkPhase(ctx, cfg, c, claim, repoPath, ticketDir, "Revision", claim.Branch)

		default:
			log.Printf("executor: unknown start phase %q, falling through to implement", phase)
			phase = "implement"
		}
	}
}

// Decision: the -- before the description is load-bearing: the description is
// a GitHub issue body an untrusted third party wrote and TicketNew hands
// arguments to a flag.FlagSet. Without it a body opening with a bullet,
// checklist, rule or front-matter fails to parse, the worker posts
// needs-attention and a requeue fails identically, a permanent loop anyone
// who can open an issue can trigger; and a body of exactly --from-issue=N
// takes the GitHub-fetch branch, so on a co-located box with
// GOLEM_GITHUB_TOKEN the shem would fetch an arbitrary never-approved issue.
// flag stops parsing at a bare --.
func golemTicketNewArgs(ticketID, branch, description, backendConfig, baseSHA string, accept ...string) []string {
	args := []string{"ticket", "new", "--ticket-id", ticketID, "--branch", branch,
		"--backend-config", backendConfig}
	// Decision: --base precedes the separator: it is resolved locally from git
	// (never from the untrusted description), so it is safe in the flag
	// region the separator protects.
	if baseSHA != "" {
		args = append(args, "--base", baseSHA)
	}
	for _, c := range accept {
		args = append(args, "--accept", c)
	}
	return append(args, "--", description)
}

func (e *GolemExecutor) runGolemTicketNew(ctx context.Context, repoPath, ticketID, branch, description, remote, baseBranch, baseFallback string, accept []string) error {
	baseSHA := ""
	if baseBranch != "" {
		sha, err := resolveBaseSHA(ctx, repoPath, remote, baseBranch, baseFallback)
		if err != nil {
			return err
		}
		baseSHA = sha
	}
	cmd := asGolemCLI(exec.CommandContext(ctx, "golem",
		golemTicketNewArgs(ticketID, branch, description, e.Agent.ConfigPath, baseSHA, accept...)...))
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	log.Printf("executor: created ticket %s in %s", ticketID, repoPath)
	return nil
}

// Decision: resolveBaseSHA pins a fresh ticket's base to an exact commit. When the
// base cannot be resolved, an epic child falls back to the run's base
// branch (its integration ref does not exist until the first child
// creates it) and an ordinary ticket starts from HEAD, as before pinning.
func resolveBaseSHA(ctx context.Context, repoPath, remote, baseBranch, epicFallback string) (string, error) {
	sha, err := resolveClaimBaseSHA(ctx, repoPath, remote, baseBranch)
	if err == nil {
		return sha, nil
	}
	if epicFallback == "" {
		log.Printf("executor: base %s unresolvable (%v); starting from HEAD", baseBranch, err)
		return revParse(ctx, repoPath, "HEAD")
	}
	log.Printf("executor: base %s unresolvable; resolving from %s", baseBranch, epicFallback)
	sha, ferr := resolveClaimBaseSHA(ctx, repoPath, remote, epicFallback)
	if ferr != nil {
		return "", fmt.Errorf("resolving base %s (fallback for %s): %w", epicFallback, baseBranch, ferr)
	}
	return sha, nil
}

// Decision: baseFetchRemote is the remote a fresh ticket fetches its base from; "" when
// there is none (no_push, local://), so the base resolves from local refs.
func baseFetchRemote(noPush bool, remote string) string {
	if noPush || strings.HasPrefix(remote, "local://") {
		return ""
	}
	return remote
}

func resolveClaimBaseSHA(ctx context.Context, repoPath, remote, baseBranch string) (string, error) {
	if remote != "" {
		if err := fetchBranchForAgent(ctx, repoPath, remote, baseBranch); err != nil {
			return "", err
		}
	}
	for _, ref := range []string{"refs/remotes/origin/" + baseBranch, baseBranch} {
		if sha, err := revParse(ctx, repoPath, ref); err == nil {
			return sha, nil
		}
	}
	return "", fmt.Errorf("no commit found for %q locally or on origin", baseBranch)
}

func revParse(ctx context.Context, dir, ref string) (string, error) {
	out, err := asAgent(exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", ref+"^{commit}")).Output()
	return strings.TrimSpace(string(out)), err
}

func runGolemAdvance(ctx context.Context, repoPath, ticketID, toPhase string) error {
	cmd := asGolemCLI(exec.CommandContext(ctx, "golem", "ticket", "advance", "--ticket", ticketID, "--to", toPhase))
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

// Decision: run by the SHEM, not the agent: Claude Code runs agent shell
// commands in a sandbox without the environment, so a nested golem has no
// model credential and the reviewer reports Not logged in; asAgent keeps the
// model credential but not the push token. And a gate the system relies on
// should not depend on the agent remembering to run it. runGolemValidate:
// exit code 2 means the spec-adherence role raised a blocker; any other
// non-zero means the gate could not run; both park the ticket, since a gate
// that cannot run must not be treated as a pass.
func (e *GolemExecutor) runGolemValidate(ctx context.Context, repoPath, ticketID, stage, model string) error {
	args := e.Agent.subcommandArgs([]string{"ticket", "validate",
		"--ticket", ticketID, "--stage", stage}, model)
	cmd := asGolemCLI(exec.CommandContext(ctx, "golem", args...))
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

// Decision: selfVerify runs the ticket's gate and acceptance commands (`golem
// ticket verify`) before the review gate and, when a check fails, gives
// the implementer one pass to fix it. The review gate reruns the same
// commands either way. Every ticket verifies by default; a ticket
// created with verify_disabled skips it.
func (e *GolemExecutor) selfVerify(ctx context.Context, c *client.Client,
	claim *client.ClaimResponse, repoPath, ticketDir, ticketID, model string) {
	if claim.VerifyDisabled {
		return
	}
	out, failed := e.runGolemVerify(ctx, repoPath, ticketID)
	if !failed {
		return
	}
	postStatus(c, ticketID, "Self-verification failed; the implementer gets one pass to fix it")
	if err := e.runPhase(ctx, repoPath,
		buildImplementPrompt(ticketID, claim.Branch, claim.Description)+
			"\n\nYour own verification just failed with this output — fix the cause before anything else:\n"+out,
		ticketDir, "implement", model); err != nil {
		log.Printf("executor: self-verify fix pass for %s: %v", ticketID, err)
		return
	}
	if _, failed := e.runGolemVerify(ctx, repoPath, ticketID); failed {
		postStatus(c, ticketID, "Self-verification still failing after the fix pass; the review gate decides")
	}
}

// Decision: runGolemVerify reports failed only when a check failed (exit 2), not
// when verification could not run.
func (e *GolemExecutor) runGolemVerify(ctx context.Context, repoPath, ticketID string) (string, bool) {
	cmd := asGolemCLI(exec.CommandContext(ctx, "golem", "ticket", "verify", "--ticket", ticketID))
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	failed := errors.As(err, &exit) && exit.ExitCode() == 2
	if err != nil && !failed {
		log.Printf("executor: self-verification for %s did not run: %v\n%s", ticketID, err, out)
	}
	return string(out), failed
}

func (e *GolemExecutor) runGolemReview(ctx context.Context, repoPath, ticketID, baseBranch, model string) error {
	args := []string{"ticket", "review", "--ticket", ticketID}
	if baseBranch != "" {
		args = append(args, "--base", "origin/"+baseBranch)
	}
	args = e.Agent.subcommandArgs(args, model)
	cmd := asGolemCLI(exec.CommandContext(ctx, "golem", args...))
	cmd.Dir = repoPath
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w\n%s", err, out)
	}
	return nil
}

// Decision: asAgent runs a repository command as the agent account without golem's
// credentials. The agent controls the repo (hooks, fsmonitor, gate commands),
// so running there as root would leak the push token. Only the mirror push
// in pushTicketBranch keeps root.
func asAgent(cmd *exec.Cmd) *exec.Cmd {
	cmd.Env = agentenv.Environ()
	agentenv.DropPrivileges(cmd)
	return cmd
}

// Decision: asGolemCLI retains the operator's agent-env policy for Golem's own nested
// CLI so verification and review gates can apply it again to their children.
// The policy is not passed to agent or repository commands.
func asGolemCLI(cmd *exec.Cmd) *exec.Cmd {
	cmd.Env = agentenv.GolemCLIEnviron()
	agentenv.DropPrivileges(cmd)
	return cmd
}

// Decision: consumeFeedback retrieves the pending feedback for a ticket and acks it so
// the shem doesn't re-read it on a restart. Returns "" if none.
func consumeFeedback(ctx context.Context, c *client.Client, ticketID string) string {
	fb, err := c.GetPendingFeedback(ticketID)
	if err != nil || fb == nil {
		return ""
	}
	if err := c.AckInput(ticketID, fb.ID); err != nil {
		log.Printf("executor: ack feedback %d: %v", fb.ID, err)
	}
	return fb.Prompt
}

func retryWorkerPhase(phase string) string {
	switch phase {
	case "brainstorm", "plan", "implement", "revising":
		return phase
	default:
		return ""
	}
}

func withHumanFeedback(prompt, feedback string) string {
	if strings.TrimSpace(feedback) == "" {
		return prompt
	}
	return prompt + "\n\nRepair feedback (human or automated, scoped to this ticket):\n" + feedback
}

func postCurrentHeadCheckpoint(ctx context.Context, c *client.Client, ticketID, phase, worktree string) {
	sha, err := revParse(ctx, worktree, "HEAD")
	if err != nil {
		log.Printf("executor: checkpoint %s at %s: %v", ticketID, phase, err)
		return
	}
	PostCheckpointWithRetry(c, ticketID, phase, sha, 5) //nolint:errcheck
}

func postDocumentEntry(c *client.Client, ticketID string, entryType, filePath string) {
	info, err := os.Stat(filePath) //nolint:gosec
	if err != nil || info.Size() == 0 {
		return
	}
	if _, postErr := c.PostDocumentFile(ticketID, entryType, "developer", filePath); postErr != nil {
		log.Printf("executor: post %s entry: %v", entryType, postErr)
	}
}

type designPhase struct {
	name         string
	document     string
	docKind      string
	validateKind string
	gatePrompt   string
	validating   string
	cleared      string
	buildPrompt  func(ticketID, description, feedback, decisions string) string
}

var designPhases = map[string]designPhase{
	"brainstorm": {
		name: "brainstorm", document: "spec.md", docKind: "SPEC", validateKind: "spec",
		gatePrompt:  "Brainstorm complete. Review the spec and approve to continue to planning.",
		validating:  "Brainstorm complete — validating the spec",
		cleared:     "Spec cleared — advancing to planning",
		buildPrompt: buildBrainstormPrompt,
	},
	"plan": {
		name: "plan", document: "plan.md", docKind: "PLAN", validateKind: "plan",
		gatePrompt:  "Plan complete. Review the plan and approve to begin implementation.",
		validating:  "Plan complete — validating the plan",
		cleared:     "Plan cleared — starting implementation",
		buildPrompt: buildPlanPrompt,
	},
}

// Decision: runDesignPhase executes one gated design phase and advances the ticket to
// the next phase. stop reports that the ticket was requeued mid-phase and the
// caller must return without error.
func (e *GolemExecutor) runDesignPhase(ctx context.Context, c *client.Client,
	claim *client.ClaimResponse, repoPath, ticketDir string, dp designPhase) (stop bool, err error) {
	ticketID := claim.TicketID
	out, gErr := gatedPhase(ctx, c, ticketID, claim.ManualApproval,
		dp.gatePrompt,
		func(m string) { postStatus(c, ticketID, m) },
		func() error {
			feedback := consumeFeedback(ctx, c, claim.TicketID)
			model := e.claimModel(c, claim, models.Stage(dp.name))
			postPhaseStart(c, ticketID, e.Agent.Adapter.Name(), model, dp.name)
			prompt := dp.buildPrompt(ticketID, claim.Description, feedback, decisionBlock(claim, dp.document))
			if err := e.runPhase(ctx, repoPath, prompt, ticketDir, dp.name, model); err != nil {
				return err
			}
			adoptStrayTicketFile(ticketDir, dp.document)
			postDocumentEntry(c, claim.TicketID, dp.docKind, filepath.Join(ticketDir, dp.document))
			postStatus(c, ticketID, dp.validating)
			if err := e.runGolemValidate(ctx, repoPath, ticketID, dp.validateKind, e.claimModel(c, claim, models.StageValidate)); err != nil {
				return fmt.Errorf("%s validation: %w", dp.validateKind, err)
			}
			return nil
		})
	if gErr != nil {
		postCurrentHeadCheckpoint(ctx, c, ticketID, dp.name, filepath.Join(ticketDir, "worktree"))
		return false, gErr
	}
	if out == approvalGone {
		log.Printf("executor: ticket %s was requeued, stopping", ticketID)
		return true, nil
	}
	postStatus(c, ticketID, dp.cleared)
	next := nextPhaseAfterCheckpoint(dp.name)
	PostCheckpointWithRetry(c, claim.TicketID, dp.name, "", 5) //nolint:errcheck
	if err := runGolemAdvance(ctx, repoPath, ticketID, next); err != nil {
		log.Printf("executor: advance to %s: %v", next, err)
	}
	if phErr := c.PostPhase(claim.TicketID, next); phErr != nil {
		if errors.Is(phErr, client.ErrNotOwner) {
			log.Printf("executor: ticket %s was requeued, stopping", ticketID)
			return true, nil
		}
		log.Printf("executor: post phase error: %v", phErr)
	}
	return false, nil
}

// Decision: toOrchestratorPhase maps the local golem state.json phase to the orchestrator
// phase name. "review" and "closed" both become "ready-for-review" because humans
// close tickets via the UI — the shem never auto-closes.
func toOrchestratorPhase(localPhase string) string {
	switch localPhase {
	case "review", "closed":
		return "ready-for-review"
	default:
		return localPhase
	}
}

// Decision: nextPhaseAfterCheckpoint returns the phase to execute after a completed
// checkpoint phase. Brainstorm and plan are checkpointed only once their gate
// (validation, plus a human approval in manual mode) is passed, so the next
// run can skip ahead.
func nextPhaseAfterCheckpoint(phase string) string {
	switch phase {
	case "brainstorm":
		return "plan"
	case "plan":
		return "implement"
	default:
		return phase
	}
}

func (e *GolemExecutor) ensureRepoReady(ctx context.Context, repoPath, graphModel string) error {
	graphArgs := func(sub string) []string {
		return e.Agent.subcommandArgs([]string{"graph", sub, "--repo", repoPath}, graphModel)
	}
	configPath := filepath.Join(repoPath, ".golem", "config.yaml")
	if _, err := os.Stat(configPath); os.IsNotExist(err) {
		out, err := asGolemCLI(exec.CommandContext(ctx, "golem", "init",
			"--backend", e.Agent.Adapter.Name(), "--repo", repoPath)).CombinedOutput()
		if err != nil {
			return fmt.Errorf("golem init: %w\n%s", err, out)
		}
		log.Printf("executor: ran golem init in %s", repoPath)
	}

	// Decision: this repo is orchestrator-managed: the orchestrator is the
	// only GitHub writer, since two writers would post duplicate comments and
	// fight over labels; pinned on every pre-flight so a config that predates
	// this or was hand-edited is brought back in line.
	if err := setGitHubWrite(configPath, false); err != nil {
		log.Printf("executor: could not pin github.write=false in %s: %v", configPath, err)
	}

	indexPath := filepath.Join(repoPath, ".golem", "index")
	if _, err := os.Stat(indexPath); os.IsNotExist(err) {
		out, err := asGolemCLI(exec.CommandContext(ctx, "golem", graphArgs("build")...)).CombinedOutput()
		if err != nil {
			return fmt.Errorf("golem graph build: %w\n%s", err, out)
		}
		log.Printf("executor: built graph in %s", repoPath)
	} else {
		out, err := asGolemCLI(exec.CommandContext(ctx, "golem", graphArgs("update")...)).CombinedOutput()
		if err != nil {
			log.Printf("executor: graph update failed, rebuilding: %v\n%s", err, out)
			out, err = asGolemCLI(exec.CommandContext(ctx, "golem", graphArgs("build")...)).CombinedOutput()
			if err != nil {
				return fmt.Errorf("golem graph build: %w\n%s", err, out)
			}
			log.Printf("executor: rebuilt graph in %s", repoPath)
		} else {
			log.Printf("executor: updated graph in %s", repoPath)
		}
	}
	return nil
}

// Decision: setGitHubWrite rewrites the github.write key in the YAML config at path to
// write, preserving every other key (gate.commands, role_models, etc.) by
// round-tripping through a generic map rather than the typed Config struct,
// which would silently drop any key it doesn't know about.
func setGitHubWrite(path string, write bool) error {
	data, err := os.ReadFile(path) //nolint:gosec
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	githubBlock, _ := doc["github"].(map[string]any)
	if githubBlock == nil {
		githubBlock = map[string]any{}
	}
	githubBlock["write"] = write
	doc["github"] = githubBlock

	out, err := yaml.Marshal(doc)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", path, err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

func tailLog(logPath string, ticketID string, skipLines int, c *client.Client, stop <-chan struct{}) {
	forwarded := skipLines

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			forwardNewLines(logPath, ticketID, &forwarded, c)
			return
		case <-ticker.C:
			forwardNewLines(logPath, ticketID, &forwarded, c)
		}
	}
}

// Decision: maxForwardedMessage bounds one entry posted to the server: the line reader
// used to stop at 64 KiB, so no longer entry was ever stored there. An entry
// blog already truncated fits, so it is not cut a second time.
const maxForwardedMessage = 64 << 10

// Decision: forwardNewLines opens logPath, skips *forwarded lines, and POSTs any new ones.
// *forwarded always advances past each processed line so a transient PostLog
// failure never stalls delivery of subsequent entries.
func forwardNewLines(logPath string, ticketID string, forwarded *int, c *client.Client) {
	f, err := os.Open(logPath) //nolint:gosec
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	// Decision: A long line arrives cut to its start and end, so it neither stops
	// forwarding nor is lost. A last line without its newline is still being
	// written (blog.Writer ends every entry with one); the next pass sends it.
	// Lines decode into the full blog.Entry, so one with a bad timestamp is skipped.
	line := 0
	_ = blog.ForEach(f, func(e *blog.Entry, _ error, terminated bool) error {
		if !terminated {
			return nil
		}
		if line >= *forwarded {
			if e != nil {
				p := client.LogPayload{
					EntryType: string(e.Type),
					FromRole:  e.Role,
					Message:   boundctx.Excerpt(e.Message, maxForwardedMessage),
				}
				if _, postErr := c.PostLog(ticketID, p); postErr != nil {
					log.Printf("executor: post log line %d: %v", line, postErr)
				}
			}
			*forwarded++
		}
		line++
		return nil
	})
}

func readState(ticketDir string) (string, string, error) {
	statePath := filepath.Join(ticketDir, "state.json")
	data, err := os.ReadFile(statePath) //nolint:gosec
	if err != nil {
		return "", "", err
	}

	var state struct {
		Phase string `json:"phase"`
		SHA   string `json:"sha"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return "", "", err
	}
	return state.Phase, state.SHA, nil
}

// Decision: pushCredentialEnv are the variables deploy/shem-entrypoint.sh's git
// credential helpers expand at use time. They are the one value in this
// process's environment that is worth stealing.
var pushCredentialEnv = []string{"GOLEM_PUSH_TOKEN", "GOLEM_GITHUB_TOKEN"}

// Decision: pushMirrorPath is where Golem keeps its own bare clone of a repository, as
// a sibling of the repository rather than a child of it. The agent works
// inside repoPath and is entitled to write anything there; the mirror has to
// be somewhere it is not.
func pushMirrorPath(repoPath string) string {
	repoPath = filepath.Clean(repoPath)
	return filepath.Join(filepath.Dir(repoPath), ".golem-push", filepath.Base(repoPath)+".git")
}

func withoutPushCredential(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			out = append(out, kv)
			continue
		}
		if !slices.Contains(pushCredentialEnv, name) {
			out = append(out, kv)
		}
	}
	return out
}

// Decision: ensureRemoteBaseRef creates createRef on the remote at sha (the pinned
// base) when it does not exist yet; an existing ref is never touched. Runs
// in the credential-carrying push mirror, like pushTicketBranch.
func ensureRemoteBaseRef(ctx context.Context, repoPath, remote, fetchRef, createRef, sha string) error {
	if remote == "" || createRef == "" || sha == "" || fetchRef == "" || fetchRef == createRef {
		return nil
	}
	mirror := pushMirrorPath(repoPath)
	if err := ensurePushMirror(ctx, mirror, remote); err != nil {
		return err
	}
	// Decision: The check-create below races siblings under git's ref locks rather
	// than failing on them, but it shares the mirror's refs/golem-base-fetch
	// scratch ref, so run the whole pass under the per-mirror lock.
	mu := forge.MirrorLock(mirror)
	mu.Lock()
	defer mu.Unlock()
	ls := exec.CommandContext(ctx, "git", "-C", mirror, "ls-remote", remote, "refs/heads/"+createRef)
	out, err := ls.CombinedOutput()
	if err != nil {
		return fmt.Errorf("checking remote for %s: %w\n%s", createRef, err, out)
	}
	if len(bytes.TrimSpace(out)) > 0 {
		return nil
	}
	fetch := exec.CommandContext(ctx, "git", "-C", mirror, "fetch", "--no-tags",
		remote, "+refs/heads/"+fetchRef+":refs/golem-base-fetch")
	if out, err := fetch.CombinedOutput(); err != nil {
		return fmt.Errorf("fetching %s to create %s: %w\n%s", fetchRef, createRef, err, out)
	}
	push := exec.CommandContext(ctx, "git", "-C", mirror, "push", remote, sha+":refs/heads/"+createRef)
	if out, err := push.CombinedOutput(); err != nil {
		// Decision: Children that finish together race this create: both check, both
		// push, one wins. The loser holds an error for the state it wanted
		// — the ref exists — so re-check before reporting a failure.
		verify := exec.CommandContext(ctx, "git", "-C", mirror, "ls-remote", remote, "refs/heads/"+createRef)
		if vout, verr := verify.CombinedOutput(); verr == nil && len(bytes.TrimSpace(vout)) > 0 {
			return nil
		}
		return fmt.Errorf("creating remote ref %s: %w\n%s", createRef, err, out)
	}
	return nil
}

// Decision: does NOT run in the agent's worktree: git reads configuration and
// runs hooks from the repository it is invoked in, all agent-writable
// (core.hooksPath inside the tree, e.g. husky; a local credential.helper
// consulted on approve; url.insteadOf and remote.origin.pushurl redirecting
// the push), so pushing from the worktree with the token in the environment
// would execute committed files with the credential. The branch moves in two
// steps and the token exists in only one: (1) a fetch INTO a Golem-owned bare
// mirror FROM the worktree with the token stripped, so code the agent's repo
// can run during the fetch (uploadpack.packObjectsHook) has no credential to
// take; (2) a push from the mirror, which has no hooks and which the agent
// never writes, with the token. remote comes from the orchestrator's claim,
// not the worktree's origin. Golem has no other push path; agents are denied
// git push by policy.
func pushTicketBranch(ctx context.Context, repoPath, worktreePath, branch, remote string) error {
	mirror := pushMirrorPath(repoPath)
	if err := ensurePushMirror(ctx, mirror, remote); err != nil {
		return err
	}
	// Decision: every child publishes through the same bare mirror; serialize
	// both git operations since fetch writes into the mirror and pushing must
	// not race an integration merge or another fetch.
	mu := forge.MirrorLock(mirror)
	mu.Lock()
	defer mu.Unlock()

	// Decision: Step 1 — token-free. Anything the agent's repo can make git run during
	// this fetch runs without the credential.
	fetch := exec.CommandContext(ctx, "git", "-C", mirror, "fetch", "--no-tags",
		worktreePath, "+"+branch+":"+branch)
	fetch.Env = withoutPushCredential(os.Environ())
	if out, err := fetch.CombinedOutput(); err != nil {
		return fmt.Errorf("git fetch %s into push mirror: %w\n%s", branch, err, out)
	}

	// Decision: Step 2 — carries the credential, in a repository only Golem writes.
	push := exec.CommandContext(ctx, "git", "-C", mirror, "push", remote,
		"+"+branch+":"+branch)
	out, err := push.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git push %s: %w\n%s", branch, err, out)
	}
	return nil
}

// Decision: a plain bare repository with no hooks and no remote of its own:
// the push names its remote explicitly, so nothing about where it pushes can
// be changed by editing config on disk.
func ensurePushMirror(ctx context.Context, mirror, remote string) error {
	if remote == "" {
		return fmt.Errorf("push mirror: no remote for this repository")
	}
	// Decision: git init --bare is not safe to run twice on the same directory at
	// once, and the forge merge lane shares this mirror, so create it under
	// the forge's per-mirror lock.
	mu := forge.MirrorLock(mirror)
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(mirror), 0o750); err != nil {
		return fmt.Errorf("push mirror: %w", err)
	}
	init := exec.CommandContext(ctx, "git", "init", "--bare", "--template=", mirror)
	init.Env = withoutPushCredential(os.Environ())
	if out, err := init.CombinedOutput(); err != nil {
		return fmt.Errorf("push mirror: git init --bare: %w\n%s", err, out)
	}
	return nil
}

func setPushURL(repoPath, url string) {
	var args []string
	if url == "" {
		args = []string{"-C", repoPath, "config", "--local", "--unset", "remote.origin.pushurl"}
	} else {
		args = []string{"-C", repoPath, "config", "--local", "remote.origin.pushurl", url}
	}
	_ = asAgent(exec.Command("git", args...)).Run() //nolint:gosec
}

func repoLocalPath(cfg *config.Config, normalizedRemote string) string {
	for _, r := range cfg.Repos {
		if r.NormalizedRemote == normalizedRemote {
			return r.Path
		}
	}
	return ""
}

// Decision: repoCloneRemote returns the URL to clone from: the one the operator wrote in
// shem.yaml, not the normalized form, which has had ".git" and its case
// stripped and is only meant to identify a repository. Falls back to the given
// remote when no repo is configured for it.
func repoCloneRemote(cfg *config.Config, normalizedRemote string) string {
	for _, r := range cfg.Repos {
		if r.NormalizedRemote == normalizedRemote && r.Remote != "" {
			return r.Remote
		}
	}
	return normalizedRemote
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// Decision: returns an empty body and an error rather than a fabricated one
// when the role cannot run: the orchestrator's minimal honest fallback beats
// a confident description of work nobody described. The issue number is not
// passed; the orchestrator appends the closing reference from the ticket row.
func (e *GolemExecutor) generatePRDescription(ctx context.Context, repoPath, ticketID, model string) (string, error) {
	args := e.Agent.subcommandArgs([]string{"ticket", "pr-description", "--ticket", ticketID}, model)
	cmd := asGolemCLI(exec.CommandContext(ctx, "golem", args...))
	cmd.Dir = repoPath
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(stdout.String()), nil
}

// Decision: startsFromTheTop reports a brainstorm retry with nothing checkpointed: the
// ticket is begun again as a fresh one, because there is no branch state to
// restore or phase to advance from.
func startsFromTheTop(claim *client.ClaimResponse) bool {
	return claim.RetryPhase == "brainstorm" && claim.CheckpointPhase == nil
}
