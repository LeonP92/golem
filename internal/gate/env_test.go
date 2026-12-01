package gate

import (
	"strings"
	"testing"

	"github.com/leonp92/golem/internal/config"
)

// Decision: a gate command is a line of shell out of .golem/config.yaml,
// inside the repository an agent can edit, run later by whichever process
// next runs `golem ticket review`; so it must get the allow-listed
// environment or the agent could read GOLEM_GITHUB_TOKEN from the operator's
// shell. GOLEM_AGENT_ENV remains the escape hatch and cannot re-add the
// GOLEM_ namespace.
func TestRunDoesNotLeakGolemEnvironmentToGateCommands(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		command string
		want    string
	}{
		{
			name:    "the github push credential is not visible",
			env:     map[string]string{"GOLEM_GITHUB_TOKEN": "ghp_must_not_reach_a_gate_command"},
			command: `printf 'SAW[%s]' "$GOLEM_GITHUB_TOKEN"`,
			want:    "SAW[]",
		},
		{
			name:    "nor is the shem api key",
			env:     map[string]string{"GOLEM_SHEM_API_KEY": "must-not-reach-a-gate-command"},
			command: `printf 'SAW[%s]' "$GOLEM_SHEM_API_KEY"`,
			want:    "SAW[]",
		},
		{
			name:    "nor the orchestrator database path",
			env:     map[string]string{"ORCHESTRATOR_DB": "/data/orchestrator.db"},
			command: `printf 'SAW[%s]' "$ORCHESTRATOR_DB"`,
			want:    "SAW[]",
		},
		{
			name:    "a build variable the toolchain needs still is",
			env:     map[string]string{"GOFLAGS": "-mod=mod"},
			command: `printf 'SAW[%s]' "$GOFLAGS"`,
			want:    "SAW[-mod=mod]",
		},
		{
			name:    "PATH still is, or nothing could run at all",
			command: `test -n "$PATH" && printf 'SAW[set]'`,
			want:    "SAW[set]",
		},
		{
			name: "the operator can widen it for a gate that needs more",
			env: map[string]string{
				"GOLEM_AGENT_ENV": "MY_BUILD_SECRET",
				"MY_BUILD_SECRET": "needed-by-the-build",
			},
			command: `printf 'SAW[%s]' "$MY_BUILD_SECRET"`,
			want:    "SAW[[REDACTED]]",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			result, err := Run(t.TempDir(), config.GateConfig{Commands: []string{tt.command}})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if !result.Passed {
				t.Fatalf("gate command failed: %s", result.Output)
			}
			if !strings.Contains(result.Output, tt.want) {
				t.Errorf("the gate command observed %q, want it to contain %q",
					result.Output, tt.want)
			}
		})
	}
}
