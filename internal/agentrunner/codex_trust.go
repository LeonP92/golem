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
// repository shares.
var codexConfigMu sync.Mutex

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
		if acct != nil && h == acct.Home {
			if err := os.Chown(configPath, int(acct.UID), int(acct.GID)); err != nil {
				errs = append(errs, fmt.Errorf("could not hand %s back to %s: %w", configPath, acct.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

func trustCodexProject(configPath, repoPath string) error {
	codexConfigMu.Lock()
	defer codexConfigMu.Unlock()

	raw, err := os.ReadFile(configPath) //nolint:gosec // path derived from the home directory
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("reading %s: %w", configPath, err)
	}
	if strings.Contains(string(raw), fmt.Sprintf("%q", repoPath)) {
		return nil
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
