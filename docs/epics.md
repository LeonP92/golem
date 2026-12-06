# Epic runs

How to create, plan, run and integrate an epic from the UI. For the full model, the HTTP API and a worked example, see [Tickets and Epics](tickets-and-epics.md). [Back to the README](../README.md).

An epic turns one specification into several dependent tickets (UI: **Epics**).

1. **Create** with a repo, base branch and spec. Choose a branch strategy
   (`epic-branch` integrates children into `epic/<id>`; `trunk-flags` into
   base) and a delivery target (`feature-branch`: the final merge is yours;
   `base-branch`). Options: auto-merge children (makes a tester pass
   mandatory) and auto-approve child phases (snapshotted into each child
   when it is created).
2. **Plan**: paste a plan revision as JSON — requirements, nodes (title,
   scope, `acceptance_commands`, `requirement_ids`) and dependency edges.
   It is validated (coverage, cycles, keys); every save is a new immutable
   revision.
3. **Approve** the current revision (bound to its content hash), then
   **Start**: each node becomes an ordinary ticket. A child is claimable
   only while the run is `running` and all its predecessors are integrated.
4. Children run the normal lifecycle. Their acceptance commands run in the
   gate; with the tester required, the shem runs the `tester` role on the
   pushed head and records its verdict.
5. **Integration**: the shem that finished a child merges it into the
   run's integration branch itself, through plain git — no GitHub, no
   pull requests. Once the tester has passed the exact head, the shem
   takes the run's integration slot (one merge at a time per run),
   merges in a Golem-owned mirror, and pushes the integration branch.
   With pushes enabled that push goes to the run's remote; with
   `no_push` (or a `local://` repo) the merge lands in the local
   repository, next to the ticket branches. The receipt unblocks
   successors; a conflict sends the child back to revising with the
   conflicted files as feedback (bounded by `GOLEM_FIX_ATTEMPTS`,
   default 3). Each result consumes the unique lease for its tested
   head; stale results cannot release newer work. The worker reconciles
   unfinished integrations every 10 seconds, including after outages or
   a restart. Paused runs wait without spending fix attempts. A human can also record a receipt by hand via
   `POST /api/epics/{id}/nodes/{key}/integrate`.
6. **Pause/Resume** stops and restarts claims and merges. **Cancel**
   (UI or `POST /api/epics/{id}/cancel`) abandons a run that has not
   completed and closes its open tickets; branches are kept. When every node
   is integrated the run waits for final review (`trunk-flags` completes
   instead). With the GitHub add-on enabled for the repo, this is when
   the integration branch's pull request to base is opened.

The final merge to base is always yours: mark the run completed (UI or
`POST /api/epics/{id}/merge-final`) with the resulting base head SHA after merging the integration
branch. Details: `.golem/wiki/modules/orchestrator-epics.md`.
