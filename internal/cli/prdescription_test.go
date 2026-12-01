package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/leonp92/golem/internal/cli"
	"github.com/leonp92/golem/internal/roles"
)

// Decision: golem init only unpacks roles into a repo with no .golem, so an
// earlier-initialised repo needs the embedded default; a customised role
// still wins.
func TestPRDescriptionRoleIsShippedAndFallsBack(t *testing.T) {
	t.Run("the role is in the shipped set", func(t *testing.T) {
		found := false
		for _, n := range roles.RoleNames {
			if n == "pr-description" {
				found = true
			}
		}
		if !found {
			t.Error("pr-description is not in roles.RoleNames, so golem init will not write it")
		}
		if _, err := roles.Defaults.ReadFile("defaults/pr-description.md"); err != nil {
			t.Errorf("the default is not embedded: %v", err)
		}
	})

	t.Run("the shipped default states the rules that matter", func(t *testing.T) {
		b, err := roles.Defaults.ReadFile("defaults/pr-description.md")
		if err != nil {
			t.Fatalf("read default: %v", err)
		}
		body := string(b)
		for _, want := range []string{
			"Never invent a number",
			"Screenshots",
			"Expected:",
			"Acceptance criteria",
			"Manual testing",
			"Automated tests",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the role prompt does not mention %q", want)
			}
		}
	})

	t.Run("a missing ticket is refused rather than guessed at", func(t *testing.T) {
		repo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(repo, ".golem"), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		var out, errb bytes.Buffer
		code := cli.TicketPRDescription([]string{"--repo", repo, "--ticket", "nope"}, &out, &errb)
		if code == 0 {
			t.Error("a missing ticket returned success")
		}
		if out.Len() != 0 {
			t.Errorf("wrote a body for a ticket that does not exist: %q", out.String())
		}
	})

	t.Run("no ticket id is a usage error", func(t *testing.T) {
		var out, errb bytes.Buffer
		if code := cli.TicketPRDescription(nil, &out, &errb); code == 0 {
			t.Error("missing --ticket returned success")
		}
		if !strings.Contains(errb.String(), "usage:") {
			t.Errorf("no usage line: %q", errb.String())
		}
	})
}
