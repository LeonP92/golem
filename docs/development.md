# Development

Project layout and code conventions for contributors. [Back to the README](../README.md).

```
cmd/
  golem/            ← CLI entry point
  orchestrator/     ← web server + admin subcommands
  shem/             ← distributed worker binary
internal/
  agentrunner/      ← Runner interface + backend adapters
  cli/              ← command handlers
  graph/            ← code graph: discovery, parser, writer, meta
  wiki/             ← TF-IDF index + document loader
  ticket/           ← ticket state machine
  blog/             ← append-only blackboard log
  observer/         ← role dispatch
  workspace/        ← git worktree management
  roles/            ← embedded default role prompts
  soul/             ← learned preference extraction
  gate/             ← build/test gate runner
  epic/             ← epic plan core: schema, validation, readiness
  tester/           ← tester verdict contract and scenario sandbox
  commentlint/      ← comment ratchet checker (run by `make check` and CI)
  orchestrator/     ← orchestrator packages (db, auth, api, epics, ghsync, ws, sse, ui)
  shem/             ← shem packages (config, client, worker)
deploy/
  orchestrator.yaml ← orchestrator config for Docker Compose
  shem.yaml         ← shem config for Docker Compose
  compose_test.go   ← keeps docker-compose.yml honest about what it delivers
docs/
  releases/         ← upgrade notes
```

## Comments

Go code carries no comments except a short `Decision:` comment that records a
major architecture decision (security, data integrity, concurrency, protocol, or
a consequential external quirk). Minor reasons get no comment. `go run ./cmd/commentlint` enforces it with a ratchet: the
committed `.commentlint-baseline` lists how many other comments each file may
still hold, and a file may never exceed its entry. After removing comments, run
`go run ./cmd/commentlint -update` to tighten it; the command refuses to raise
a count. The lint accepts any `Decision:` block, so reviewers must reject minor
ones. Never use `Decision:` to excuse a shortcut: fix it or file an issue.
`/delete-comment [path]` (see `.claude/skills/delete-comment`) repeats the audit.
