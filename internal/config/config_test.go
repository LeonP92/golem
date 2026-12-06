package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTempConfig(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestLoadValidConfig(t *testing.T) {
	path := writeTempConfig(t, `
backend: claude-code
gate:
  commands:
    - "go build ./..."
    - "go test ./..."
tool_policy:
  allow_network: []
  allow_worktree_only: true
ask_and_wait_timeout:
  claude-code: 5m
role_models:
  developer: claude-sonnet-5
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backend != "claude-code" {
		t.Errorf("Backend = %q, want claude-code", cfg.Backend)
	}
	if len(cfg.Gate.Commands) != 2 {
		t.Errorf("Gate.Commands = %v, want 2 entries", cfg.Gate.Commands)
	}
	if !cfg.ToolPolicy.AllowWorktreeOnly {
		t.Error("AllowWorktreeOnly should be true")
	}
	d, err := cfg.AskAndWaitTimeoutFor("claude-code")
	if err != nil {
		t.Fatalf("AskAndWaitTimeoutFor: %v", err)
	}
	if d != 5*time.Minute {
		t.Errorf("timeout = %v, want 5m", d)
	}
}

func TestLoadMissingBackendFails(t *testing.T) {
	path := writeTempConfig(t, `
gate:
  commands: []
`)
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for missing backend, got nil")
	}
}

func TestGitHubBlockDefaultsToNoWrite(t *testing.T) {
	path := writeTempConfig(t, "backend: claude-code\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GitHub.Write {
		t.Error("GitHub.Write defaults to true; it must default to false so an " +
			"orchestrator-managed repo has exactly one writer")
	}
	if cfg.GitHub.Label != "golem" {
		t.Errorf("GitHub.Label = %q, want golem", cfg.GitHub.Label)
	}
}

func TestGitHubBlockParsed(t *testing.T) {
	path := writeTempConfig(t, "backend: claude-code\ngithub:\n  repo: org/repo\n  label: agent\n  write: true\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.GitHub.Repo != "org/repo" || cfg.GitHub.Label != "agent" || !cfg.GitHub.Write {
		t.Errorf("GitHub = %+v, want {org/repo agent true}", cfg.GitHub)
	}
}

func TestAskAndWaitTimeoutForUnknownBackendFails(t *testing.T) {
	path := writeTempConfig(t, `
backend: claude-code
ask_and_wait_timeout:
  claude-code: 5m
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, err := cfg.AskAndWaitTimeoutFor("codex"); err == nil {
		t.Fatal("expected error for unconfigured backend timeout, got nil")
	}
}

func TestWorktreeOnlyDefaultsOnUnlessDisabled(t *testing.T) {
	for body, want := range map[string]bool{
		"backend: claude-code\n": true,
		"backend: claude-code\ntool_policy:\n  allow_network: [a.test]\n":    true,
		"backend: claude-code\ntool_policy:\n  allow_worktree_only: false\n": false,
	} {
		cfg, err := Load(writeTempConfig(t, body))
		if err != nil || cfg.ToolPolicy.AllowWorktreeOnly != want {
			t.Fatalf("%q: got %v, %v; want %v", body, cfg, err, want)
		}
	}
}

func TestRoleSkills(t *testing.T) {
	cfg, err := Load(writeTempConfig(t, "backend: claude-code\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.RoleSkills("reviewer"); got != nil {
		t.Errorf("unset = %v, want nil", got)
	}
	cfg, err = Load(writeTempConfig(t, "backend: claude-code\nroles:\n  reviewer:\n    skills: [a, b, a]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.RoleSkills("reviewer"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("reviewer = %v, want [a b]", got)
	}
}

func TestRoleSkillsRejected(t *testing.T) {
	for name, body := range map[string]string{
		"developer": "roles:\n  developer:\n    skills: [a]\n",
		"traversal": "roles:\n  reviewer:\n    skills: [\"../x\"]\n",
	} {
		if _, err := Load(writeTempConfig(t, "backend: claude-code\n"+body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}
