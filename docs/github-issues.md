# GitHub Issues

Turn GitHub issues into Golem tickets, from the CLI or from the orchestrator. [Back to the README](../README.md).

## From the CLI

`golem issue list` and `golem issue sync` pull issues from a GitHub repo onto local tickets — both are read-only against GitHub, they never create, comment on, or close anything:

```sh
export GOLEM_GITHUB_TOKEN=ghp_...          # required for all `golem issue` commands

golem issue list                           # open issues carrying the trigger label
golem issue sync --ticket <id>             # refresh a ticket's description (title + body) from its linked issue

golem ticket new --from-issue 42 --id t1   # create a ticket from issue #42; the description is the issue's title, a blank line, then its body
```

Configure the repo and trigger label in `.golem/config.yaml`:

```yaml
github:
  repo: your-org/your-repo   # "org/repo"; required, not inferred from the git remote
  label: golem                # trigger label for `golem issue list`; defaults to "golem"
  write: true                 # see "Two-writer guard" below
```

**Two-writer guard:** `github.write` controls whether this repo is allowed to have the CLI act as a GitHub writer. `golem init` sets it to `true` for standalone use. When a shem (see [Orchestrator and shems](orchestrator.md)) initialises or preflights a repo it manages, it forces `github.write` back to `false` on every run — an orchestrator-managed repo must have exactly one writer, or the CLI and the orchestrator would post duplicate comments and fight over labels. `golem issue list`, `golem issue sync`, and `golem ticket new --from-issue` do not themselves call any GitHub write endpoint, so `github.write` currently has no enforcement effect on the CLI — it only records which side owns write access. A future write-capable CLI command must check `cfg.GitHub.Write` itself before writing; nothing does that automatically today.

## From the orchestrator

Issues carrying a trigger label become tickets. The orchestrator polls, ingests, and — as the ticket moves — labels the issue, comments on it, closes it, and opens the pull request.

A ticket's description is the issue's **title and body**: the title, a blank line, then the body, or the title alone when the body is empty. That is byte-for-byte what `golem ticket new --from-issue` stores in CLI mode, so an issue produces the same ticket either way, and an issue whose title says everything still gives the agent something to work on.

**There is no add-repo form and no token field on `/settings/github`.** Repositories are discovered from the shems that register with them, and the token is read from the environment only, never stored in the database. The full path from a fresh install to a working sync is:

1. **Give the orchestrator a token.** Create a fine-grained PAT with, on the target repository: Issues read/write, Pull requests read/write, Contents read, Metadata read. Put it in `.env` as `GOLEM_GITHUB_TOKEN` or in the orchestrator's environment directly. The variable's name is configurable as `github.token_env` in `orchestrator.yaml`. Docker compose gives this one to the orchestrator only — the shem's push credential is a separate, opt-in variable, for the reason given under [Shem Configuration](orchestrator.md#shem-configuration).

   The token is read once, at startup. If it was empty when the orchestrator started, sync stays off until you set it and **restart** — the log says so, and **Sync now** answers "GitHub sync is not running on this orchestrator". Enabling a repository does not need a restart; only supplying the token for the first time does.

2. **Set `base_url` in `orchestrator.yaml`** to the orchestrator's externally reachable address, e.g. `https://golem.example.com`. Golem's milestone comments link back to `<base_url>/tickets/<id>`; leaving it empty produces a bare `/tickets/<id>` with no host — a broken link in a real GitHub comment. Startup logs a WARNING when sync runs without it.

3. **Point a shem at the repository.** Add it to the shem's `repos:` list with its GitHub remote:

   ```yaml
   repos:
     - path: /repos/your-repo
       remote: https://github.com/your-org/your-repo
   ```

   The repository appears on `/settings/github` once that shem has registered.

4. **Enable it on `/settings/github`.** Tick **Enabled** and set the trigger label (default `golem`; it must not start with `golem:`, which is Golem's own namespace — see below). Polling starts on the next interval, or immediately via **Sync now**.

5. **Approve each ingested ticket.** See the next section — this step is required and is easy to miss.

Poll interval, drain interval, manual-sync cooldown, and a GitHub Enterprise `api_base` are all under `github:` in `orchestrator.yaml`.

### Changing the trigger label

The label defaults to `golem`. To use a different one everywhere without
setting it per repository, set `GOLEM_GITHUB_LABEL` in `.env` (or
`github.default_label` in `orchestrator.yaml`; the environment wins, since that
file is bind-mounted read-only in Docker):

```bash
GOLEM_GITHUB_LABEL=needs-golem
```

This is a **default, not an override**. It seeds the label when a repository is
first registered, and is what `/settings/github` offers for a repository no
shem has registered yet. A repository whose label you already saved keeps that
value — it is a deliberate per-repo choice, and the environment silently
rewriting it would discard it. Change those on the settings page, where each
repository can differ.

The label must not start with `golem:`. That namespace belongs to the phase
labels Golem writes back, and `applyPhaseLabel` removes every `golem:*` label
it does not currently want — so a trigger inside it would be stripped from the
issue on its first phase change, un-enrolling the issue from the label that
enrolled it. The settings form refuses one, and the orchestrator now refuses to
start with one configured.

### Removing a repository

`/settings/github` shows the union of two things: repositories you have saved
settings for, and every remote your registered shems declare. A remote a shem
declares has no database row until you save its settings, and it disappears
from the page once that shem stops declaring it — remove it from the shem's
`repos:` and restart the shem.

A repository you *saved* settings for has a row, and the row outlives the shem
config. Remove it with:

```bash
golem-orchestrator repos list
golem-orchestrator repos remove https://github.com/owner/name
```

In Docker, the image's entrypoint is the binary, so pass only the subcommand —
the same shape as `backfill` under [Upgrading](orchestrator.md#upgrading):

```bash
docker compose run --rm orchestrator repos list
docker compose run --rm orchestrator repos remove https://github.com/owner/name
```

Removal is refused while tickets ingested from that repository still exist —
they keep their issue number and repository remote, and deleting the settings
underneath them leaves work that can never sync. Pass `--force` to remove it
anyway; queued GitHub writes for those tickets are cleared in the same
transaction, since otherwise they would retry forever against settings that no
longer exist.

Unticking **Enabled** is the lighter option: a disabled repository is never
polled and never written to.

## The intake approval gate

**An ingested ticket is not claimable until a human approves it.** It arrives in phase `pending-approval`, and no shem can take it until someone opens it in the dashboard, reads the description, and presses **Approve & Start**.

This is deliberate and is the feature's load-bearing control. An issue is written by anyone who can open one on that repository, and its text is interpolated into the prompts that drive brainstorm, plan, implement, and revise — one of which has shell and repository write access.

The approval binds to the exact text you were shown, **title included**. If the issue is edited between the page rendering and your click, the approval is refused with a 409 and you are asked to reload and read the new text. If the issue is edited *after* approval and the ticket has not been claimed yet, it returns to `pending-approval` for a fresh read; if it has already been claimed, the running agent keeps working from the text that was approved and the change is recorded in the ticket's log. Editing only the title counts as an edit — the title is part of what the agent is given, so it is part of what you approved.

The CLI has no such gate, on purpose: `golem ticket new --from-issue 42` is typed by the human who would otherwise be approving, so the act of running it *is* the approval.

## The `golem:<phase>` label convention

Golem owns the `golem:` prefix on issues it manages and nothing else. On each phase transition it applies `golem:<phase>` — `golem:pending-approval`, `golem:brainstorm`, `golem:plan`, `golem:implement`, `golem:ready-for-review` — and removes any *other* `golem:*` label, so an issue carries exactly one at a time. Every other label, including the trigger label `golem` (no colon) and all of your own, is left untouched.

That is also why the trigger label may not itself start with `golem:`: the first phase transition would strip it and un-enroll the issue from its own filter. The settings form rejects such a label.

Golem also comments at three milestones — spec written, plan approved, implementation complete — closes the issue when the ticket is closed, and opens a draft pull request once the ticket reaches `ready-for-review` and its branch has been pushed. Pushing requires `no_push: false` in the shem config plus a push credential; see `deploy/shem.yaml`.

When a GitHub write fails often enough, it parks and stops retrying. Parked writes are listed at the bottom of `/settings/github` with a **Retry** button — check there if the issue stops reflecting the ticket.

The orchestrator is the sole GitHub writer for any repo it manages: it posts comments, updates labels, and reflects ticket-state changes back onto the linked issue. This is why the shem forces `github.write: false` in that repo's `.golem/config.yaml` (see "Two-writer guard" under [From the CLI](#from-the-cli)) — the CLI must stay read-only there so the two systems never race each other on the same issue.
