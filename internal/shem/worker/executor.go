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
	Forge       forge.Forge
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

func (e *GolemExecutor) RunTicket(ctx context.Context, cfg *config.Config, c *client.Client, claim *client.ClaimResponse) error {
	repoPath := repoLocalPath(cfg, claim.RepoRemote)
	if repoPath == "" {
		return fmt.Errorf("no local path for repo %q", claim.RepoRemote)
	}

	if err := CloneIfMissing(ctx, repoPath, repoCloneRemote(cfg, claim.RepoRemote)); err != nil {
		return fmt.Errorf("preparing %s: %w", repoPath, err)
	}

	if err := evidence.CheckCheckout(repoPath); err != nil {
		return err
	}
	if err := agentenv.EnsureOwnership(repoPath); err != nil {
		log.Printf("executor: %v", err)
	}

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
		if startPhase == "brainstorm" || startPhase == "plan" {
			startPhase = nextPhaseAfterCheckpoint(startPhase)
			postStatus(c, ticketID, "Resuming validated "+*claim.CheckpointPhase+" — continuing at "+startPhase)
		}
	} else {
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
			return e.finishWorkPhase(ctx, cfg, c, claim, repoPath, ticketDir, "Revision", claim.Branch)

		default:
			log.Printf("executor: unknown start phase %q, falling through to implement", phase)
			phase = "implement"
		}
	}
}

// Decision: the -- before the description is load-bearing: it is untrusted
// issue text, and without it a body starting with - or equal to
// --from-issue=N is parsed as a flag.
func golemTicketNewArgs(ticketID, branch, description, backendConfig, baseSHA string, accept ...string) []string {
	args := []string{"ticket", "new", "--ticket-id", ticketID, "--branch", branch,
		"--backend-config", backendConfig}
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

// Decision: the shem, not the agent, runs the review gate: Claude Code strips
// the model credential from the agent's shell, and a gate must not depend on
// the agent remembering to run it.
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

// Decision: runs repository commands as the agent account without golem's
// credentials: the agent controls the repo (hooks, fsmonitor, gate commands),
// so root there would leak the push token.
func asAgent(cmd *exec.Cmd) *exec.Cmd {
	cmd.Env = agentenv.Environ()
	agentenv.DropPrivileges(cmd)
	return cmd
}

func asGolemCLI(cmd *exec.Cmd) *exec.Cmd {
	cmd.Env = agentenv.GolemCLIEnviron()
	agentenv.DropPrivileges(cmd)
	return cmd
}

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

func toOrchestratorPhase(localPhase string) string {
	switch localPhase {
	case "review", "closed":
		return "ready-for-review"
	default:
		return localPhase
	}
}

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

const maxForwardedMessage = 64 << 10

func forwardNewLines(logPath string, ticketID string, forwarded *int, c *client.Client) {
	f, err := os.Open(logPath) //nolint:gosec
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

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

var pushCredentialEnv = []string{"GOLEM_PUSH_TOKEN", "GOLEM_GITHUB_TOKEN"}

// Decision: the push mirror is a sibling of the repository, not a child: the
// agent may write anything inside the repo.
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

func ensureRemoteBaseRef(ctx context.Context, repoPath, remote, fetchRef, createRef, sha string) error {
	if remote == "" || createRef == "" || sha == "" || fetchRef == "" || fetchRef == createRef {
		return nil
	}
	mirror := pushMirrorPath(repoPath)
	if err := ensurePushMirror(ctx, mirror, remote); err != nil {
		return err
	}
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
		verify := exec.CommandContext(ctx, "git", "-C", mirror, "ls-remote", remote, "refs/heads/"+createRef)
		if vout, verr := verify.CombinedOutput(); verr == nil && len(bytes.TrimSpace(vout)) > 0 {
			return nil
		}
		return fmt.Errorf("creating remote ref %s: %w\n%s", createRef, err, out)
	}
	return nil
}

// Decision: push runs from a Golem-owned bare mirror, not the agent's
// worktree: git reads config and hooks from the repo it runs in, all
// agent-writable. Step 1 fetches into the mirror with the token stripped;
// step 2 pushes from the mirror with the token.
func pushTicketBranch(ctx context.Context, repoPath, worktreePath, branch, remote string) error {
	mirror := pushMirrorPath(repoPath)
	if err := ensurePushMirror(ctx, mirror, remote); err != nil {
		return err
	}
	mu := forge.MirrorLock(mirror)
	mu.Lock()
	defer mu.Unlock()

	fetch := exec.CommandContext(ctx, "git", "-C", mirror, "fetch", "--no-tags",
		worktreePath, "+"+branch+":"+branch)
	fetch.Env = withoutPushCredential(os.Environ())
	if out, err := fetch.CombinedOutput(); err != nil {
		return fmt.Errorf("git fetch %s into push mirror: %w\n%s", branch, err, out)
	}

	push := exec.CommandContext(ctx, "git", "-C", mirror, "push", remote,
		"+"+branch+":"+branch)
	out, err := push.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git push %s: %w\n%s", branch, err, out)
	}
	return nil
}

func ensurePushMirror(ctx context.Context, mirror, remote string) error {
	if remote == "" {
		return fmt.Errorf("push mirror: no remote for this repository")
	}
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

func startsFromTheTop(claim *client.ClaimResponse) bool {
	return claim.RetryPhase == "brainstorm" && claim.CheckpointPhase == nil
}
