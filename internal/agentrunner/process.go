package agentrunner

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/agentenv"
	"github.com/leonp92/golem/internal/evidence"
)

func agentCmd(ctx context.Context, o Options, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // argv is adapter-built; the model id is validated
	cmd.Dir = dir
	cmd.Env = append(agentenv.Environ(), agentenv.FilterPairs(o.Env)...)
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			cmd.Env = append(cmd.Env, "PWD="+abs)
		}
	}
	agentenv.DropPrivileges(cmd)
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func runAgentCmd(cmd *exec.Cmd) error {
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		return nil
	}
	return err
}

func runCleaned(cmd *exec.Cmd, prompt string, out io.Writer) error {
	cmd.Stdin = strings.NewReader(evidence.Clean(prompt))
	safe := evidence.NewWriter(out)
	cmd.Stdout, cmd.Stderr = safe, safe
	runErr := runAgentCmd(cmd)
	if flushErr := safe.Flush(); runErr == nil {
		return flushErr
	}
	return runErr
}
