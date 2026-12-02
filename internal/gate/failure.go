package gate

import (
	"fmt"
	"strings"

	"github.com/leonp92/golem/internal/evidence"
)

type Failure struct {
	Kind     string
	Command  string
	ExitCode int
}

func (f *Failure) String() string {
	return fmt.Sprintf("%s command=%q exit=%d", f.Kind, f.Command, f.ExitCode)
}

func EnvironmentOutput(text string) bool {
	text = strings.TrimSpace(text)
	first, rest, _ := strings.Cut(text, "\n")
	return strings.HasPrefix(text, evidence.EnvironmentMarker) ||
		strings.HasPrefix(first, "review gate could not run") && strings.HasPrefix(rest, evidence.EnvironmentMarker)
}
