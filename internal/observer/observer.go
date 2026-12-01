package observer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/leonp92/golem/internal/agentrunner"
	"github.com/leonp92/golem/internal/blog"
)

// Decision: claims signals before dispatching so two goroutines never answer
// the same signal twice. `claimed` is in-memory only; resume-safety comes
// from DispatchForCommit checking the log first, since a FINDING/BLOCKER
// already logged for a role+commitSHA proves the work happened.
type Observer struct {
	logPath string
	runner  agentrunner.Runner
	model   string

	mu      sync.Mutex
	claimed map[string]bool
}

func New(logPath string, runner agentrunner.Runner, model string) *Observer {
	return &Observer{
		logPath: logPath,
		runner:  runner,
		model:   model,
		claimed: make(map[string]bool),
	}
}

func claimKey(role, commitSHA string) string {
	return role + "@" + commitSHA
}

func (o *Observer) IsInFlight(role, commitSHA string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.claimed[claimKey(role, commitSHA)]
}

func alreadyLogged(entries []blog.Entry, role, commitSHA string) bool {
	for _, e := range entries {
		if e.Role == role && e.CommitSHA == commitSHA && (e.Type == blog.TypeFinding || e.Type == blog.TypeBlocker || e.Type == blog.TypeStatus) {
			return true
		}
	}
	return false
}

// Decision: prevents duplicate FINDING/BLOCKER entries for one signal across
// racing goroutines and observer restarts.
func (o *Observer) DispatchForCommit(role, commitSHA, diff, rolePrompt string) error {
	key := claimKey(role, commitSHA)

	o.mu.Lock()
	if o.claimed[key] {
		o.mu.Unlock()
		return nil
	}
	o.claimed[key] = true
	o.mu.Unlock()

	entries, err := blog.ReadAll(o.logPath)
	if err != nil {
		return err
	}
	if alreadyLogged(entries, role, commitSHA) {
		return nil
	}

	for _, name := range []string{"spec.md", "plan.md"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(o.logPath), name))
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("reading %s: %w", name, err)
		}
		if err == nil {
			entries = append(entries, blog.NewEntry("system", blog.TypeStatus, name+":\n"+string(data)))
		}
	}

	result, err := o.runner.RunAgent(context.Background(), role, agentrunner.Context{
		LogSlice:   entries,
		Diff:       diff,
		RolePrompt: rolePrompt,
		SpillDir:   filepath.Join(filepath.Dir(o.logPath), "context"),
	}, o.model)
	if err != nil {
		return err
	}

	// Decision: silence is a valid outcome; it is logged as a STATUS so the
	// reviewer can see the check ran.
	entryType, msg := classify(result.Output), result.Output
	if entryType == "" {
		entryType, msg = blog.TypeStatus, fmt.Sprintf("%s reviewed %s: no findings", role, commitSHA)
	}

	w, err := blog.NewWriter(o.logPath)
	if err != nil {
		return err
	}
	defer func() { _ = w.Close() }()

	e := blog.NewEntry(role, entryType, msg)
	e.CommitSHA = commitSHA
	e.Model = result.Model
	return w.Append(e)
}

func classify(output string) blog.EntryType {
	switch {
	case strings.HasPrefix(output, "BLOCKER:"):
		return blog.TypeBlocker
	case strings.HasPrefix(output, "FINDING:"):
		return blog.TypeFinding
	default:
		return ""
	}
}
