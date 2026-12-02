package worker

import (
	"strings"
	"testing"

	"github.com/leonp92/golem/internal/slug"
)

func TestPrompts_CarryTheRealBranchName(t *testing.T) {
	const (
		ticketID = "2de16a96-33bc-40f1-a40e-3e2bd919a331"
		title    = "Share a workflow with the org"
	)
	branch := slug.Branch(title, ticketID)
	if branch == "ticket/"+ticketID {
		t.Fatal("fixture is degenerate: the real branch equals the old guess")
	}

	for _, c := range []struct {
		name   string
		prompt string
	}{
		{"implement", buildImplementPrompt(ticketID, branch, "d")},
		{"revise", buildRevisePrompt(ticketID, branch, "d", "fb")},
	} {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(c.prompt, "branch "+branch) {
				t.Errorf("prompt does not name the real branch %q", branch)
			}
			if strings.Contains(c.prompt, "branch ticket/"+ticketID) {
				t.Errorf("prompt still names the non-existent branch ticket/%s", ticketID)
			}
		})
	}
}
