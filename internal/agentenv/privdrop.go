package agentenv

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"sync"
)

// Decision: the shem itself stays root: it holds the push credential, and
// dropping it would leave it reachable by the agent anyway.
const UserEnv = "GOLEM_AGENT_USER"

type agentAccount struct {
	UID, GID uint32
	Name     string
	Home     string
}

var (
	agentOnce sync.Once
	agentAcct *agentAccount
)

func onceReset() sync.Once { return sync.Once{} }

// Decision: nil when not root (CLI mode, go run, tests) or the account does
// not exist. In the container, running the agent as root makes
// GOLEM_GITHUB_TOKEN readable from /proc/1/environ, so a fallback to root is
// logged loudly.
func User() *agentAccount {
	agentOnce.Do(func() {
		name := os.Getenv(UserEnv)
		if name == "" {
			return
		}
		if os.Geteuid() != 0 {
			// Decision: Not root: there is no privilege to drop, and setting
			// Credential would fail with EPERM.
			return
		}
		u, err := user.Lookup(name)
		if err != nil {
			log.Printf("agentenv: SECURITY: %s=%q but that account does not exist; "+
				"the agent will run as root and can read the push credential from "+
				"/proc/1/environ: %v", UserEnv, name, err)
			return
		}
		uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
		gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
		if err1 != nil || err2 != nil {
			log.Printf("agentenv: SECURITY: %s=%q has a non-numeric uid/gid (%q/%q); "+
				"the agent will run as root", UserEnv, name, u.Uid, u.Gid)
			return
		}
		home := u.HomeDir
		if home == "" {
			home = filepath.Join("/home", name)
		}
		agentAcct = &agentAccount{UID: uint32(uid), GID: uint32(gid), Name: name, Home: home}
	})
	return agentAcct
}

// Decision: rewrites the identity variables after the drop; HOME especially,
// since the allow-listed /root is unwritable for the dropped process and
// Claude Code keeps its state there.
func DropPrivileges(cmd *exec.Cmd) {
	acct := User()
	if acct == nil {
		return
	}
	setCredential(cmd, acct.UID, acct.GID)
	cmd.Env = overrideEnv(cmd.Env, map[string]string{
		"HOME":    acct.Home,
		"USER":    acct.Name,
		"LOGNAME": acct.Name,
	})
}

func overrideEnv(env []string, over map[string]string) []string {
	out := make([]string, 0, len(env)+len(over))
	seen := make(map[string]bool, len(over))
	for _, kv := range env {
		name, _, _ := cutEnv(kv)
		if v, ok := over[name]; ok {
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name+"="+v)
			continue
		}
		out = append(out, kv)
	}
	for name, v := range over {
		if !seen[name] {
			out = append(out, name+"="+v)
		}
	}
	return out
}

func cutEnv(kv string) (string, string, bool) {
	for i := 0; i < len(kv); i++ {
		if kv[i] == '=' {
			return kv[:i], kv[i+1:], true
		}
	}
	return kv, "", false
}

// Decision: the shem runs as root and creates the clone and worktree, so the
// dropped agent needs ownership to write code. Failures are reported but not
// fatal: an unwritable repo fails loudly in the phase that follows.
func EnsureOwnership(root string) error {
	acct := User()
	if acct == nil || root == "" {
		return nil
	}
	var fixed, failed int
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Decision: An unreadable subtree is not a reason to abandon the rest.
			return nil //nolint:nilerr
		}
		info, statErr := d.Info()
		if statErr != nil {
			return nil
		}
		if ownedBy(info, acct.UID, acct.GID) {
			return nil
		}
		// Decision: Lchown, not Chown: following a symlink here would hand ownership
		// of whatever it points at — including something outside the
		// repository — to the agent account.
		if chErr := os.Lchown(path, int(acct.UID), int(acct.GID)); chErr != nil {
			failed++
			return nil
		}
		fixed++
		return nil
	})
	if fixed > 0 || failed > 0 {
		log.Printf("agentenv: agent ownership under %s: %d fixed, %d failed", root, fixed, failed)
	}
	if err != nil {
		return fmt.Errorf("preparing %s for the agent account: %w", root, err)
	}
	return nil
}
