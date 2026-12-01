package main

import (
	"strings"
	"testing"
)

// Decision: pins that a token alone starts the worker; ingestAll re-reads
// enabled repos each pass, so a repo enabled at runtime is picked up.
func TestGitHubSyncPlan(t *testing.T) {
	tests := []struct {
		name         string
		token        string
		enabledRepos int64
		wantStart    bool
		wantLogHas   string
	}{
		{
			name:         "no token and no repos stays off",
			token:        "",
			enabledRepos: 0,
			wantStart:    false,
			wantLogHas:   "GOLEM_GITHUB_TOKEN is empty",
		},
		{
			name:         "no token with repos enabled is an error, still off",
			token:        "",
			enabledRepos: 2,
			wantStart:    false,
			wantLogHas:   "ERROR",
		},
		{
			name:         "token with no repos starts anyway",
			token:        "ghp_x",
			enabledRepos: 0,
			wantStart:    true,
			wantLogHas:   "no repositories enabled",
		},
		{
			name:         "token with repos starts",
			token:        "ghp_x",
			enabledRepos: 3,
			wantStart:    true,
			wantLogHas:   "3 repo",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := githubSyncPlan("GOLEM_GITHUB_TOKEN", tc.token, tc.enabledRepos)
			if plan.start != tc.wantStart {
				t.Errorf("start = %v, want %v (log: %s)", plan.start, tc.wantStart, plan.log)
			}
			if plan.log == "" {
				t.Fatal("log is empty; every startup decision must say something")
			}
			if !strings.Contains(plan.log, tc.wantLogHas) {
				t.Errorf("log = %q, want it to contain %q", plan.log, tc.wantLogHas)
			}
		})
	}
}

func TestGitHubSyncPlanNeverMentionsTheTokenValue(t *testing.T) {
	const secret = "ghp_thisisasecretvalue"
	for _, repos := range []int64{0, 1} {
		plan := githubSyncPlan("GOLEM_GITHUB_TOKEN", secret, repos)
		if strings.Contains(plan.log, secret) {
			t.Fatalf("startup log leaks the token: %q", plan.log)
		}
	}
}
