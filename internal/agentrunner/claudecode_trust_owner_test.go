package agentrunner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSetWorkspaceTrusted_LeavesTheFileAgentReadable(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(home, ".claude.json")
	if err := os.WriteFile(configPath, []byte(`{"hasCompletedSetup":true,"projects":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := setWorkspaceTrusted(configPath, "/repos/newly-cloned"); err != nil {
		t.Fatalf("setWorkspaceTrusted: %v", err)
	}

	info, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm&0o044 == 0 {
		t.Errorf("mode = %#o; a file written by root at 0600 is unreadable by the agent "+
			"account that has to load it, and the phase then hangs on \"Not logged in\"", perm)
	}

	var cfg map[string]any
	data, _ := os.ReadFile(configPath) //nolint:errcheck
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("config is not valid JSON after the write: %v", err)
	}
	projects, _ := cfg["projects"].(map[string]any)
	entry, _ := projects["/repos/newly-cloned"].(map[string]any)
	if entry == nil || entry["hasTrustDialogAccepted"] != true {
		t.Errorf("the repo was not trusted: %v", cfg)
	}
}
