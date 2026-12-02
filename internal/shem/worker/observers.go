package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/leonp92/golem/internal/shem/client"
)

var observerRoles = []string{"convention-enforcer", "spec-adherence"}

func (e *GolemExecutor) observe(ctx context.Context, c *client.Client, repoPath, ticketDir, ticketID, baseBranch, model string) {
	if err := e.runObservers(ctx, repoPath, filepath.Join(ticketDir, "worktree"), ticketID, baseBranch, model); err != nil {
		postStatus(c, ticketID, "Observers failed to run: "+firstLineOf(err.Error()))
		log.Printf("executor: observers for %s: %v", ticketID, err)
	}
}

func (e *GolemExecutor) runObservers(ctx context.Context, repoPath, worktree, ticketID, baseBranch, model string) error {
	head, err := worktreeHead(ctx, worktree)
	if err != nil {
		return fmt.Errorf("observers: resolving the commit to review: %w", err)
	}
	var errs []error
	for _, role := range observerRoles {
		if _, err := os.Stat(filepath.Join(repoPath, ".golem", "roles", role+".md")); err != nil {
			continue
		}
		args := []string{"observer", "dispatch", "--ticket", ticketID, "--role", role, "--commit", head}
		if baseBranch != "" {
			args = append(args, "--base", "origin/"+baseBranch)
		}
		args = e.Agent.subcommandArgs(args, model)
		cmd := asGolemCLI(exec.CommandContext(ctx, "golem", args...))
		cmd.Dir = repoPath
		if out, err := cmd.CombinedOutput(); err != nil {
			errs = append(errs, fmt.Errorf("observer %s: %w\n%s", role, err, out))
		}
	}
	return errors.Join(errs...)
}

func worktreeHead(ctx context.Context, worktree string) (string, error) {
	return revParse(ctx, worktree, "HEAD")
}
