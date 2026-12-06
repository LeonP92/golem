# Orchestrator and shems

Distributed mode: a central web UI manages tickets and autonomous worker nodes (shems) execute them in parallel. [Back to the README](../README.md).

The orchestrator adds a team-scale coordination layer on top of the CLI. Instead of running tickets manually, you create them in a web UI and autonomous **shem** worker nodes execute them in parallel.

```
Browser ──► Orchestrator (dashboard, approval gates)
                │
      ┌─────────┴──────────┬──────────┐
   Shem-A               Shem-B     Shem-C
  (worker)             (worker)   (worker)
   repo A               repo A     repo B
```

**Benefits over CLI mode:**

- **Parallel execution** — multiple tickets run simultaneously across one or more shems. Work doesn't queue behind a single terminal session.
- **Per-ticket approval mode** — tick "Require my approval after the spec and the plan" when creating a ticket (or switch it on an unclaimed ticket) and the shem pauses after brainstorm and after plan until you approve or request changes in the UI. Leave it off and the shem advances on its own automatic spec/plan validation. Default: automatic.
- **Real-time visibility** — the blackboard log streams to the dashboard as the shem works. Blockers and findings surface immediately.
- **Atomic ticket claiming** — multiple shems on the same repo claim tickets without races. No duplicated work.
- **Horizontal scaling** — add more shem nodes to increase parallelism. Each shem is stateless; the orchestrator holds all state in SQLite.

## Quick Start (Docker Compose)

```sh
# Clone the repo, then:
./run.sh
```

On first run the script creates `.env` from the example and exits — fill in `GOLEM_ADMIN_PASSWORD` (8+ characters) and one Claude Code auth option (or another backend's — see [Backends](backends.md)), then run it again. `GOLEM_BACKEND` is required and ships as `claude-code`; change it to run another backend. `CLAUDE_CODE_OAUTH_TOKEN` (from `claude setup-token`) or `ANTHROPIC_API_KEY` are the ones to reach for. `CLAUDE_HOME`, which mounts your own `~/.claude`, does not carry your login on macOS — Claude Code keeps OAuth credentials in the system keychain rather than in that directory — and it also brings your hooks and MCP commands in with host absolute paths that do not resolve inside the container. See the comments in `.env.example`. It auto-generates a shem API key and starts the stack. Open `http://localhost:8080` when it's done.

`GOLEM_GITHUB_TOKEN` in the same file is optional and turns on the GitHub Issues integration — see [GitHub Issues](github-issues.md) for what else it needs.

Create a ticket from the UI. The shem will pick it up within seconds and run brainstorm. With manual approval on, it pauses for your approval before plan and again before implementation; otherwise it advances after automatic validation.

## Prebuilt Images

Each release publishes two images to GHCR, tagged with the release version (plus `latest` on the newest stable release):

- `ghcr.io/leonp92/golem-orchestrator`
- `ghcr.io/leonp92/golem-shem` — every supported agent CLI installed; `GOLEM_BACKEND` picks one when the container starts. Headless Chromium via Playwright (pinned) is baked in, so a ticket can test UI in a browser without any setup: `npx playwright test` when the repo pins `@playwright/test`, the global `playwright` CLI or `require("playwright")` otherwise.

The images are configured entirely through the environment. A shem container without a valid `GOLEM_BACKEND` and a credential for that backend exits with an error at startup instead of failing its first ticket. `docker compose pull` fetches the prebuilt images; `docker compose up` still builds from source when they are absent.

The packages publish private. Anonymous pulls work once the maintainer makes a package public (a one-time, irreversible package setting); until then pull with a PAT that has `read:packages`.

## How It Works

1. You create a ticket in the UI with a description and target repo.
2. A shem claims it atomically via the REST API.
3. The shem runs `golem ticket new` to scaffold the worktree, then invokes the configured agent CLI (Claude Code by default) for the brainstorm phase.
4. The shem posts the spec to the orchestrator and validates it. In manual mode it then waits for human approval.
5. The shem runs the plan phase — same gate (human approval in manual mode, validation otherwise).
6. Once cleared, the shem implements and reviews. When done, the ticket enters `ready-for-review`.
7. You close the ticket from the UI.

At every step the shem tails the ticket's `log.jsonl` and forwards entries to the orchestrator over HTTP, which fans them out to the browser via SSE.

## Upgrading

Upgrading an existing deployment to the GitHub Issues release has one required
step for some databases and three behaviour changes worth knowing about. See
[2026-09 GitHub Issues integration release note](releases/2026-09-github-issues-integration.md).

**Run this before you start the new binary**, not after. If your database was
last written by a build from partway through this work, some of its
GitHub-linked tickets carry a blank approval hash, and the release note
explains which of those shapes were claimable without one:

```sh
golem-orchestrator backfill body-hash --dry-run   # rehearse; writes nothing
golem-orchestrator backfill body-hash
```

## Shem Configuration

```yaml
# shem.yaml
orchestrator: http://localhost:8080
name: my-shem
# api_key: set via GOLEM_SHEM_API_KEY env var

no_push: true   # for local testing; see below

repos:
  - path: /path/to/local/repo
    remote: https://github.com/your-org/your-repo

backend:
  adapter: claude-code        # registered adapter name
  command: claude             # binary; the adapter's default when empty
  extra_args: ["--add-dir", "/opt/toolchains"]   # appended after the adapter's own args
  env:                        # extra env for the agent process (not GOLEM_*)
    ANTHROPIC_BASE_URL: "..."
  supports_selection: true    # whether the backend accepts a per-call model
  tiers: [small, medium, large]   # operator labels, cheapest first
  models:                     # selectable models, in display order
    - {id: haiku, label: "Haiku", tier: small}
  stage_defaults:             # the tier each stage falls back to
    brainstorm: large
```

To see the catalog a shem will report, and to check each model against the
vendor CLI:

```bash
docker compose exec shem golem models list  --config /etc/golem/shem.yaml
docker compose exec shem golem models probe --config /etc/golem/shem.yaml   # paste the printed block into shem.yaml
```

An absent `backend:` block means `claude-code` with its default catalog. A
block without `models:` keeps the adapter's default models and overrides only
the catalog keys it sets, so `supports_selection: false` alone turns selection
off. Unknown keys are an error. `--backend <name>` runs an agent-invoking
subcommand against a registered adapter with no backend document.

Registered adapters are `claude-code`, `codex` and `opencode`; see
[Backends](backends.md) for what each needs.

### Selecting a model

The new-ticket form offers one model select per stage plus a ticket-wide
default, drawn from the catalogs registered shems have reported. The same panel
is on the ticket page while the ticket is unclaimed and not closed, with Save
models and Clear model selections. Re-queue carries a `model_default` select
and Request changes a `model_revise` one, both usable while a shem is working
the ticket.

A selection naming a concrete model id binds the ticket to that backend, so
only a shem running it can claim the ticket. With shems on several backends
the selects also offer sizes ("Any shem, by size"): a size binds nothing, and
each backend resolves it against its own catalog, so `large` means "whatever
this machine calls large". With one backend a size only duplicates a model, so
the selects list models alone.

A ticket bound to a backend no shem runs shows a `waiting for a <backend> shem`
badge on the dashboard and a banner on its own page, and waits. Clearing its
model selections releases it.

`no_push: true` routes `git push` to the local repository instead of a remote, which is ideal for trying Golem out — but it also means **no branch reaches GitHub and no pull request is ever opened**. The shipped `deploy/shem.yaml` keeps it on, because the compose stack's default repositories are a throwaway local one and whatever `GOLEM_REPO_PATH` points at. To get the pull request, set `no_push: false` and give the shem a push credential: `GOLEM_SHEM_GITHUB_TOKEN` in `.env` (the container's entrypoint installs it as an HTTPS credential helper for github.com) or an SSH key. Without one the push fails and the pull request is silently never opened — the ticket still reaches `ready-for-review`.

The shem also needs that credential to **clone** a private repository, which it does the first time it works a ticket for one — so a private repo needs `GOLEM_SHEM_GITHUB_TOKEN` set even while `no_push` stays `true`. `Contents: Read` is enough to clone; pushing needs `Contents: Read and write`. A fine-grained token that is not scoped to the repository fails the clone with `remote: Write access to repository not granted` and a 403, which is GitHub's wording for a missing permission rather than a literal statement about writing. Organisation repositories may also require the org to approve the token. If you would rather the shem container held no credential at all, clone the repository onto the host and mount it at the path `deploy/shem.yaml` names — Golem only clones when nothing is there.

That is a different variable from the orchestrator's `GOLEM_GITHUB_TOKEN`, and it is empty unless you set it. The shem container is where the agent runs, and it runs on issue text anyone can open an issue to write; the approval gate makes a successful prompt injection unlikely, not impossible. So the shem is handed a repository credential only when someone has decided it needs one. Use a second, push-only token rather than the orchestrator's if you can. The agent never sees either token. Golem runs `claude` — and any gate command from your `.golem/config.yaml`, which an agent can edit — with an allow-listed environment that excludes everything in the `GOLEM_` namespace. Golem's own commands, including `git push`, keep the full environment, so the credential helper answers the push and yields an empty password to anything the agent runs or arranges to have run.

## One orchestrator process per database

**Run exactly one orchestrator process against any one database.** Shems scale
out; the orchestrator does not.

`db.Open` accepts a PostgreSQL DSN, and the usual reason to reach for
PostgreSQL is to run more than one process — so this is worth stating plainly
rather than leaving it to be discovered. The GitHub write outbox is drained by
a select that takes no lock and writes no claim: no `FOR UPDATE SKIP LOCKED`,
no claim column, no lease. Two orchestrators against one database both select
the same due rows and both deliver them.

What that looks like in practice: duplicate milestone comments on issues,
duplicate label writes, and — because each process marks the row done
afterwards without complaint — no error anywhere to tell you it happened. It
burns GitHub rate limit on a feature whose whole design is built around
conserving it. The issue polling has the same shape.

This is a constraint, not a bug being worked around: fixing it means either
`FOR UPDATE SKIP LOCKED` on the outbox select or a claimed-by column checked
with `RowsAffected == 1` before delivery, and neither is in place. Note that
the test suite structurally cannot catch a violation — `:memory:` SQLite pins
the pool to a single connection, so every test serialises at the driver.

For availability, run one process and restart it; the outbox is durable, so
work queued while it is down is delivered when it comes back.

## Running Multiple Shems

Each shem is a stateless binary. To scale:

```sh
# On additional machines or containers, point at the same orchestrator
GOLEM_SHEM_API_KEY=<key> golem-shem --config shem.yaml
```

Register each shem with a unique name:

```sh
golem-orchestrator shems add --name shem-2
```

## Running Without Docker

```sh
# Orchestrator
go build -o golem-orchestrator ./cmd/orchestrator
./golem-orchestrator orchestrator.yaml

# Shem (same or different machine)
go build -o golem-shem ./cmd/shem
./golem-shem shem.yaml
```
