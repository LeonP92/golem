package main

import "fmt"

type syncPlan struct {
	start bool
	log   string
}

// Decision: the token alone gates starting the worker, not the repo count:
// the decision is made once at startup and ingestAll re-reads enabled repos
// every pass, so a repo enabled later is picked up. With no token no worker
// is built and Sync stays a nil interface (manualSync answers 503).
func githubSyncPlan(tokenEnv, token string, enabledRepos int64) syncPlan {
	if token == "" {
		if enabledRepos == 0 {
			return syncPlan{
				start: false,
				log: fmt.Sprintf("github sync: %s is empty and no repositories are enabled — "+
					"sync idle (set the token and restart to enable GitHub Issues)", tokenEnv),
			}
		}
		return syncPlan{
			start: false,
			log: fmt.Sprintf("ERROR github sync: %d repo(s) enabled but %s is empty — "+
				"sync DISABLED until a token is provided and the orchestrator is restarted",
				enabledRepos, tokenEnv),
		}
	}
	if enabledRepos == 0 {
		return syncPlan{
			start: true,
			log: "github sync: starting with no repositories enabled — enable one at " +
				"/settings/github and it takes effect on the next poll, or immediately via Sync now",
		}
	}
	return syncPlan{
		start: true,
		log:   fmt.Sprintf("github sync: %d repo(s) enabled", enabledRepos),
	}
}
