package ghsync

import (
	"context"
	"fmt"
	"log"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

func (s *Syncer) ReconcileRepo(ctx context.Context, repo *db.GitHubRepo) error {
	var tickets []db.Ticket
	if err := s.DB.
		Where("repo_remote = ? AND issue_number IS NOT NULL", repo.RepoRemote).
		Find(&tickets).Error; err != nil {
		return fmt.Errorf("query linked tickets for %s: %w", repo.RepoRemote, err)
	}

	for _, ticket := range tickets {
		if err := s.reconcileTicket(ctx, repo, ticket); err != nil {
			log.Printf("ghsync: reconcile ticket %s (issue #%d): %v",
				ticket.ID, *ticket.IssueNumber, err)
		}
	}
	return nil
}

func (s *Syncer) reconcileTicket(ctx context.Context, repo *db.GitHubRepo, ticket db.Ticket) error {
	number := *ticket.IssueNumber
	issue, err := s.GH.GetIssue(ctx, repo.Owner, repo.Name, number)
	if err != nil {
		return fmt.Errorf("get issue #%d: %w", number, err)
	}

	if repo.Label != "" && !issue.HasLabel(repo.Label) {
		log.Printf("ghsync: issue #%d lost the %q trigger label; ticket %s continues",
			number, repo.Label, ticket.ID)
	}

	if ticket.Phase == "closed" {
		if issue.State == "closed" {
			return nil
		}
		log.Printf("ghsync: issue #%d is open but ticket %s is closed; re-closing it "+
			"(Golem has no reopen action — close the ticket's GitHub issue from Golem, or "+
			"open a new issue, rather than reopening this one)", number, ticket.ID)
		if err := s.GH.SetIssueState(ctx, repo.Owner, repo.Name, number, "closed"); err != nil {
			return fmt.Errorf("close issue #%d: %w", number, err)
		}
		return nil
	}

	if err := s.applyPhaseLabel(ctx, *repo, issue, ticket.Phase); err != nil {
		return fmt.Errorf("apply phase label for issue #%d: %w", number, err)
	}
	return nil
}

func (s *Syncer) hasParkedOutboxRows(repoRemote string) (bool, error) {
	var count int64
	err := s.DB.Model(&db.GitHubOutbox{}).
		Joins("JOIN tickets ON tickets.id = git_hub_outboxes.ticket_id").
		Where("tickets.repo_remote = ? AND git_hub_outboxes.done_at IS NULL AND git_hub_outboxes.attempts >= ?",
			repoRemote, MaxAttempts).
		Count(&count).Error
	if err != nil {
		return false, fmt.Errorf("count parked outbox rows for %s: %w", repoRemote, err)
	}
	return count > 0, nil
}
