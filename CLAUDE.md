# Working in this repository

## Comments

Do not add comments. The only comment allowed is one that starts with
`Decision:` and records a major architecture decision: a security,
data-integrity, concurrency or protocol decision that is cross-cutting, or a
consequential quirk of an external system. Keep it to one or two short lines.
Local implementation reasons, naming choices, test notes and anything the code
or tests already show get no comment.

Never use `Decision:` to excuse a shortcut, workaround or TODO. Fix the code,
or file an issue for it. This applies to every golem ticket.

`go run ./cmd/commentlint` (part of `make check` and CI) fails on any other
comment and on any file whose count exceeds `.commentlint-baseline`. It accepts
any `Decision:` block, so reviewers (human and agent) must reject minor ones.
When you delete comments, tighten the baseline with
`go run ./cmd/commentlint -update` and commit it. Repeat the audit with
`/delete-comment [path]`.
