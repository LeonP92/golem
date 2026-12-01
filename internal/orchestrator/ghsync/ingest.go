package ghsync

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/google/uuid"
	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/slug"
	"gorm.io/gorm"
)

const cursorOverlap = time.Minute

type Syncer struct {
	DB *gorm.DB
	GH github.Client

	NotifyShem func(shemID uint, msgType, ticketID, repoRemote string)
}

func NewSyncer(gdb *gorm.DB, client github.Client) *Syncer {
	return &Syncer{DB: gdb, GH: client}
}

func (s *Syncer) IngestRepo(ctx context.Context, repo *db.GitHubRepo) error {
	since := time.Time{}
	if repo.LastIssueSync != nil {
		since = *repo.LastIssueSync
	}

	page, err := s.GH.ListIssuesSince(ctx, repo.Owner, repo.Name, repo.Label, since, repo.ETag)
	if err != nil {
		s.recordRepoError(repo, err)
		return fmt.Errorf("list issues for %s: %w", repo.RepoRemote, err)
	}

	now := time.Now()
	if page.NotModified {
		if err := s.DB.Model(repo).Updates(map[string]any{
			"last_polled_at": now, "last_error": "",
		}).Error; err != nil {
			return fmt.Errorf("record not-modified poll for %s: %w", repo.RepoRemote, err)
		}

		parked, err := s.hasParkedOutboxRows(repo.RepoRemote)
		if err != nil {
			return fmt.Errorf("check parked outbox rows for %s: %w", repo.RepoRemote, err)
		}
		if !parked {
			return nil
		}
		if err := s.ReconcileRepo(ctx, repo); err != nil {
			return fmt.Errorf("reconcile %s: %w", repo.RepoRemote, err)
		}
		return nil
	}

	newest := since
	var failure error
	applied := 0
	for _, issue := range page.Issues {
		if err := s.applyIssue(ctx, repo, issue); err != nil {
			// Decision: one bad issue must not abandon the page, but the
			// cursor must not advance past the failure or that issue is never
			// retried.
			log.Printf("ghsync: repo %s issue #%d: %v", repo.RepoRemote, issue.Number, err)
			if failure == nil {
				failure = err
			}
			continue
		}
		applied++
		if issue.UpdatedAt.After(newest) {
			newest = issue.UpdatedAt
		}
	}

	if applied == 0 && failure == nil {
		log.Printf("ghsync: %s: polled, no issues carrying label %q", repo.RepoRemote, repo.Label)
	} else if failure == nil {
		log.Printf("ghsync: %s: polled, %d issue(s) with label %q applied",
			repo.RepoRemote, applied, repo.Label)
	}

	updates := map[string]any{"last_polled_at": now}
	if failure != nil {
		updates["last_error"] = failure.Error()
	} else {
		updates["last_error"] = ""
		if page.ETag != "" {
			updates["etag"] = page.ETag
		}
		if newest.After(since) {
			cursor := newest.Add(-cursorOverlap)
			updates["last_issue_sync"] = cursor
			repo.LastIssueSync = &cursor
		}
	}
	if err := s.DB.Model(repo).Updates(updates).Error; err != nil {
		return fmt.Errorf("record poll result for %s: %w", repo.RepoRemote, err)
	}

	if err := s.ReconcileRepo(ctx, repo); err != nil {
		return fmt.Errorf("reconcile %s: %w", repo.RepoRemote, err)
	}
	return nil
}

func (s *Syncer) applyIssue(ctx context.Context, repo *db.GitHubRepo, issue github.Issue) error {
	var ticket db.Ticket
	err := s.DB.Where("repo_remote = ? AND issue_number = ?", repo.RepoRemote, issue.Number).
		First(&ticket).Error

	if errors.Is(err, gorm.ErrRecordNotFound) {
		if issue.State != "open" {
			return nil
		}
		return s.createTicketFromIssue(ctx, repo, issue)
	}
	if err != nil {
		return fmt.Errorf("look up ticket for issue #%d: %w", issue.Number, err)
	}

	description := issue.TicketDescription()
	bodyHash := HashDescription(description)
	updates := map[string]any{
		"title":       issue.Title,
		"description": description,
		"issue_url":   issue.HTMLURL,
		"body_hash":   bodyHash,
	}

	if issue.State == "closed" {
		if ticket.Phase != "closed" {
			updates["phase"] = "closed"
		}
		if err := s.DB.Model(&db.Ticket{}).Where("id = ?", ticket.ID).Updates(updates).Error; err != nil {
			return fmt.Errorf("update ticket %s for issue #%d: %w", ticket.ID, issue.Number, err)
		}
		return nil
	}

	if !ticket.IntakeApproved || bodyHash == ticket.ApprovedBodyHash {
		if err := s.DB.Model(&db.Ticket{}).Where("id = ?", ticket.ID).Updates(updates).Error; err != nil {
			return fmt.Errorf("update ticket %s for issue #%d: %w", ticket.ID, issue.Number, err)
		}
		return nil
	}

	// Decision: re-gate decides atomically in the same update (assigned_shem
	// IS NULL), so a ticket is never both claimed and re-gated to
	// pending-approval.
	var logMsg string
	txErr := s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&db.Ticket{}).Where("id = ?", ticket.ID).Updates(updates).Error; err != nil {
			return fmt.Errorf("update ticket %s for issue #%d: %w", ticket.ID, issue.Number, err)
		}
		regate := tx.Model(&db.Ticket{}).
			Where("id = ? AND assigned_shem IS NULL", ticket.ID).
			Updates(map[string]any{
				"intake_approved":    false,
				"approved_body_hash": "",
				"phase":              "pending-approval",
			})
		if regate.Error != nil {
			return regate.Error
		}
		if regate.RowsAffected > 0 {
			logMsg = "Issue body changed after approval; a human must re-approve before this ticket can be claimed."
		} else {
			logMsg = "Issue body changed after approval; this ticket is already claimed, so the running agent is still working from the previously approved text."
		}
		return nil
	})
	if txErr != nil {
		return txErr
	}
	if err := appendLog(s.DB, ticket.ID, "STATUS", "system", "", logMsg); err != nil {
		return fmt.Errorf("log post-approval edit for ticket %s: %w", ticket.ID, err)
	}
	return nil
}

func (s *Syncer) createTicketFromIssue(ctx context.Context, repo *db.GitHubRepo, issue github.Issue) error {
	base, err := s.GH.DefaultBranch(ctx, repo.Owner, repo.Name)
	if err != nil {
		return fmt.Errorf("default branch for %s (issue #%d): %w", repo.RepoRemote, issue.Number, err)
	}
	if base == "" {
		return fmt.Errorf("default branch for %s (issue #%d): GitHub returned an empty branch name",
			repo.RepoRemote, issue.Number)
	}
	id := uuid.NewString()
	number := issue.Number
	description := issue.TicketDescription()
	ticket := db.Ticket{
		ID:          id,
		RepoRemote:  repo.RepoRemote,
		BaseBranch:  base,
		Title:       issue.Title,
		Branch:      slug.Branch(issue.Title, id),
		Description: description,
		BodyHash:    HashDescription(description),
		// Decision: externally-sourced tickets are NOT claimable on arrival:
		// the issue body is untrusted and feeds agent prompts, so a human
		// releases the ticket after reading it.
		Phase:       "pending-approval",
		IssueNumber: &number,
		IssueURL:    issue.HTMLURL,
	}
	createErr := s.DB.Create(&ticket).Error
	if createErr != nil && db.IsDuplicateKey(createErr) {
		return nil
	}
	if createErr != nil {
		return fmt.Errorf("create ticket for issue #%d: %w", issue.Number, createErr)
	}
	return nil
}

func (s *Syncer) recordRepoError(repo *db.GitHubRepo, err error) {
	now := time.Now()
	if uerr := s.DB.Model(repo).Updates(map[string]any{
		"last_polled_at": now,
		"last_error":     err.Error(),
	}).Error; uerr != nil {
		log.Printf("ghsync: repo %s: failed to record poll error: %v", repo.RepoRemote, uerr)
	}
}
