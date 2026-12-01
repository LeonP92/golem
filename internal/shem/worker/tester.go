package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/agentrunner"
	"github.com/leonp92/golem/internal/blog"
	"github.com/leonp92/golem/internal/evidence"
	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/roles"
	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/tester"
	"github.com/leonp92/golem/internal/ticket"
)

// runTesterStage runs the tester role on the head just pushed and posts
// its verdict. Failures are reported on the ticket and swallowed: the
// lane simply waits for a verdict.
// It returns the verdict it recorded ("" when none could be recorded):
// the epic merge lane keys off it.
func (e *GolemExecutor) runTesterStage(ctx context.Context, c *client.Client,
	claim *client.ClaimResponse, repoPath, worktree, ticketDir string) string {

	head, herr := worktreeHead(ctx, worktree)
	if herr != nil || head == "" {
		postStatus(c, claim.TicketID, "Tester stage skipped: no readable head in the worktree")
		return ""
	}

	role, err := loadRole(repoPath, "tester")
	if err != nil {
		postStatus(c, claim.TicketID, "Tester stage skipped: no tester role available")
		return ""
	}

	prompt, err := buildTesterPrompt(ctx, string(role), claim, worktree, ticketDir, head)
	if err != nil {
		postStatus(c, claim.TicketID, "Tester stage could not read candidate evidence: "+firstLineOf(err.Error()))
		return ""
	}

	logPath := filepath.Join(ticketDir, "agent-tester.log")
	f, err := os.Create(logPath) //nolint:gosec
	if err != nil {
		postStatus(c, claim.TicketID, "Tester stage could not open its log: "+err.Error())
		return ""
	}
	defer func() { _ = f.Close() }()
	var buf bytes.Buffer
	model := e.claimModel(c, claim, models.StageTest)
	postStatus(c, claim.TicketID, "Tester stage running against "+shortSHA(head))
	if err := e.Agent.Adapter.RunPhase(ctx, worktree, prompt, io.MultiWriter(f, &buf), model); err != nil {
		postStatus(c, claim.TicketID, "Tester stage failed to run: "+firstLineOf(err.Error()))
		log.Printf("executor: tester stage for %s: %v", claim.TicketID, err)
		return ""
	}

	v, found := tester.ParseVerdict(buf.String())
	if !found {
		// No readable verdict is not a pass: record nothing, and the lane
		// stays blocked. The ticket log says why.
		postStatus(c, claim.TicketID, "Tester stage produced no readable verdict; auto-merge stays blocked")
		return ""
	}
	// The posted head is the one measured, never the agent's claim; a
	// mismatch or a head that moved during the run is not a pass.
	verdict := strings.ToLower(v.Verdict)
	if after, _ := worktreeHead(ctx, worktree); v.HeadSHA != head || after != head {
		postStatus(c, claim.TicketID, fmt.Sprintf("Tester reported head %s, candidate is %s (now %s); recording as inconclusive",
			shortSHA(v.HeadSHA), shortSHA(head), shortSHA(after)))
		verdict = "inconclusive"
	}
	// Epic children report to their run (the lane consumes the verdict);
	// a standalone ticket records the same structured verdict on itself.
	if claim.Epic != nil {
		err = c.PostEpicVerdict(claim.Epic.EpicID, client.EpicVerdictPayload{
			EpicNodeKey: claim.Epic.NodeKey,
			HeadSHA:     head,
			BaseSHA:     v.BaseSHA,
			Verdict:     verdict,
			Scenarios:   v.Scenarios,
			Evidence:    v.Evidence,
			Backend:     model,
		})
	} else {
		err = c.PostTicketVerdict(claim.TicketID, client.TicketVerdictPayload{
			HeadSHA:   head,
			BaseSHA:   v.BaseSHA,
			Verdict:   verdict,
			Scenarios: v.Scenarios,
			Evidence:  v.Evidence,
			Backend:   model,
		})
	}
	if err != nil {
		postStatus(c, claim.TicketID, "Tester verdict could not be recorded: "+firstLineOf(err.Error()))
		log.Printf("executor: post tester verdict for %s: %v", claim.TicketID, err)
		return ""
	}
	postStatus(c, claim.TicketID, "Tester verdict recorded: "+verdict)
	return verdict
}

// Supply the source as data: a tester that cannot run tools still needs the
// exact comparison base and the complete candidate diff to judge correctness.
func buildTesterPrompt(ctx context.Context, role string, claim *client.ClaimResponse, worktree, ticketDir, head string) (string, error) {
	state, err := ticket.Load(ticketDir)
	if err != nil {
		return "", err
	}
	if state.BranchBaseSHA == "" {
		return "", fmt.Errorf("candidate has no pinned base SHA")
	}
	cmd := asAgent(exec.CommandContext(ctx, "git", "diff", testerDiffBase(ctx, worktree, claim.BaseBranch, head, state.BranchBaseSHA)+"..."+head))
	cmd.Dir = worktree
	diff, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("reading candidate diff: %w", err)
	}
	evidence := fmt.Sprintf("Repository: %s\nHead SHA under test: %s\nBase SHA: %s\n\nAcceptance criteria:\n%s\n", claim.RepoRemote, head, state.BranchBaseSHA, claim.Description)
	// Acceptance commands are plan-node data; a standalone ticket has no
	// plan; its exact-head gate evidence is supplied below.
	var acceptanceCommands []string
	if claim.Epic != nil {
		acceptanceCommands = claim.Epic.AcceptanceCommands
	}
	evidence += acceptanceEvidence(ctx, worktree, acceptanceCommands)
	if claim.Epic == nil {
		// Standalone tickets have repository gates rather than plan commands.
		// Reuse the most recent result for this head, never a stale candidate.
		entries, err := blog.ReadAll(filepath.Join(ticketDir, "log.jsonl"))
		if err != nil {
			return "", fmt.Errorf("reading verification evidence: %w", err)
		}
		for i := len(entries) - 1; i >= 0; i-- {
			entry := entries[i]
			if (entry.Role == "gate" || entry.Role == "worker") && strings.Contains(entry.Message, "head="+head) {
				evidence += "\n## Verification recorded at this exact head\n" + entry.Message + "\n"
				break
			}
		}
	}
	evidence += qaEvidenceFor(ticketDir, head)
	return agentrunner.BuildPrompt(agentrunner.Context{
		RolePrompt: role + tester.Contract + "\nYou cannot run commands in this session. Judge the candidate diff and acceptance results supplied as data. A non-zero acceptance exit is a FAIL.\n",
		Diff:       string(diff),
		LogSlice:   []blog.Entry{blog.NewEntry("worker", blog.TypeStatus, evidence)},
		SpillDir:   filepath.Join(ticketDir, "context"),
	}), nil
}

// loadRole reads the repo's role prompt. A repo initialized before the role
// existed has no file; the embedded default is the text the unpack would write.
func loadRole(repoPath, name string) ([]byte, error) {
	if role, err := os.ReadFile(filepath.Join(repoPath, ".golem", "roles", name+".md")); err == nil {
		return role, nil
	}
	return roles.Defaults.ReadFile("defaults/" + name + ".md")
}

func shortSHA(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

// acceptanceResult is one command's outcome in the tester sandbox.
type acceptanceResult struct {
	Cmd      string
	Exit     int
	Isolated bool
	Output   []byte // the tail of the combined output
}

func (r acceptanceResult) failed() bool { return r.Exit != 0 }

// acceptanceTimeout bounds one acceptance command.
const acceptanceTimeout = 10 * time.Minute

// runAcceptance runs each command in the tester sandbox (no secrets; no
// network where the host can isolate it), each bounded by timeout. The
// output is redacted: it is posted to the ticket log and read by models.
func runAcceptance(ctx context.Context, worktree string, cmds []string, timeout time.Duration) []acceptanceResult {
	results := make([]acceptanceResult, len(cmds))
	for i, c := range cmds {
		cctx, cancel := context.WithTimeout(ctx, timeout)
		cmd, isolated := tester.Command(cctx, worktree, "sh", "-c", c)
		out, exit := tester.Run(cmd)
		cancel()
		if len(out) > 4000 {
			out = out[len(out)-4000:]
		}
		results[i] = acceptanceResult{Cmd: c, Exit: exit, Isolated: isolated, Output: []byte(evidence.Clean(string(out)))}
	}
	return results
}

func renderAcceptance(results []acceptanceResult) string {
	var b strings.Builder
	for _, r := range results {
		fmt.Fprintf(&b, "$ %s\nexit=%d network_isolated=%t\n%s\n\n", r.Cmd, r.Exit, r.Isolated, r.Output)
	}
	return b.String()
}

// acceptanceEvidence renders the node's acceptance commands, run in the
// tester sandbox, for the tester, which cannot execute anything itself.
func acceptanceEvidence(ctx context.Context, worktree string, cmds []string) string {
	if len(cmds) == 0 {
		return "\n## Acceptance results\n\n(no acceptance commands)\n"
	}
	return "\n## Acceptance results (run by the worker in the tester sandbox)\n\n" +
		renderAcceptance(runAcceptance(ctx, worktree, cmds, acceptanceTimeout))
}

// testerDiffBase is where the candidate diff starts: the merge-base with the
// live base branch, so siblings merged since the pin do not appear as this
// candidate's work. The pinned SHA stays the verdict's base and the fallback.
func testerDiffBase(ctx context.Context, worktree, baseBranch, head, pinned string) string {
	if baseBranch == "" {
		return pinned
	}
	for _, ref := range []string{"origin/" + baseBranch, baseBranch} {
		cmd := asAgent(exec.CommandContext(ctx, "git", "merge-base", ref, head))
		cmd.Dir = worktree
		if out, err := cmd.Output(); err == nil && strings.TrimSpace(string(out)) != "" {
			return strings.TrimSpace(string(out))
		}
	}
	return pinned
}
