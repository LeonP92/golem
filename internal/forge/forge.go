package forge

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/leonp92/golem/internal/agentenv"
)

type Status string

const (
	Merged    Status = "merged"
	Contained Status = "contained"
	Conflict  Status = "conflict"
	Moved     Status = "moved"
	Rejected  Status = "rejected"
)

type Result struct {
	Status Status
	SHA    string
	Detail string
}

type Merge struct {
	Mirror      string
	Remote      string
	Branch      string
	HeadSHA     string
	TargetRef   string
	Message     string
	MaxAttempts int
}

const defaultAttempts = 4

type Forge interface {
	HeadSHA(ctx context.Context, remote, branch string) (string, error)
	MergeIntoTarget(ctx context.Context, op Merge) (Result, error)
}

type Git struct{}

// Decision: serializes work per mirror path: two integrations into different
// refs of one repository share the object store and worktree admin, which git
// does not make safe to drive concurrently.
var mirrors sync.Map

func mirrorLock(path string) *sync.Mutex {
	mu, _ := mirrors.LoadOrStore(filepath.Clean(path), &sync.Mutex{})
	return mu.(*sync.Mutex)
}

func MirrorLock(path string) *sync.Mutex { return mirrorLock(path) }

func (Git) HeadSHA(ctx context.Context, remote, branch string) (string, error) {
	out, err := remoteGit(ctx, "", remote, "ls-remote", remote, "refs/heads/"+branch)
	if err != nil {
		return "", fmt.Errorf("ls-remote %s: %w", branch, err)
	}
	fields := strings.Fields(out)
	if len(fields) == 0 {
		return "", nil
	}
	return fields[0], nil
}

func (Git) MergeIntoTarget(ctx context.Context, op Merge) (Result, error) {
	if op.Remote == "" || op.Branch == "" || op.HeadSHA == "" || op.TargetRef == "" {
		return Result{}, fmt.Errorf("forge: remote, branch, head SHA and target ref are all required")
	}
	mu := mirrorLock(op.Mirror)
	mu.Lock()
	defer mu.Unlock()
	if err := ensureMirror(ctx, op.Mirror); err != nil {
		return Result{}, err
	}

	attempts := op.MaxAttempts
	if attempts <= 0 {
		attempts = defaultAttempts
	}
	for attempt := 1; ; attempt++ {
		res, retriable, err := mergeOnce(ctx, op)
		if err != nil {
			return Result{}, err
		}
		if !retriable {
			return res, nil
		}
		if attempt == attempts {
			return Result{}, fmt.Errorf("target kept changing after %d attempts: %s", attempts, res.Detail)
		}
	}
}

// Decision: losing the compare-and-swap because the target moved is the one
// retriable outcome; the next pass merges onto the new head.
func mergeOnce(ctx context.Context, op Merge) (res Result, retriable bool, err error) {
	const headRef = "refs/golem/forge/head"
	const targetRef = "refs/golem/forge/target"
	fetchSpec := fmt.Sprintf("+refs/heads/%s:%s", op.Branch, headRef)
	targetSpec := fmt.Sprintf("+refs/heads/%s:%s", op.TargetRef, targetRef)
	if out, ferr := remoteGit(ctx, op.Mirror, op.Remote, "fetch", "--no-tags", op.Remote, fetchSpec); ferr != nil {
		return Result{}, false, fmt.Errorf("fetching %s: %w\n%s", op.Branch, ferr, out)
	}
	head, err := git(ctx, op.Mirror, "rev-parse", "--verify", headRef)
	if err != nil {
		return Result{}, false, fmt.Errorf("branch %s is not on the remote: %w", op.Branch, err)
	}
	if head != op.HeadSHA {
		return Result{Status: Moved, Detail: fmt.Sprintf("remote head is %s, gated on %s", head, op.HeadSHA)}, false, nil
	}
	_ = run(ctx, op.Mirror, "update-ref", "-d", targetRef)
	target := ""
	if out, ferr := remoteGit(ctx, op.Mirror, op.Remote, "fetch", "--no-tags", op.Remote, targetSpec); ferr != nil {
		if !strings.Contains(out, "couldn't find remote ref") {
			return Result{}, false, fmt.Errorf("fetching target %s: %w\n%s", op.TargetRef, ferr, out)
		}
	} else if t, terr := git(ctx, op.Mirror, "rev-parse", "--verify", targetRef); terr == nil {
		target = t
	}
	if target == "" {
		out, perr := remoteGit(ctx, op.Mirror, op.Remote, "push", "--force-with-lease=refs/heads/"+op.TargetRef+":", op.Remote, head+":refs/heads/"+op.TargetRef)
		if perr == nil {
			return Result{Status: Merged, SHA: head, Detail: "created " + op.TargetRef}, false, nil
		}
		if targetChanged(out) || strings.Contains(out, "already exists") {
			return Result{Status: Rejected, Detail: out}, true, nil
		}
		return Result{Status: Rejected, Detail: out}, false, nil
	}
	if err := run(ctx, op.Mirror, "merge-base", "--is-ancestor", head, target); err == nil {
		return Result{Status: Contained, SHA: target}, false, nil
	}

	worktree := op.Mirror + ".worktree"
	_ = run(ctx, op.Mirror, "worktree", "remove", "--force", worktree)
	if out, werr := git(ctx, op.Mirror, "worktree", "add", "--detach", worktree, target); werr != nil {
		return Result{}, false, fmt.Errorf("worktree for the merge: %w\n%s", werr, out)
	}
	defer func() { _ = run(ctx, op.Mirror, "worktree", "remove", "--force", worktree) }()

	msg := op.Message
	if msg == "" {
		msg = fmt.Sprintf("Merge %s into %s", op.Branch, op.TargetRef)
	}
	_, merr := git(ctx, worktree,
		"-c", "user.name=golem", "-c", "user.email=golem@localhost",
		"merge", "--no-ff", "-m", msg, head)
	if merr != nil {
		files, _ := git(ctx, worktree, "diff", "--name-only", "--diff-filter=U")
		_ = run(ctx, worktree, "merge", "--abort")
		if files == "" {
			return Result{}, false, fmt.Errorf("merging %s: %w", op.Branch, merr)
		}
		return Result{Status: Conflict, Detail: files}, false, nil
	}
	merged, err := git(ctx, worktree, "rev-parse", "HEAD")
	if err != nil {
		return Result{}, false, fmt.Errorf("reading the merge commit: %w", err)
	}

	out, perr := remoteGit(ctx, op.Mirror, op.Remote, "push", "--force-with-lease=refs/heads/"+op.TargetRef+":"+target, op.Remote, merged+":refs/heads/"+op.TargetRef)
	if perr == nil {
		return Result{Status: Merged, SHA: merged}, false, nil
	}
	if targetChanged(out) {
		return Result{Status: Rejected, Detail: out}, true, nil
	}
	return Result{Status: Rejected, Detail: out}, false, nil
}

func targetChanged(out string) bool {
	return strings.Contains(out, "non-fast-forward") || strings.Contains(out, "fetch first") || strings.Contains(out, "stale info") || strings.Contains(out, "cannot lock ref")
}

func ensureMirror(ctx context.Context, mirror string) error {
	if mirror == "" {
		return fmt.Errorf("forge: no mirror path")
	}
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(mirror), 0o750); err != nil {
		return fmt.Errorf("forge mirror: %w", err)
	}
	if out, err := git(ctx, "", "init", "--bare", "--template=", mirror); err != nil {
		return fmt.Errorf("forge mirror: git init --bare: %w\n%s", err, out)
	}
	return nil
}

// Decision: keeps agent-owned local repositories out of the privileged Git
// boundary: transport helpers inherit these command-level overrides, which
// beat the repository's own config.
func remoteGit(ctx context.Context, dir, remote string, args ...string) (string, error) {
	local := filepath.IsAbs(remote) || strings.HasPrefix(remote, "file://") || !strings.Contains(remote, ":")
	if !local {
		return git(ctx, dir, args...)
	}
	path := remote
	if strings.HasPrefix(remote, "file://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", err
		}
		path = u.Path
		if u.Host != "" && u.Host != "localhost" {
			path = "//" + u.Host + path
		}
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	quotedPath := strings.ReplaceAll(filepath.ToSlash(path), "'", "'\\''")
	quotedGitDir := strings.ReplaceAll(filepath.ToSlash(filepath.Join(path, ".git")), "'", "'\\''")
	trust := " -c 'safe.directory=" + quotedPath + "' -c 'safe.directory=" + quotedGitDir + "'"
	helper := "--upload-pack=git" + trust + " -c core.hooksPath=/dev/null -c core.alternateRefsCommand=true -c uploadpack.packObjectsHook=env upload-pack"
	if args[0] == "push" {
		helper = "--receive-pack=git" + trust + " -c core.hooksPath=/dev/null -c core.alternateRefsCommand=true receive-pack"
	}
	args = append([]string{args[0], helper}, args[1:]...)
	return gitEnv(ctx, dir, agentenv.Environ(), args...)
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitEnv(ctx, dir, nil, args...)
}

func gitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	// Decision: repository discovery must not read the daemon's working
	// directory, which may be an agent-owned checkout.
	if dir == "" {
		isolated, err := os.MkdirTemp("", "golem-forge-")
		if err != nil {
			return "", err
		}
		defer func() { _ = os.Remove(isolated) }()
		dir = isolated
		if env == nil {
			env = os.Environ()
		}
		env = append(env, "GIT_CEILING_DIRECTORIES="+filepath.Dir(isolated))
	}
	args = append([]string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", args...)
	if env == nil {
		env = os.Environ()
	}
	cmd.Dir, cmd.Env = dir, append(env, "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		out := stdout.String() + stderr.String()
		return out, fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func run(ctx context.Context, dir string, args ...string) error {
	_, err := git(ctx, dir, args...)
	return err
}
