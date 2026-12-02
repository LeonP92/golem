package config_test

import (
	"testing"

	"github.com/leonp92/golem/internal/orchestrator/config"
)

func TestPRFixAttempts(t *testing.T) {
	cases := []struct {
		name string
		env  string
		yaml int
		want int
	}{
		{"default", "", 0, 3},
		{"yaml", "", 5, 5},
		{"env wins", "7", 5, 7},
		{"blank env falls through", "", 5, 5},
		{"whitespace env", "  ", 5, 5},
		{"non-numeric env falls back", "lots", 5, 5},

		{"minus one is unlimited", "-1", 5, config.UnlimitedPRFixAttempts},
		{"minus one beats yaml", "-1", 0, config.UnlimitedPRFixAttempts},
		{"other negatives fall back", "-2", 5, 5},
		{"other negatives fall back to default", "-7", 0, 3},

		{"zero env disables auto-fix", "0", 5, 0},
		{"zero yaml disables auto-fix", "", 0, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GOLEM_PR_FIX_ATTEMPTS", c.env)
			g := config.GitHubConfig{PRFixAttempts: c.yaml}
			if got := g.MaxPRFixAttempts(); got != c.want {
				t.Errorf("MaxPRFixAttempts() = %d, want %d (env=%q yaml=%d)", got, c.want, c.env, c.yaml)
			}
		})
	}
}

func TestUnlimitedSentinel(t *testing.T) {
	if config.UnlimitedPRFixAttempts >= 0 {
		t.Fatalf("UnlimitedPRFixAttempts = %d; a non-negative sentinel is "+
			"indistinguishable from a real cap", config.UnlimitedPRFixAttempts)
	}
}
