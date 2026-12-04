# Backends

Golem runs agents through pluggable backends. [Back to the README](../README.md).

Golem's core never calls a backend directly — all execution goes through the `agentrunner.Adapter` interface.

| Adapter | CLI | Permissions golem writes | Auth (see `.env.example`) |
|---|---|---|---|
| `claude-code` (default) | `claude --print` | `.claude/settings.json` allow/deny | `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY`, or `CLAUDE_HOME` |
| `codex` | `codex exec` | `.codex/rules/golem.rules` prefix rules; repo trusted in `~/.codex/config.toml` | `CODEX_API_KEY`, `CODEX_ACCESS_TOKEN`, or `CODEX_HOME` (ChatGPT login) |
| `opencode` | `opencode run` | `permission` block merged into `opencode.json`; roles in `.opencode/agents/` | provider key (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`), `OPENCODE_HOME`, or `OPENCODE_CONFIG_CONTENT` |

To run codex or opencode in the compose stack:

1. In `.env`, set `GOLEM_BACKEND` (required — which backend the entrypoint
   authenticates and the shem runs) plus that backend's auth. The images
   install all three CLIs by default, local builds included, so nothing is
   rebuilt to switch. `GOLEM_BACKENDS` exists to slim a custom local build.
2. Optionally add a `backend:` block to `deploy/shem.yaml` to override models
   or settings. An explicit `adapter:` there that disagrees with
   `GOLEM_BACKEND` stops the shem at startup; with no block (or no `adapter:`
   key) the environment selects.
3. Check it: `docker compose exec shem golem models probe --config /etc/golem/shem.yaml`.

Notes:

- `CODEX_HOME` / `OPENCODE_HOME` are mounted read-only; their credential files
  are copied in at start, so golem never edits your own config. A refreshed
  codex login stays in the container.
- Codex's own sandbox cannot start under Docker, so the container sets
  `GOLEM_CODEX_SANDBOX=danger-full-access` (outside Docker the default is
  `workspace-write`). Codex custom providers must speak the Responses API.
- Opencode is the adapter for any OpenAI-compatible endpoint. Declare a
  provider (`"npm": "@ai-sdk/openai-compatible"`, `baseURL`,
  `"apiKey": "{env:OPENAI_API_KEY}"`) in `OPENCODE_CONFIG_CONTENT`, put the
  key in `OPENAI_API_KEY`, and list `provider/model` ids under `models:`.
  `.env.example` has a working Ollama Cloud example.
- Unlisted commands are denied, not prompted: `opencode run` would abort on a
  prompt. Codex rules match plain commands; a compound shell line can slip past
  a forbidden prefix.

Adding a backend means implementing `agentrunner.Adapter` and calling
`Register` from an `init`.
