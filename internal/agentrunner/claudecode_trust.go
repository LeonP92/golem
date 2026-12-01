package agentrunner

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	"github.com/leonp92/golem/internal/agentenv"
)

// Decision: serialises read-modify-write of ~/.claude.json, which every
// repository shares.
var claudeJSONMu sync.Mutex

func (c ClaudeCode) PrepareHost(repoPath string) error {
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
		configPath := filepath.Join(h, ".claude.json")
		if err := setWorkspaceTrusted(configPath, repoPath); err != nil {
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

func setWorkspaceTrusted(configPath, repoPath string) error {
	claudeJSONMu.Lock()
	defer claudeJSONMu.Unlock()

	raw, err := os.ReadFile(configPath) //nolint:gosec // path derived from the home directory
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", configPath, err)
	}

	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("parsing %s: %w", configPath, err)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}

	projects, _ := cfg["projects"].(map[string]any)
	if projects == nil {
		projects = map[string]any{}
		cfg["projects"] = projects
	}
	entry, _ := projects[repoPath].(map[string]any)
	if entry == nil {
		entry = map[string]any{}
		projects[repoPath] = entry
	}
	if trusted, ok := entry["hasTrustDialogAccepted"].(bool); ok && trusted {
		return nil
	}
	entry["hasTrustDialogAccepted"] = true

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding %s: %w", configPath, err)
	}
	tmp := configPath + ".golem.tmp"
	if err := os.WriteFile(tmp, out, 0o644); err != nil { //nolint:gosec
		return fmt.Errorf("writing %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, configPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replacing %s: %w", configPath, err)
	}
	log.Printf("executor: trusted workspace %s", repoPath)
	return nil
}
