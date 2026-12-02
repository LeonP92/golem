package worker

import (
	"testing"

	"github.com/leonp92/golem/internal/shem/config"
)

func TestRepoCloneRemoteUsesTheConfiguredURL(t *testing.T) {
	cfg := &config.Config{Repos: []config.RepoConfig{
		{Path: "/repos/a", Remote: "https://git.example.com/Org/Repo.git",
			NormalizedRemote: "https://git.example.com/org/repo"},
	}}

	if got := repoCloneRemote(cfg, "https://git.example.com/org/repo"); got != "https://git.example.com/Org/Repo.git" {
		t.Errorf("clone remote = %q, want the configured URL; cloning the normalized "+
			"form drops .git and the case, which not every host serves", got)
	}

	if got := repoCloneRemote(cfg, "https://git.example.com/org/other"); got != "https://git.example.com/org/other" {
		t.Errorf("unconfigured remote = %q, want it returned unchanged", got)
	}
}
