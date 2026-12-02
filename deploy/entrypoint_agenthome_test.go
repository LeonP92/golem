package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEntrypointCopiesTheSessionToTheAgentHome(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "deploy", "shem-entrypoint.sh"))
	if err != nil {
		t.Fatalf("read entrypoint: %v", err)
	}
	script := string(src)

	if strings.Contains(script, `[ -n "$CLAUDE_HOME" ] && [ -f "$CLAUDE_JSON" ]`) {
		t.Error("the agent's session copy is gated on $CLAUDE_JSON; a mount that carries " +
			"only ~/.claude then leaves the agent with no credentials")
	}
	if !strings.Contains(script, `[ -n "$CLAUDE_HOME" ] && [ -d "$CLAUDE_DIR" ]`) {
		t.Error("the agent's session copy is not gated on the mounted directory")
	}

	for _, silenced := range []string{
		`cp -R "$CLAUDE_DIR/." "$agent_home/.claude/" 2>/dev/null || true`,
		`cp -f "$CLAUDE_JSON" "$agent_home/.claude.json" 2>/dev/null || true`,
	} {
		if strings.Contains(script, silenced) {
			t.Errorf("a failing copy into the agent home is silenced: %s", silenced)
		}
	}

	if !strings.Contains(script, `.credentials.json" ]`) || !strings.Contains(script, "no claude-code credentials") {
		t.Error("the entrypoint no longer checks for claude-code credentials at startup")
	}
}
