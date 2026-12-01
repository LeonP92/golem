package agentrunner

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/leonp92/golem/internal/agentenv"
)

// Decision: serialises read-modify-write of ~/.codex/config.toml, which every
// repository shares, so repoMutex cannot guard it.
var codexConfigMu sync.Mutex

// Decision: codex loads a project's .codex/ layer (including the rules file)
// only when the project is trusted, and an unanswered trust prompt in `codex
// exec` leaves the run untrusted. The entrypoint covers directories existing
// at start; this covers repositories cloned on demand.
func (c Codex) PrepareHost(repoPath string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("cannot locate the home directory to trust %s: %w", repoPath, err)
	}
	homes := []string{home}
	acct := agentenv.User()
	if acct != nil {
		homes = append(homes, acct.Home)
	}
	var errs []error
	for _, h := range homes {
		configPath := filepath.Join(h, ".codex", "config.toml")
		if err := trustCodexProject(configPath, repoPath); err != nil {
			errs = append(errs, err)
			continue
		}
		// Decision: this root process wrote a file the agent must read; hand
		// ownership back, as for ~/.claude.json.
		if acct != nil && h == acct.Home {
			if err := os.Chown(configPath, int(acct.UID), int(acct.GID)); err != nil {
				errs = append(errs, fmt.Errorf("could not hand %s back to %s: %w", configPath, acct.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// Decision: an existing entry for the path, in any spelling codex writes, is
// left alone. Appending [projects."<path>"] is safe TOML and disturbs no
// other key.
func trustCodexProject(configPath, repoPath string) error {
	codexConfigMu.Lock()
	defer codexConfigMu.Unlock()

	raw, err := os.ReadFile(configPath) //nolint:gosec // path derived from the home directory
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading %s: %w", configPath, err)
	}
	if strings.Contains(string(raw), fmt.Sprintf("%q", repoPath)) {
		return nil // Decision: an entry naming this path already exists; trust it or not, it is the operator's
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(configPath), err)
	}
	entry := fmt.Sprintf("\n[projects.%q]\ntrust_level = \"trusted\"\n", repoPath)
	f, err := os.OpenFile(configPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // read by the agent account
	if err != nil {
		return fmt.Errorf("opening %s: %w", configPath, err)
	}
	_, err = f.WriteString(entry)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", configPath, err)
	}
	log.Printf("executor: trusted codex project %s", repoPath)
	return nil
}
