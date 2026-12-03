<div align="center">
  <img src="docs/hero.svg" alt="Golem" width="100%"/>
</div>

<div align="center">

[![Go](https://img.shields.io/badge/Go-1.27+-00ADD8?style=flat&logo=go)](https://go.dev)
[![Backend](https://img.shields.io/badge/backend-agnostic-06b6d4?style=flat)](docs/backends.md)

</div>

---

**A workflow layer for AI coding agents: tickets, roles that check each other, a wiki and a code graph.**

Golem gives your LLM the process a good engineering team uses: a ticket lifecycle, distinct roles that check each other's work, a searchable wiki that grows with the project, and a code graph so agents find the right file without reading every file.

Agents left to themselves are fast but sloppy. They skip specs, invent abstractions, miss conventions and forget everything between sessions. Golem does not try to make the model smarter. It gives it structure. Every change is a ticket that goes through brainstorm, plan, implement, review and close. Per ticket you choose manual approval (a human approves the spec and the plan) or automatic (the shem's own validation is the gate).

Two modes, one tool: a **CLI** for one developer and one repo, and an **orchestrator with shems** (worker nodes) for a team.

## See it work

![Golem command center](docs/images/dashboard.png)

The command center: what needs your eyes, who is working on what, and where each ticket is in its pipeline.

![Golem working a ticket](docs/images/golem-in-action.gif)

A few minutes of work: tickets move through developer, convention, spec, gate and review, and a blocker lands in "Needs your eyes". Demo data.

## Install

```sh
go install github.com/leonp92/golem/cmd/golem@latest
```

Git 2.40+ is required. Source builds need Go 1.27+ and a C compiler.

## Quick start: CLI

```sh
golem init --backend claude-code
golem graph build                          # optional, helps on larger repos
golem ticket new --id rate-limit "Add rate limiting to the auth middleware"
golem ticket advance --ticket rate-limit --to plan
golem ticket advance --ticket rate-limit --to implement
golem ticket review --ticket rate-limit
golem ticket close --ticket rate-limit
```

See [CLI mode](docs/cli.md) for commands, configuration and Claude Code slash commands.

## Quick start: orchestrator and shems

The orchestrator is a web UI that holds all state. Shems are worker nodes that claim tickets and run them in parallel.

```sh
git clone https://github.com/leonp92/golem && cd golem
./run.sh
```

On first run the script creates `.env` and exits. Fill in `GOLEM_ADMIN_PASSWORD` (8+ characters) and one backend credential (for Claude Code: `CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY`), then run it again. It generates a shem API key and starts the stack. Open `http://localhost:8080`, create a ticket, and a shem picks it up within seconds.

Prebuilt images are on GHCR: `ghcr.io/leonp92/golem-orchestrator` and `ghcr.io/leonp92/golem-shem`. Run exactly one orchestrator process per database. Details are in [Orchestrator and shems](docs/orchestrator.md).

## How it works

- **Tickets.** Every piece of work is a ticket with its own git worktree and branch (`ticket/<id>`). Its state and an append-only log live in `.golem/tickets/<id>/`.
- **Roles.** A `developer` writes code. A `convention-enforcer` and a `spec-adherence` checker run after the last plan step. A `reviewer` attests the whole change and ends with `VERDICT: PASS` or `VERDICT: FAIL`. A `tester` judges sandboxed acceptance results. Roles are markdown prompts in `.golem/roles/`, owned by your repo.
- **Gate.** `golem ticket review` runs the commands in `gate.commands`, then the reviewer. A failing command or a `FAIL` verdict sends the ticket to needs-attention.
- **Observer.** Watcher roles are dispatched once, at the end of implementation, and write findings to the ticket log.
- **Code graph and wiki.** `golem graph build` indexes modules; `golem wiki search` finds earlier decisions. Measured effect: [code graph tokens](docs/benchmarks/code-graph-tokens.md).

Full model: [Tickets and Epics](docs/tickets-and-epics.md).

## Documentation

| Topic | Where |
|---|---|
| CLI mode: install, commands, configuration, code graph, wiki, Claude Code | [docs/cli.md](docs/cli.md) |
| Orchestrator and shems: Docker Compose, images, shem config, model selection, upgrading | [docs/orchestrator.md](docs/orchestrator.md) |
| Tickets and epics: lifecycle, gates, QA, HTTP API, worked example | [docs/tickets-and-epics.md](docs/tickets-and-epics.md) |
| Epic runs from the UI | [docs/epics.md](docs/epics.md) |
| GitHub Issues: trigger label, intake approval gate, `golem:<phase>` labels | [docs/github-issues.md](docs/github-issues.md) |
| Backends: `claude-code`, `codex`, `opencode` | [docs/backends.md](docs/backends.md) |
| Shem safety, project setup and prerequisites | [docs/shem-safety-and-setup.md](docs/shem-safety-and-setup.md) |
| Project layout and code comment rules | [docs/development.md](docs/development.md) |
| Release notes | [docs/releases/](docs/releases/) |

## Status

Golem built Golem. The reviewer approved.

## License

MIT, see [LICENSE](LICENSE).
