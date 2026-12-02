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

func (e *GolemExecutor) finishWorkPhase(ctx context.Context, cfg *config.Config, c *client.Client,
	claim *client.ClaimResponse, repoPath, ticketDir, what, branch string,
) error {
	ticketID := claim.TicketID

	localPhase, sha, stateErr := readState(ticketDir)
	orchPhase := toOrchestratorPhase(localPhase)
	worktree := filepath.Join(ticketDir, "worktree")
	if sha == "" {
		if head, err := revParse(ctx, worktree, "HEAD"); err == nil {
			sha = head
		}
	}

	if sha != "" && localPhase != "" {
		PostCheckpointWithRetry(c, ticketID, localPhase, sha, 5) //nolint:errcheck
	}

	if orchPhase != "ready-for-review" {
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
			if i := strings.Index(ev, evidence.EnvironmentMarker); i == 0 || i > 0 && ev[i-1] == '\n' {
				return errors.New(boundctx.Excerpt(strings.TrimSpace(ev[i:]), 2*boundctx.DefaultPerInput))
			}
			return fmt.Errorf("%s finished but the review gate did not pass; reviewer attestation and gate evidence:\n%s", what, boundctx.Excerpt(ev, 2*boundctx.DefaultPerInput))
		}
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
			postStatus(c, ticketID, "Branch push failed, no pull request will be opened: "+pushErr.Error())
		} else {
			postStatus(c, ticketID, "Pushed "+branch+" to origin")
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
			if claim.Epic == nil {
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

	testerRequired := testerRequired(claim)
	if claim.Epic != nil {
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
