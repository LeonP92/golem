---
name: delete-comment
description: Audit and delete code comments in this Go repository, then tighten the comment ratchet. Use for `/delete-comment [path]` to repeat the comment cleanup on a path or the whole repo.
---

# delete-comment

Repeat the comment audit. Argument: an optional path (default: the whole repo).
The rule: the only comment this repo keeps is a short (one or two lines)
`Decision:` comment recording a major architecture decision: security, data
integrity, concurrency, protocol, or a consequential external quirk. `go run ./cmd/commentlint` enforces it with a
ratchet baseline (`.commentlint-baseline`).

## 1. Collect every comment block

Do not classify by regex. Write a throwaway program outside the repo that walks
the `.go` files under the path with `go/scanner` (`ScanComments`), groups
adjacent full-line comment lines into one block (a trailing comment is its own
block), and writes one record per block: id, file, line, the text, and the next
line of code. Skip the files and comments listed under "Never touch". Number
the blocks and read them in batches.

## 2. Classify each block by reading it

- **Tautology**: repeats what the name, signature or code already says. Delete.
- **Stale**: refers to code, tickets, rounds, findings, files or behaviour that
  is gone or no longer relevant. Grep to verify before calling it stale.
  A bare ticket or milestone reference with no reasoning is stale. Delete.
- **Excuse**: justifies a shortcut, workaround, hack, TODO, "for now" or a known
  limit (including `shortcut:` and `ponytail:` comments). Delete the comment and
  file an issue that describes the hack and the proper fix. Do not leave the
  excuse behind as a `Decision:`.
- **Decision**: a major architectural, security, data-integrity, concurrency or
  protocol decision (cross-cutting, or an invariant whose loss would plausibly
  make someone break the system), or a consequential external quirk. Keep it,
  rewritten to start with `Decision:` in one or two short lines. Everything else
  is deleted: local implementation reasons, test-pinning notes, naming or shape
  choices, small ordering notes, anything the code or tests reveal. When in doubt,
  delete; expect to keep a small fraction (single to low double digit percent).
  The lint accepts any `Decision:` block, so this judgement is yours.

Record one verdict per block id in a file outside the repo. You may not guess a
verdict for a block you did not read; if you cannot finish, do the highest-value
directories first and report exact coverage.

## 3. Never touch

- `//go:*`, `// +build`, `//nolint`, `//export`, `//line`, `//lint:*`, cgo
  preambles above `import "C"`, `// Output:` in examples.
- SPDX, license and copyright headers; generated files (`Code generated ... DO NOT
  EDIT.`); `testdata`, vendored code.
- Anything a test or script reads as text. Before deleting, grep the tests and
  lints for source-text reads. This repo's tests that parse sources use the AST
  (internal/agentenv, internal/orchestrator/api dispatcher test) or skip comments
  (internal/shem/worker vendor-neutral test), but check again.
- Markdown, role prompts (`internal/roles/defaults`, `.golem/roles`,
  `.claude/agents`), YAML, shell and Dockerfile comments: out of scope here.

## 4. Apply mechanically

Apply the verdicts with a program, not by hand: delete the lines of Tautology,
Stale and Excuse blocks; rewrite Decision blocks. Then `gofmt -w` the changed
files.

## 5. Prove only comments changed

For every changed `.go` file, scan the original (from git) and the new file with
`go/scanner` without `ScanComments` and compare the token streams (token kind and
literal): they must be identical. Exclude only files you added. Then run
`gofmt -l .`, `go vet ./...`, and `go test ./...`.

## 6. Lower the baseline and file issues

- `go run ./cmd/commentlint` must pass. If it says comments were removed, run
  `go run ./cmd/commentlint -update` and commit `.commentlint-baseline`. The
  update refuses to raise any count, so it only ever tightens.
- Write the Excuse issues to a single markdown file (title, file:line, the
  original comment, what the hack is, the proper fix). Do not fix the code in
  this change.
- Review the diff before committing; subagent changes are reviewed too.
