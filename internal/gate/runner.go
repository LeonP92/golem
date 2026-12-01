package gate

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/leonp92/golem/internal/agentenv"
	"github.com/leonp92/golem/internal/config"
	"github.com/leonp92/golem/internal/evidence"
)

type Result struct {
	Passed  bool
	Output  string
	Failure *Failure
}

// Decision: a gate command is a line of shell from the agent-editable
// .golem/config.yaml, so it runs with the agent's allow-listed environment,
// never Golem's credentials.
func Run(dir string, cfg config.GateConfig) (Result, error) {
	var output strings.Builder
	env := agentenv.Environ()
	commands := append(append([]string{}, cfg.EnvironmentChecks...), cfg.Commands...)
	for i, command := range commands {
		cmd := exec.Command("sh", "-c", command)
		cmd.Dir = dir
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		output.WriteString(evidence.Clean(string(out)))
		if err != nil {
			exit := -1
			var status *exec.ExitError
			if errors.As(err, &status) {
				exit = status.ExitCode()
			}
			kind := "code"
			if i < len(cfg.EnvironmentChecks) || exit == 126 || exit == 127 || status == nil {
				kind = "environment"
			}
			failure := &Failure{Kind: kind, Command: command, ExitCode: exit}
			text := output.String()
			if kind == "environment" {
				text = fmt.Sprintf("%s %s\n%s", evidence.EnvironmentMarker, failure, text)
			}
			return Result{Passed: false, Output: text, Failure: failure}, nil
		}
	}
	return Result{Passed: true, Output: output.String()}, nil
}
