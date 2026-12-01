package main

import (
	"context"
	"fmt"
	"github.com/leonp92/golem/internal/orchestrator/api"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/admin"
	"github.com/leonp92/golem/internal/orchestrator/config"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"github.com/leonp92/golem/internal/orchestrator/rbac"
	"github.com/leonp92/golem/internal/orchestrator/server"
	"github.com/leonp92/golem/internal/orchestrator/sse"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
)

func main() {
	args := os.Args[1:]

	// Decision: admin subcommands operate directly on the database and exit without
	// starting the HTTP server.
	if len(args) >= 2 && (args[0] == "users" || args[0] == "shems" ||
		args[0] == "repos" || args[0] == "backfill") {
		dsn := os.Getenv("ORCHESTRATOR_DB")
		if dsn == "" {
			dsn = "orchestrator.db"
		}
		gdb, err := db.Open(dsn)
		if err != nil {
			log.Fatalf("db: %v", err)
		}

		switch args[0] {
		case "users":
			switch args[1] {
			case "add":
				if len(args) < 3 {
					log.Fatal("usage: orchestrator users add <username> [--role admin|developer]")
				}
				role := string(rbac.RoleDeveloper)
				for i := 3; i < len(args)-1; i++ {
					if args[i] == "--role" {
						role = args[i+1]
						break
					}
				}
				if err := admin.UsersAdd(gdb, args[2], role); err != nil {
					log.Fatalf("users add: %v", err)
				}
				fmt.Printf("User %q added with role %q.\n", args[2], role)
			case "list":
				users, err := admin.UsersList(gdb)
				if err != nil {
					log.Fatalf("users list: %v", err)
				}
				for _, u := range users {
					fmt.Printf("%s\t%s\n", u.Username, u.Role)
				}
			case "set-role":
				if len(args) < 4 {
					log.Fatal("usage: orchestrator users set-role <username> <role>")
				}
				if err := admin.UsersSetRole(gdb, args[2], args[3]); err != nil {
					log.Fatalf("users set-role: %v", err)
				}
				fmt.Printf("User %q role set to %q.\n", args[2], args[3])
			case "remove":
				if len(args) < 3 {
					log.Fatal("usage: orchestrator users remove <username>")
				}
				if err := admin.UsersRemove(gdb, args[2]); err != nil {
					log.Fatalf("users remove: %v", err)
				}
				fmt.Printf("User %q removed.\n", args[2])
			default:
				log.Fatalf("unknown users subcommand %q; expected add|list|set-role|remove", args[1])
			}
		case "shems":
			switch args[1] {
			case "add":
				name := ""
				for i := 2; i < len(args)-1; i++ {
					if args[i] == "--name" {
						name = args[i+1]
						break
					}
				}
				if name == "" {
					log.Fatal("usage: orchestrator shems add --name <name>")
				}
				if err := admin.ShemsAdd(gdb, name); err != nil {
					log.Fatalf("shems add: %v", err)
				}
			case "remove":
				if len(args) < 3 {
					log.Fatal("usage: orchestrator shems remove <name>")
				}
				if err := admin.ShemsRemove(gdb, args[2]); err != nil {
					log.Fatalf("shems remove: %v", err)
				}
				fmt.Printf("Shem %q removed.\n", args[2])
			default:
				log.Fatalf("unknown shems subcommand %q; expected add|remove", args[1])
			}
		case "repos":
			switch args[1] {
			case "list":
				repos, err := admin.ReposList(gdb)
				if err != nil {
					log.Fatalf("repos list: %v", err)
				}
				if len(repos) == 0 {
					fmt.Println("No repo rows. A remote a shem declares appears on " +
						"/settings/github without a row until you save its settings.")
					break
				}
				// Decision: report whether it ever polled, the ticket count
				// and the last error; the log alone cannot tell a pass that
				// matched nothing from one that never ran.
				for _, rp := range repos {
					state := "disabled"
					if rp.Enabled {
						state = "enabled"
					}
					polled := "never"
					if rp.LastPolledAt != nil {
						polled = rp.LastPolledAt.Format(time.RFC3339)
					}
					var tickets int64
					if err := gdb.Model(&db.Ticket{}).
						Where("repo_remote = ?", rp.RepoRemote).Count(&tickets).Error; err != nil {
						log.Fatalf("repos list: count tickets for %s: %v", rp.RepoRemote, err)
					}
					fmt.Printf("%s\t%s\tlabel=%s\tpolled=%s\ttickets=%d\n",
						rp.RepoRemote, state, rp.Label, polled, tickets)
					if rp.LastError != "" {
						fmt.Printf("  last error: %s\n", rp.LastError)
					}
				}
			case "remove":
				if len(args) < 3 {
					log.Fatal("usage: orchestrator repos remove <remote> [--force]")
				}
				force := false
				for _, a := range args[3:] {
					if a == "--force" {
						force = true
					}
				}
				if err := admin.ReposRemove(gdb, args[2], force); err != nil {
					log.Fatalf("repos remove: %v", err)
				}
				fmt.Printf("Repo %q removed.\n", args[2])
			default:
				log.Fatalf("unknown repos subcommand %q; expected list|remove", args[1])
			}
		case "backfill":
			// Decision: one-shot repair for databases where issue_number
			// shipped without body_hash; see admin.BackfillBodyHash.
			if args[1] != "body-hash" {
				log.Fatalf("unknown backfill subcommand %q; expected body-hash", args[1])
			}
			dryRun := false
			for _, a := range args[2:] {
				switch a {
				case "--dry-run":
					dryRun = true
				default:
					log.Fatalf("usage: orchestrator backfill body-hash [--dry-run]")
				}
			}
			res, err := admin.BackfillBodyHash(gdb, dryRun)
			if err != nil {
				log.Fatalf("backfill body-hash: %v", err)
			}
			fmt.Println(res)
		}
		return
	}

	cfgPath := "orchestrator.yaml"
	if len(args) > 0 {
		cfgPath = args[0]
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	gdb, err := db.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("db: %v", err)
	}

	if password := os.Getenv("GOLEM_ADMIN_PASSWORD"); password != "" {
		username := os.Getenv("GOLEM_ADMIN_USERNAME")
		if username == "" {
			username = "admin"
		}
		if err := admin.UsersAddOrUpdate(gdb, username, password, string(rbac.RoleAdmin)); err != nil {
			// Decision: fatal only when it leaves the dashboard with no way
			// in; with an existing admin a bad value is a warning, so an
			// upgrade does not crash-loop.
			var admins int64
			if cerr := gdb.Model(&db.User{}).Where("role = ?", string(rbac.RoleAdmin)).
				Count(&admins).Error; cerr != nil {
				log.Fatalf("auto-provision admin user %q: %v (and counting existing admins failed: %v)",
					username, err, cerr)
			}
			if admins == 0 {
				log.Fatalf("auto-provision admin user %q: %v\n"+
					"       No admin account exists, so nobody could sign in. "+
					"Fix GOLEM_ADMIN_PASSWORD and restart.", username, err)
			}
			log.Printf("warn: auto-provision admin user %q: %v (keeping the %d existing admin(s))",
				username, err, admins)
		} else {
			log.Printf("auto-provisioned admin user %q", username)
		}
	}
	if key := os.Getenv("GOLEM_SHEM_API_KEY"); key != "" {
		name := os.Getenv("GOLEM_SHEM_NAME")
		if name == "" {
			name = "default"
		}
		if err := admin.ShemsAddOrUpdate(gdb, name, key); err != nil {
			log.Printf("warn: auto-provision shem %q: %v", name, err)
		} else {
			log.Printf("auto-provisioned shem %q", name)
		}
	}
	hub := ws.NewHub()
	broker := sse.NewBroker()
	ws.StartHeartbeatMonitor(context.Background(), gdb, hub, 60*time.Second, 90*time.Second)

	// Decision: sync starts whenever a token is present, regardless of
	// enabled repos (see githubSyncPlan); required secrets are validated
	// loudly at startup.
	var ghWorker *ghsync.Worker
	// Decision: validated eagerly and fatally: a trigger label inside the
	// golem:* namespace is stripped on the first phase change, un-enrolling
	// the issue.
	if err := ghsync.ValidateTriggerLabel(cfg.GitHub.TriggerLabel()); err != nil {
		log.Fatalf("github sync: %v", err)
	}

	token := os.Getenv(cfg.GitHub.TokenEnv)
	var enabledRepos int64
	if err := gdb.Model(&db.GitHubRepo{}).Where("enabled = ?", true).Count(&enabledRepos).Error; err != nil {
		// Decision: the count only chooses the log message, so a failure is
		// reported and treated as zero.
		log.Printf("ERROR github sync: count enabled repos: %v — continuing as if none were enabled", err)
		enabledRepos = 0
	}
	plan := githubSyncPlan(cfg.GitHub.TokenEnv, token, enabledRepos)
	log.Print(plan.log)
	if plan.start {
		if cfg.BaseURL == "" {
			// Decision: not fatal, but an empty base_url would make milestone
			// comments carry a hostless /tickets/<id> link.
			log.Printf("WARNING github sync: base_url is empty — milestone " +
				"comments will link to a relative /tickets/<id> path; set " +
				"base_url in the config to the orchestrator's externally " +
				"reachable URL")
		}
		client, err := github.New(token, cfg.GitHub.APIBase)
		if err != nil {
			log.Printf("ERROR github sync: client init failed, sync DISABLED: %v", err)
		} else {
			syncer := ghsync.NewSyncer(gdb, client)
			// Decision: same message as the human "request changes" button:
			// it is the same situation, feedback on pushed work.
			syncer.NotifyShem = func(shemID uint, msgType, ticketID, repoRemote string) {
				if err := hub.Push(shemID, ws.WSMessage{
					Type: msgType, TicketID: &ticketID, Repo: repoRemote,
				}); err != nil {
					log.Printf("pr monitor: notify shem %d (%s) for ticket %s: %v",
						shemID, msgType, ticketID, err)
				}
			}
			ghWorker = ghsync.NewWorker(
				syncer,
				cfg.GitHub.PollIntervalDuration(),
				cfg.GitHub.DrainIntervalDuration(),
			)
			ghWorker.PRMonitorInterval = cfg.GitHub.PRMonitorIntervalDuration()
			ghWorker.Start(context.Background())
			defer ghWorker.Stop()
			log.Printf("github sync: started (ingest %v, drain %v, pr monitor %v, max pr fix attempts %d)",
				cfg.GitHub.PollIntervalDuration(), cfg.GitHub.DrainIntervalDuration(),
				cfg.GitHub.PRMonitorIntervalDuration(), cfg.GitHub.MaxPRFixAttempts())
		}
	}

	secureCookie := cfg.TLS.Cert != "" && cfg.TLS.Key != ""
	srv := server.New(gdb, hub, broker, secureCookie, cfg.BaseURL)
	srv.ManualSyncCooldown = cfg.GitHub.ManualSyncCooldownDuration()
	srv.CSPMode = cfg.CSP.Mode
	srv.GitHubTokenEnv = cfg.GitHub.TokenEnv
	maxWait, backoff, total := cfg.Supervisor.Durations()
	srv.Wait = api.WaitPolicy{UsageLimitMax: maxWait, LimitBackoff: backoff, LimitBackoffMax: total,
		Failover: cfg.Supervisor.Failover, FailoverAfter: cfg.Supervisor.FailoverAfterDuration()}
	srv.GitHubDefaultLabel = cfg.GitHub.TriggerLabel()
	// Decision: assign Sync only when the worker started; a nil
	// *ghsync.Worker stored in the interface is non-nil and would panic
	// instead of returning 503.
	if ghWorker != nil {
		srv.Sync = ghWorker
	}
	addr := fmt.Sprintf(":%d", cfg.ListenPort())
	if secureCookie {
		log.Printf("listening on %s (TLS)", addr)
		log.Fatal(http.ListenAndServeTLS(addr, cfg.TLS.Cert, cfg.TLS.Key, srv.Routes()))
	} else {
		log.Printf("listening on %s", addr)
		log.Fatal(http.ListenAndServe(addr, srv.Routes()))
	}
}
