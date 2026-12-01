# Working in this repository

## Comments

Do not add comments. The only comment allowed is one that starts with
`Decision:` and records a non-obvious why: an invariant, a security reason,
an ordering requirement, a quirk of an external system, or a trade-off a
reader would otherwise undo. Keep it short.

Never use `Decision:` to excuse a shortcut, workaround or TODO. Fix the code,
or file an issue for it. This applies to every golem ticket.

`go run ./cmd/commentlint` (part of `make check` and CI) fails on any other
comment and on any file whose count exceeds `.commentlint-baseline`. When you
delete comments, tighten the baseline with `go run ./cmd/commentlint -update`
and commit it. Repeat the audit with `/delete-comment [path]`.
