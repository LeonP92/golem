package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/agentenv"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/shem/config"
	"github.com/leonp92/golem/internal/ticket"
)

func RecoverTicket(ctx context.Context, claim *client.ClaimResponse, cfg *config.Config, setup func(string) error) error {
	if claim.CheckpointPhase == nil || claim.CheckpointSHA == nil {
		return fmt.Errorf("RecoverTicket: claim has no checkpoint data")
	}

	repoPath := repoLocalPath(cfg, claim.RepoRemote)
	if repoPath == "" {
		return fmt.Errorf("RecoverTicket: no local path for repo %q", claim.RepoRemote)
	}

	if err := CloneIfMissing(ctx, repoPath, repoCloneRemote(cfg, claim.RepoRemote)); err != nil {
		return fmt.Errorf("RecoverTicket: clone: %w", err)
	}

	ticketDir := filepath.Join(repoPath, ".golem", "tickets", claim.TicketID)
	worktreePath := filepath.Join(ticketDir, "worktree")
	worktreeBranch := claim.Branch

	created := false
	if _, err := os.Stat(worktreePath); os.IsNotExist(err) {
		_ = fetchBranchForAgent(ctx, repoPath, claim.RepoRemote, worktreeBranch)
		if err := ensureWorktree(ctx, repoPath, worktreePath, worktreeBranch); err != nil {
			return fmt.Errorf("RecoverTicket: worktree: %w", err)
		}
		created = true
	}

	if sha := safeDeref(claim.CheckpointSHA); sha != "" {
		if err := gitRun(ctx, worktreePath, "reset", "--hard", sha); err != nil {
			return fmt.Errorf("RecoverTicket: reset: %w", err)
		}
	}

	if created {
		if err := setup(worktreePath); err != nil {
			return fmt.Errorf("RecoverTicket: worktree setup: %w", err)
		}
	}

	if err := ReconstructState(ticketDir, worktreePath, claim); err != nil {
		return fmt.Errorf("RecoverTicket: reconstruct state: %w", err)
	}

	if err := RestoreDesignDocuments(ticketDir, claim); err != nil {
		return fmt.Errorf("RecoverTicket: %w", err)
	}

	return nil
}

func RecoverTicketForRetry(ctx context.Context, claim *client.ClaimResponse, cfg *config.Config, setup func(string) error) error {
	if claim.CheckpointPhase == nil || claim.CheckpointSHA == nil {
		return fmt.Errorf("RecoverTicketForRetry: claim has no checkpoint data")
	}
	repoPath := repoLocalPath(cfg, claim.RepoRemote)
	if repoPath == "" {
		return fmt.Errorf("RecoverTicketForRetry: no local path for repo %q", claim.RepoRemote)
	}
	worktreePath := filepath.Join(repoPath, ".golem", "tickets", claim.TicketID, "worktree")
	if branch, err := currentBranch(ctx, worktreePath); err == nil {
		if branch != claim.Branch {
			return fmt.Errorf("RecoverTicketForRetry: existing worktree is on branch %q, want %q; refusing to reset it", branch, claim.Branch)
		}
		ticketDir := filepath.Dir(worktreePath)
		if err := ReconstructState(ticketDir, worktreePath, claim); err != nil {
			return err
		}
		if err := RestoreDesignDocuments(ticketDir, claim); err != nil {
			return fmt.Errorf("RecoverTicketForRetry: %w", err)
		}
		return nil
	} else if _, statErr := os.Stat(worktreePath); statErr == nil {
		return fmt.Errorf("RecoverTicketForRetry: existing worktree branch is unreadable; refusing to reset it: %w", err)
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("RecoverTicketForRetry: inspect worktree: %w", statErr)
	}
	return RecoverTicket(ctx, claim, cfg, setup)
}

func currentBranch(ctx context.Context, worktreePath string) (string, error) {
	cmd := asAgent(exec.CommandContext(ctx, "git", "-C", worktreePath, "symbolic-ref", "--quiet", "--short", "HEAD"))
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func fetchBranchForAgent(ctx context.Context, repoPath, remote, branch string) error {
	mirror := pushMirrorPath(repoPath)
	if err := ensurePushMirror(ctx, mirror, remote); err != nil {
		return err
	}
	ref := "refs/heads/" + branch
	if out, err := exec.CommandContext(ctx, "git", "-C", mirror, "fetch", "--no-tags", remote, "+"+ref+":"+ref).CombinedOutput(); err != nil {
		return fmt.Errorf("git fetch %s into push mirror: %w\n%s", branch, err, out)
	}

	f, err := os.CreateTemp("", "golem-*.bundle")
	if err != nil {
		return err
	}
	bundle := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(bundle) }()
	if out, err := exec.CommandContext(ctx, "git", "-C", mirror, "bundle", "create", bundle, ref).CombinedOutput(); err != nil {
		return fmt.Errorf("git bundle %s: %w\n%s", branch, err, out)
	}
	if acct := agentenv.User(); acct != nil {
		if err := os.Chown(bundle, int(acct.UID), int(acct.GID)); err != nil {
			return err
		}
	}
	return gitRun(ctx, repoPath, "fetch", bundle, "+"+ref+":refs/remotes/origin/"+branch)
}

func ensureWorktree(ctx context.Context, repoPath, worktreePath, branch string) error {
	if gitRun(ctx, repoPath, "rev-parse", "--verify", branch) == nil {
		return gitRun(ctx, repoPath, "worktree", "add", worktreePath, branch)
	}
	if gitRun(ctx, repoPath, "rev-parse", "--verify", "origin/"+branch) == nil {
		return gitRun(ctx, repoPath, "worktree", "add", "--track", "-b", branch, worktreePath, "origin/"+branch)
	}
	return fmt.Errorf("branch %q not found locally or on origin", branch)
}

type blogEntryJSON struct {
	Role      string    `json:"role"`
	Type      string    `json:"type"`
	Message   string    `json:"message"`
	Timestamp time.Time `json:"timestamp"`
}

func ReconstructState(ticketDir, worktreePath string, claim *client.ClaimResponse) error {
	if err := os.MkdirAll(ticketDir, 0o755); err != nil {
		return err
	}

	state, err := restoredTicketState(ticketDir, worktreePath, claim)
	if err != nil {
		return err
	}
	if err := state.Save(ticketDir); err != nil {
		return err
	}

	f, err := os.Create(filepath.Join(ticketDir, "log.jsonl")) //nolint:gosec
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, e := range claim.LogEntries {
		entry := blogEntryJSON{
			Role:      e.FromRole,
			Type:      e.EntryType,
			Message:   e.Message,
			Timestamp: e.CreatedAt,
		}
		if err := enc.Encode(entry); err != nil {
			_ = f.Close()
			return err
		}
	}
	return f.Close()
}

func RestoreDesignDocuments(ticketDir string, claim *client.ClaimResponse) error {
	checkpoint := safeDeref(claim.CheckpointPhase)
	documents, strict := designDocsForCheckpoint(checkpoint, claim.RetryPhase)
	for _, document := range documents {
		path := filepath.Join(ticketDir, document)
		if data, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(data)) > 0 { //nolint:gosec
			continue
		}
		content, ok := latestDocumentEntry(claim.LogEntries, document)
		if !ok {
			reason := fmt.Sprintf("resuming from the %s checkpoint needs %s, "+
				"but it exists neither on this host nor on the orchestrator", checkpoint, document)
			if !strict {
				log.Printf("executor: %s; continuing without it", reason)
				continue
			}
			return fmt.Errorf("%s: requeue the ticket to rerun its design phases", reason)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec
			return fmt.Errorf("restoring %s: %w", document, err)
		}
		log.Printf("executor: restored %s from the orchestrator's posted copy", document)
	}
	return nil
}

func designDocsForCheckpoint(checkpoint, retryPhase string) (documents []string, strict bool) {
	spec, plan := designPhases["brainstorm"].document, designPhases["plan"].document
	switch retryPhase {
	case "brainstorm":
		return nil, false
	case "plan":
		return []string{spec}, true
	case "implement", "review":
		return []string{spec, plan}, false
	}
	switch checkpoint {
	case "brainstorm":
		return []string{spec}, true
	case "plan":
		return []string{spec, plan}, true
	case "implement", "review":
		return []string{spec, plan}, false
	default:
		return nil, false
	}
}

func latestDocumentEntry(entries []db.LogEntry, document string) (string, bool) {
	kind := ""
	for _, dp := range designPhases {
		if dp.document == document {
			kind = dp.docKind
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].EntryType == kind && strings.TrimSpace(entries[i].Message) != "" {
			return entries[i].Message, true
		}
	}
	return "", false
}

func restoredTicketState(ticketDir, worktreePath string, claim *client.ClaimResponse) (*ticket.State, error) {
	state, err := ticket.Load(ticketDir)
	if os.IsNotExist(err) {
		state = &ticket.State{}
	} else if err != nil {
		return nil, err
	}
	state.ID, state.Description, state.Phase = claim.TicketID, claim.Description, ticket.Phase(safeDeref(claim.CheckpointPhase))
	state.Branch, state.WorktreePath = claim.Branch, worktreePath
	if claim.Epic != nil {
		state.AcceptanceCommands = append([]string(nil), claim.Epic.AcceptanceCommands...)
		if state.BranchBaseSHA == "" {
			for _, ref := range []string{claim.BaseBranch, claim.Epic.BaseFallback} {
				if ref == "" {
					continue
				}
				for _, candidate := range []string{"origin/" + ref, ref} {
					cmd := asAgent(exec.Command("git", "merge-base", "HEAD", candidate))
					cmd.Dir = worktreePath
					if out, err := cmd.Output(); err == nil {
						state.BranchBaseSHA = strings.TrimSpace(string(out))
						break
					}
				}
				if state.BranchBaseSHA != "" {
					break
				}
			}
			if state.BranchBaseSHA == "" {
				return nil, fmt.Errorf("recovering epic child: no readable comparison base")
			}
		}
	}
	return state, nil
}

func CloneIfMissing(ctx context.Context, repoPath, remote string) error {
	if isGitRepo(repoPath) {
		return nil
	}
	entries, err := os.ReadDir(repoPath)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return fmt.Errorf("inspecting %s: %w", repoPath, err)
	case len(entries) > 0:
		return fmt.Errorf("%s is not a git repository and is not empty "+
			"(contains %d entr%s, e.g. %q) — clone %s there yourself, or empty "+
			"the directory and let golem clone it",
			repoPath, len(entries), plural(len(entries)), entries[0].Name(), remote)
	}
	if !isSafeRemote(remote) {
		return fmt.Errorf("remote URL scheme not allowed: %q", remote)
	}
	return gitRun(ctx, "", "clone", remote, repoPath)
}

func plural(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

func isGitRepo(repoPath string) bool {
	_, err := os.Stat(filepath.Join(repoPath, ".git"))
	return err == nil
}

func isSafeRemote(remote string) bool {
	for _, prefix := range []string{"https://", "http://", "ssh://", "git://", "git@"} {
		if len(remote) >= len(prefix) && remote[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

func gitRun(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec
	if dir != "" {
		cmd.Dir = dir
		asAgent(cmd)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %v: %w\n%s", args, err, out)
	}
	return nil
}

func safeDeref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
