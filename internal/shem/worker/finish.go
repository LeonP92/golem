package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"github.com/leonp92/golem/internal/blog"
	"github.com/leonp92/golem/internal/boundctx"
	"github.com/leonp92/golem/internal/evidence"
	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/shem/client"
	"github.com/leonp92/golem/internal/shem/config"
	"github.com/leonp92/golem/internal/ticket"
)

func testerRequired(claim *client.ClaimResponse) bool {
	return claim.TesterRequired || (claim.Epic != nil && claim.Epic.TesterRequired)
}

// Decision: reads what the agent actually left behind before moving the
// ticket: an agent that stopped before `golem ticket review` leaves an
// earlier phase, and posting it would move the ticket backwards. An agent
// that did not advance the local ticket has not finished: error, park in
// needs-attention with the reason.
func (e *GolemExecutor) finishWorkPhase(ctx context.Context, cfg *config.Config, c *client.Client,
	claim *client.ClaimResponse, repoPath, ticketDir, what, branch string,
) error {
	ticketID := claim.TicketID

	localPhase, sha, stateErr := readState(ticketDir)
	orchPhase := toOrchestratorPhase(localPhase)
	worktree := filepath.Join(ticketDir, "worktree")
	if sha == "" {
		// Decision: State files do not carry a commit SHA. Capture the actual branch head
		// so a human retry can reconstruct this exact worktree on another shem.
		if head, err := revParse(ctx, worktree, "HEAD"); err == nil {
			sha = head
		}
	}

	// Decision: Written either way, and before the early return: the checkpoint lets an
	// explicit retry resume this phase instead of starting from brainstorm.
	if sha != "" && localPhase != "" {
		PostCheckpointWithRetry(c, ticketID, localPhase, sha, 5) //nolint:errcheck
	}

	if orchPhase != "ready-for-review" {
		// Decision: A failed gate is a real verdict, not a missing step. `golem ticket
		// review` writes needs-attention itself when the gate commands do not
		// pass, and reporting that as "did not complete" would blame the
		// agent for work the gate deliberately rejected.
		if localPhase == "needs-attention" {
			ev := ""
			if entries, err := blog.ReadAll(filepath.Join(ticketDir, "log.jsonl")); err == nil {
				for i := len(entries) - 1; i >= 0; i-- {
					if entries[i].Role == "reviewer" || entries[i].Role == "gate" {
						ev = entries[i].Message + "\n" + ev
						if entries[i].Role == "gate" {
							break
						}
					}
				}
			}
			// Decision: Only a marker that starts a line is ours; test output can quote it mid-line.
			if i := strings.Index(ev, evidence.EnvironmentMarker); i == 0 || i > 0 && ev[i-1] == '\n' {
				return errors.New(boundctx.Excerpt(strings.TrimSpace(ev[i:]), 2*boundctx.DefaultPerInput))
			}
			return fmt.Errorf("%s finished but the review gate did not pass; reviewer attestation and gate evidence:\n%s", what, boundctx.Excerpt(ev, 2*boundctx.DefaultPerInput))
		}
		// Decision: The local phase is named because it is the whole diagnosis: "plan"
		// means the agent stopped at the planning gate, "implement" means the
		// review gate did not run or did not reach a verdict.
		if stateErr != nil {
			return fmt.Errorf("%s did not complete: no readable ticket state in %s (%v), "+
				"so there is nothing to review", what, ticketDir, stateErr)
		}
		return fmt.Errorf("%s did not complete: the agent left the local ticket at phase %q "+
			"instead of advancing it, so it is not ready for review — see the log above for "+
			"what it was waiting on", what, localPhase)
	}

	postStatus(c, ticketID, what+" complete — ready for review")
	if !cfg.NoPush && !strings.HasPrefix(claim.RepoRemote, "local://") {
		if pushErr := pushTicketBranch(ctx, repoPath, worktree, branch, claim.RepoRemote); pushErr != nil {
			if claim.Epic != nil {
				return fmt.Errorf("publishing epic child: %w", pushErr)
			}
			// Decision: A failed push must not block the ordinary ticket lifecycle: it still
			// reaches ready-for-review, just without a pull request.
			postStatus(c, ticketID, "Branch push failed, no pull request will be opened: "+pushErr.Error())
		} else {
			postStatus(c, ticketID, "Pushed "+branch+" to origin")
			// Decision: The first child to finish creates the integration ref at the
			// pinned base. Non-fatal: the lane creates a missing target at
			// the pinned head, so a later child retries none of this.
			if claim.Epic != nil {
				var baseSHA string
				if st, err := ticket.Load(ticketDir); err == nil {
					baseSHA = st.BranchBaseSHA
				}
				if baseSHA == "" {
					postStatus(c, ticketID, "No pinned base SHA recorded; leaving the "+
						"integration ref to another child")
				} else if err := ensureRemoteBaseRef(ctx, repoPath, integrationRemote(cfg, claim, repoPath),
					claim.Epic.BaseFallback, claim.BaseBranch, baseSHA); err != nil {
					postStatus(c, ticketID, "Could not create integration ref "+
						claim.BaseBranch+": "+firstLineOf(err.Error()))
					log.Printf("executor: ensure base ref for %s: %v", ticketID, err)
				}
			}
			// Decision: An epic child has no pull request, so no description is
			// generated for it; the branch report still lands, because
			// branch_pushed records that the lane has something to merge.
			if claim.Epic == nil {
				// Decision: Generated here, after the push and before the report, because
				// the description is written from the branch's own diff and only
				// this host has it. A failure is logged and the report goes out
				// anyway: the orchestrator falls back to a minimal body, so a
				// missing description costs a good write-up, not the pull
				// request.
				prBody, bodyErr := e.generatePRDescription(ctx, repoPath, ticketID, e.claimModel(c, claim, models.StagePRDescription))
				if bodyErr != nil {
					postStatus(c, ticketID, "Could not generate the pull request description: "+
						firstLineOf(bodyErr.Error()))
					log.Printf("executor: pr description for %s: %v", ticketID, bodyErr)
				}
				if pErr := c.PostBranchPushed(ticketID, prBody); pErr != nil {
					log.Printf("executor: post branch-pushed: %v", pErr)
				}
			} else if pErr := c.PostBranchPushed(ticketID, ""); pErr != nil {
				log.Printf("executor: post branch-pushed: %v", pErr)
			}
		}
	}

	// Decision: the tester is a ticket-level stage (epics compose it by
	// setting the flag on children); the claim's epic-scoped flag keeps the
	// gate for an orchestrator that predates the ticket flag. None of this
	// hangs off the push: a no_push or local:// run merges from the local
	// repository.
	testerRequired := testerRequired(claim)
	if claim.Epic != nil {
		// Decision: epic child: the phase lands FIRST, because the
		// orchestrator's verdict handling bounces a failed child out of
		// ready-for-review, so it must be there before the verdict; then the
		// tester; then this shem merges into the run's target ref itself.
		if phErr := c.PostPhase(ticketID, orchPhase); phErr != nil {
			if errors.Is(phErr, client.ErrNotOwner) {
				log.Printf("executor: ticket %s was requeued, stopping", ticketID)
				return nil
			}
			log.Printf("executor: post phase error: %v", phErr)
			return nil
		}
		verdict := ""
		if testerRequired {
			verdict = e.runTesterStage(ctx, c, claim, repoPath, worktree, ticketDir)
		}
		if testerRequired && verdict != "pass" {
			// Decision: The orchestrator bounced the child to revising or
			// parked it; the lane is not this shem's to take.
			return nil
		}
		e.integrateEpicChild(ctx, cfg, c, claim, repoPath, branch)
		return nil
	}
	if testerRequired {
		e.runTesterStage(ctx, c, claim, repoPath, worktree, ticketDir)
	}

	if phErr := c.PostPhase(ticketID, orchPhase); phErr != nil {
		if errors.Is(phErr, client.ErrNotOwner) {
			log.Printf("executor: ticket %s was requeued, stopping", ticketID)
			return nil
		}
		log.Printf("executor: post phase error: %v", phErr)
	}
	return nil
}
