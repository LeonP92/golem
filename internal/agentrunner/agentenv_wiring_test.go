package agentrunner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Decision: the CLI path also runs an agent on untrusted issue text, with no
// approval gate, so the claim that the agent never sees golem's credentials
// must hold here too. The shem worker has the mirror of this file; gate
// commands are covered in internal/gate/env_test.go.

func fakeClaude(t *testing.T) string {
	t.Helper()
	skipWithoutShell(t)
	dir := t.TempDir()
	dump := filepath.Join(dir, "env.txt")
	script := "#!/bin/sh\nenv > " + dump + "\ncat > /dev/null\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dump
}

func TestRunAgentGivesTheAgentAScopedEnvironment(t *testing.T) {
	dump := fakeClaude(t)
	t.Setenv("GOLEM_GITHUB_TOKEN", "ghp_must_not_reach_the_agent")
	t.Setenv("GOLEM_SHEM_API_KEY", "must-not-reach-the-agent")
	t.Setenv("ORCHESTRATOR_DB", "/data/orchestrator.db")
	t.Setenv("ANTHROPIC_API_KEY", "sk-the-agent-needs-this")

	runner := ClaudeCode{opts: Options{RepoRoot: t.TempDir()}}
	if _, err := runner.RunAgent(context.Background(), "developer", Context{RolePrompt: "do the thing"}, ""); err != nil {
		t.Fatalf("RunAgent: %v", err)
	}

	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("read the agent's environment: %v", err)
	}
	seen := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")

	for _, kv := range seen {
		if strings.HasPrefix(kv, "GOLEM_") || strings.HasPrefix(kv, "ORCHESTRATOR_DB=") {
			t.Errorf("the agent process received %q", kv)
		}
	}
	var sawKey bool
	for _, kv := range seen {
		if kv == "ANTHROPIC_API_KEY=sk-the-agent-needs-this" {
			sawKey = true
		}
	}
	if !sawKey {
		t.Errorf("the agent process did not receive ANTHROPIC_API_KEY; it cannot reach a model\ngot: %v", seen)
	}
}
