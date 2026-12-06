# CLI mode

Run Golem locally: one developer, one repo, the full ticket lifecycle from your terminal. [Back to the README](../README.md).

## Prerequisites

Git 2.40+ is required (`git check-attr --source`). Source builds need Go 1.27+
and a C compiler. Shems need a dedicated secret-free checkout and a backend CLI with
hook support: see [shem safety and project setup](shem-safety-and-setup.md).

## Install

```sh
go install github.com/leonp92/golem/cmd/golem@latest
```

## Quick Start

```sh
# 1. Initialise Golem in your repo
golem init --backend claude-code

# 2. Build the code graph (optional but recommended for larger repos)
golem graph build

# 3. Open a ticket
golem ticket new --id rate-limit "Add rate limiting to the auth middleware"

# 4. Work through the lifecycle
golem ticket advance --ticket rate-limit --to plan
golem ticket advance --ticket rate-limit --to implement
golem ticket review --ticket rate-limit
golem ticket close --ticket rate-limit
```

## How It Works

### Tickets

Every piece of work is a ticket. Golem creates a dedicated git worktree and branch (`ticket/<id>`) so work is isolated from main and from other in-flight tickets.

```
.golem/tickets/<id>/
  state.json   ← phase, branch, worktree path
  log.jsonl    ← append-only blackboard: every finding, blocker, resolution
```

### Roles

The default roles below ship with `golem init`. Each is a markdown prompt in `.golem/roles/` — owned by your repo and editable after `init`.

| Role | When it runs | What it checks |
|---|---|---|
| `developer` | During implement | Writes code following YAGNI/KISS identity |
| `convention-enforcer` | After the last plan-step commit | Naming, structure, project patterns |
| `spec-adherence` | After the last plan-step commit | Scope creep, plan alignment |
| `reviewer` | At `ticket review` | Full attestation; ends with `VERDICT: PASS` or `VERDICT: FAIL` |
| `tester` | After a ticket with the tester gate is pushed (any ticket; an epic run sets it on every child) | Judges the sandboxed acceptance results at the pushed head; posts a verdict |

### Observer

The observer dispatches watcher roles once at the end of implementation (after the last plan step is committed), not per commit. You call it manually, keeping control of when checks fire:

```sh
golem observer dispatch --ticket <id> --role convention-enforcer --commit $(git rev-parse HEAD)
golem observer dispatch --ticket <id> --role spec-adherence     --commit $(git rev-parse HEAD)
```

Each dispatch is fire-and-forget: the role reads the diff and ticket log, writes findings to the blackboard. Multiple dispatches run in parallel.

### Gate

`golem ticket review` runs the commands in your `gate.commands` config (plus an epic child's acceptance commands), logs the result for the exact head, then runs the reviewer on the log and the branch diff. A failing command or a reviewer `VERDICT: FAIL` sends the ticket to needs-attention (for an epic child, so does a missing verdict).

```yaml
gate:
  commands:
    - make build
    - make test
```

### Code Graph

```sh
golem graph build              # full index of the entire repo
golem graph update             # incremental — only changed modules since last build
golem graph status             # show what's stale
```

Module pages (exports, types, imports, subsystem) are extracted with tree-sitter for Go, Python, JS/TS, Rust, Java and Ruby, and written to `.golem/wiki/graph/`. The graph-builder agent writes one short narrative per subsystem.

`symbols.md` and `types.md` give each export's file and line range, e.g. ``- `pkg` (`pkg/a.go`) [L2-L5] — Run``, so agents read only that slice. Ranges reflect the last indexed commit; `graph update` (also run at `ticket close`) re-extracts changed modules.

### Wiki

`.golem/wiki/` is a markdown knowledge base committed to your repo. Agents search it before writing code to avoid reinventing what already exists. Search is TF-IDF with co-mention link expansion — zero API calls:

```sh
golem wiki search "rate limiting"
```

### Soul

When a human resolves a ticket differently from what a role recommended, Golem notices. At `ticket close`, the reviewer generalises the divergence into a durable heuristic and promotes it to `.golem/wiki/soul/`. Future agents find it via wiki search and apply it automatically.

## Using with Claude Code

`golem init --backend claude-code` generates subagent definitions in `.claude/agents/` and two slash commands:

- `/golem:new-ticket` — walks the full ticket lifecycle interactively from inside Claude Code.
- `/golem:tickets` — lists active tickets and their current phase.

## Configuration

`.golem/config.yaml` is created by `golem init` and committed to your repo. `init` writes `backend`, an empty `gate.commands`, `tool_policy`, `ask_and_wait_timeout`, `role_models: {}` and the `github` block; the other keys below are optional. An example with the optional keys filled in:

```yaml
backend: claude-code

gate:
  commands:
    - make build
    - make test

graph:
  ignore_patterns:
    - "migrations/**"
  max_file_size_kb: 200
  extra_extensions:
    - ".graphql"
    - ".proto"

role_models:          # keyed by role, or by stage; the role key wins
  reviewer: claude-opus-4-7
  graph: claude-haiku-4-5

roles:                # optional; reviewer and qa only
  reviewer:
    skills: [ponytail-review]

github:
  repo: your-org/your-repo
  label: golem
  write: true
```

## Commands

```
golem init --backend <name>                    initialise .golem in a repo

golem ticket new --id <id> "<description>"     create ticket, worktree, branch
golem ticket new --base <ref>                  pin the worktree to the exact commit <ref> names
golem ticket new --accept "<cmd>"              acceptance command the gate also runs (repeatable)
golem ticket advance --ticket <id> --to <phase>
golem ticket set-step --ticket <id> --expected-lines <n>
golem ticket check-bloat --ticket <id> --commit <sha>
golem ticket verify --ticket <id>              run the gate as self-verification (exit 2 on failure)
golem ticket validate
golem ticket review --ticket <id>
golem ticket pr-description
golem ticket close --ticket <id>
golem ticket resume --id <id>
golem tickets                                  list all active tickets

golem graph build   [--concurrency N]          full graph rebuild
golem graph update  [--concurrency N]          incremental update
golem graph status                             show stale modules
golem graph who-imports | check-boundary | deps   import-graph queries

golem wiki search "<query>"
golem wiki rebuild

golem issue list                               list open issues carrying the trigger label
golem issue sync --ticket <id>                 refresh a ticket's description from its linked issue
golem ticket new --from-issue <n>              create a ticket from a GitHub issue's title and body

golem observer dispatch --ticket <id> --role <role> --commit <sha>
golem log emit --ticket <id> --role <role> --type <type> <message>

golem epic-plan validate                       validate an epic plan JSON file

golem ask / golem answer                       prompt an agent; resolve an ask-wait gate
golem version                                  print the version

golem models list  --config <shem.yaml>        a backend's tiers, models and per-stage defaults
golem models probe --config <shem.yaml>        check each catalog model and print the verified block
```

Every agent-invoking subcommand takes `--model <id>` for one invocation, and
`--backend <name>` or `--backend-config <path>` to pick the adapter.
