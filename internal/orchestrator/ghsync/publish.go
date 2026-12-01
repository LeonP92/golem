package ghsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
)

// Decision: after this many failed deliveries a row is parked: left undone
// and not retried until an operator asks again from the GitHub settings page
// (ParkedRows, RetryParkedRow); nothing else resets Attempts.
const MaxAttempts = 8

// Decision: PhaseLabelPrefix is the namespace Golem owns on GitHub issues. Labels
// outside it are never added, removed, or overwritten.
const PhaseLabelPrefix = "golem:"

// Decision: drainBatch is the maximum number of rows handled in one pass, so a large
// backlog cannot monopolise the ticker.
const drainBatch = 50

// Decision: maxBackoffShift bounds the left-shift in Backoff. 2^20 minutes is already
// many orders of magnitude past the 30-minute cap, so clamping the shift here
// keeps the arithmetic (and any future MaxAttempts increase) far from
// int64/time.Duration overflow while leaving every capped value unchanged.
const maxBackoffShift = 20

// Decision: Backoff returns the delay before retry number attempts: 1m, 2m, 4m, 8m …
// capped at 30 minutes. attempts is clamped to 1 (an attempts value below 1
// is not meaningful — the first attempt is attempts==1).
func Backoff(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	shift := attempts - 1
	if shift > maxBackoffShift {
		shift = maxBackoffShift
	}
	d := time.Minute << uint(shift)
	if d <= 0 || d > 30*time.Minute {
		return 30 * time.Minute
	}
	return d
}

// Decision: delivers every due outbox row; a failing row retries later with
// exponential backoff and parks after MaxAttempts; delivery errors never
// abort the pass. A row's post-delivery local write and its done_at commit
// happen in one transaction (commitSuccess): the GitHub call has already
// irreversibly happened, so a failure on the local side must never leave a
// half-applied result such as a pull request linked onto the ticket while the
// row looks undelivered.
func (s *Syncer) Drain(ctx context.Context) error {
	var rows []db.GitHubOutbox
	if err := s.DB.
		Where("done_at IS NULL AND attempts < ? AND next_attempt <= ?", MaxAttempts, time.Now()).
		Order("id asc").Limit(drainBatch).Find(&rows).Error; err != nil {
		return fmt.Errorf("query outbox rows: %w", err)
	}

	for _, row := range rows {
		postWrite, err := s.deliver(ctx, row)
		if err != nil {
			s.recordFailure(row, err)
			continue
		}
		if err := s.commitSuccess(row, postWrite); err != nil {
			// Decision: GitHub already accepted the call; only the local commit
			// failed. That must not be silently dropped (it would leave
			// the row eligible for redelivery with no record of the
			// failure) and must not mark the row done — route it through
			// the same retry/backoff/parking path as any other failure.
			s.recordFailure(row, err)
		}
	}
	return nil
}

// Decision: commitSuccess finalises a successful delivery: it runs the kind-specific
// local write returned by deliver (postWrite, nil for kinds with none) and
// the done_at update in a single transaction, so a failure of either leaves
// neither applied.
func (s *Syncer) commitSuccess(row db.GitHubOutbox, postWrite func(tx *gorm.DB) error) error {
	now := time.Now()
	return s.DB.Transaction(func(tx *gorm.DB) error {
		if postWrite != nil {
			if err := postWrite(tx); err != nil {
				return err
			}
		}
		if err := tx.Model(&db.GitHubOutbox{}).Where("id = ?", row.ID).
			Updates(map[string]any{"done_at": now, "last_error": ""}).Error; err != nil {
			return fmt.Errorf("mark outbox row %d done: %w", row.ID, err)
		}
		return nil
	})
}

// Decision: deliver performs the GitHub call for one row. When the delivery has a
// local write of its own to make (currently only KindPR, recording the
// created pull request's number/URL onto the ticket), deliver does not
// perform that write itself — it returns a closure that Drain runs inside
// the same transaction as marking the row done, via commitSuccess. Kinds
// with no local write beyond done_at return a nil closure.
func (s *Syncer) deliver(ctx context.Context, row db.GitHubOutbox) (func(tx *gorm.DB) error, error) {
	if row.EpicID != "" {
		return s.deliverEpicPR(ctx, row)
	}
	ticket, repo, err := s.linkedIssue(row.TicketID, row.Kind == KindPR)
	if err != nil {
		return nil, err
	}
	number := 0
	if ticket.IssueNumber != nil {
		number = *ticket.IssueNumber
	}

	switch row.Kind {
	case KindComment:
		var p CommentPayload
		if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
			return nil, fmt.Errorf("decode comment payload for outbox row %d: %w", row.ID, err)
		}
		if err := s.GH.CreateComment(ctx, repo.Owner, repo.Name, number, p.Body); err != nil {
			return nil, fmt.Errorf("create comment on %s#%d: %w", repo.RepoRemote, number, err)
		}
		return nil, nil

	case KindLabel:
		var p LabelPayload
		if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
			return nil, fmt.Errorf("decode label payload for outbox row %d: %w", row.ID, err)
		}
		issue, err := s.GH.GetIssue(ctx, repo.Owner, repo.Name, number)
		if err != nil {
			return nil, fmt.Errorf("load issue %s#%d: %w", repo.RepoRemote, number, err)
		}
		return nil, s.applyPhaseLabel(ctx, repo, issue, p.Phase)

	case KindClose:
		if err := s.GH.SetIssueState(ctx, repo.Owner, repo.Name, number, "closed"); err != nil {
			return nil, fmt.Errorf("close %s#%d: %w", repo.RepoRemote, number, err)
		}
		return nil, nil

	case KindPR:
		var p PRPayload
		if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
			return nil, fmt.Errorf("decode pr payload for outbox row %d: %w", row.ID, err)
		}
		pr, err := s.GH.CreatePullRequest(ctx, repo.Owner, repo.Name,
			p.Head, p.Base, p.Title, p.Body, ticket.EpicID == nil)
		if err != nil {
			// Decision: delivery is at-least-once: a local failure after
			// GitHub accepted CreatePullRequest redelivers the row, and real
			// GitHub answers 422 already exists, which never succeeds.
			// Converge on the existing pull request instead, but only for a
			// 422 where the lookup finds a pull request for this head; any
			// other failure takes the ordinary retry-and-park path with the
			// original error.
			existing, found, lookupErr := s.recoverExistingPR(ctx, repo, p.Head, err)
			if lookupErr != nil {
				return nil, lookupErr
			}
			if !found {
				return nil, fmt.Errorf("create pull request for ticket %s: %w", ticket.ID, err)
			}
			pr = existing
		}
		ticketID := ticket.ID
		return func(tx *gorm.DB) error {
			if err := tx.Model(&db.Ticket{}).Where("id = ?", ticketID).
				Updates(map[string]any{"pr_number": pr.Number, "pr_url": pr.HTMLURL}).Error; err != nil {
				return fmt.Errorf("record pull request %d on ticket %s: %w", pr.Number, ticketID, err)
			}
			return nil
		}, nil

	default:
		return nil, fmt.Errorf("unknown outbox kind %q on row %d", row.Kind, row.ID)
	}
}

// Decision: deliverEpicPR handles a run-level outbox row. KindPR is the only kind a
// run enqueues: the integration branch's final pull request, opened when
// the run reached awaiting-final-review. Its local write records the pull
// request on the epic, not a ticket.
func (s *Syncer) deliverEpicPR(ctx context.Context, row db.GitHubOutbox) (func(tx *gorm.DB) error, error) {
	if row.Kind != KindPR {
		return nil, fmt.Errorf("epic outbox row %d has kind %q, want %q", row.ID, row.Kind, KindPR)
	}
	var e db.Epic
	if err := s.DB.First(&e, "id = ?", row.EpicID).Error; err != nil {
		return nil, fmt.Errorf("load epic %s: %w", row.EpicID, err)
	}
	var repo db.GitHubRepo
	if err := s.DB.First(&repo, "repo_remote = ?", e.RepoRemote).Error; err != nil {
		return nil, fmt.Errorf("load repo %s: %w", e.RepoRemote, err)
	}
	var p PRPayload
	if err := json.Unmarshal([]byte(row.Payload), &p); err != nil {
		return nil, fmt.Errorf("decode pr payload for outbox row %d: %w", row.ID, err)
	}
	pr, err := s.GH.CreatePullRequest(ctx, repo.Owner, repo.Name, p.Head, p.Base, p.Title, p.Body, false)
	if err != nil {
		existing, found, lookupErr := s.recoverExistingPR(ctx, repo, p.Head, err)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if !found {
			return nil, fmt.Errorf("create final pull request for epic %s: %w", e.ID, err)
		}
		pr = existing
	}
	epicID := e.ID
	return func(tx *gorm.DB) error {
		if err := tx.Model(&db.Epic{}).Where("id = ?", epicID).
			Updates(map[string]any{"final_pr_number": pr.Number, "final_pr_url": pr.HTMLURL}).Error; err != nil {
			return fmt.Errorf("record final pull request %d on epic %s: %w", pr.Number, epicID, err)
		}
		return nil
	}, nil
}

// Decision: returns found=false for non-422 failures and for a 422 with no
// pull request for the head, so the caller treats createErr as an ordinary
// failure. A failure of the lookup itself is returned as an error: the row
// must be retried, not declared undeliverable on a call that never answered.
func (s *Syncer) recoverExistingPR(ctx context.Context, repo db.GitHubRepo, head string, createErr error) (github.PullRequest, bool, error) {
	if !errors.Is(createErr, github.ErrPullRequestUnprocessable) {
		return github.PullRequest{}, false, nil
	}
	existing, found, err := s.GH.FindPullRequest(ctx, repo.Owner, repo.Name, head)
	if err != nil {
		return github.PullRequest{}, false, fmt.Errorf(
			"look up existing pull request for %s:%s after %v: %w", repo.RepoRemote, head, createErr, err)
	}
	if !found {
		return github.PullRequest{}, false, nil
	}
	log.Printf("ghsync: pull request for %s:%s already existed (#%d); recording it instead of re-creating",
		repo.RepoRemote, head, existing.Number)
	return existing, true, nil
}

// Decision: labels outside the golem:* namespace, including the opt-in
// trigger label golem and human labels, are untouched. issue is the caller's
// already-fetched read; fetching again would double the GetIssue cost of
// every reconcile pass.
func (s *Syncer) applyPhaseLabel(ctx context.Context, repo db.GitHubRepo, issue github.Issue, phase string) error {
	want := PhaseLabelPrefix + phase
	number := issue.Number

	for _, l := range issue.Labels {
		if l == want || !strings.HasPrefix(l, PhaseLabelPrefix) {
			continue
		}
		if err := s.GH.RemoveLabel(ctx, repo.Owner, repo.Name, number, l); err != nil {
			return fmt.Errorf("remove stale label %q from %s#%d: %w", l, repo.RepoRemote, number, err)
		}
	}
	if issue.HasLabel(want) {
		return nil
	}
	if err := s.GH.AddLabel(ctx, repo.Owner, repo.Name, number, want); err != nil {
		return fmt.Errorf("add label %q to %s#%d: %w", want, repo.RepoRemote, number, err)
	}
	return nil
}

// Decision: linkedIssue loads the ticket and its repo settings, verifying the ticket is
// actually linked to an issue. epicPR admits an unlinked epic child: its
// pull request is the one write it needs (the lane merges it; no draft).
func (s *Syncer) linkedIssue(ticketID string, epicPR bool) (db.Ticket, db.GitHubRepo, error) {
	var ticket db.Ticket
	if err := s.DB.First(&ticket, "id = ?", ticketID).Error; err != nil {
		return ticket, db.GitHubRepo{}, fmt.Errorf("load ticket %s: %w", ticketID, err)
	}
	if ticket.IssueNumber == nil && (!epicPR || ticket.EpicID == nil) {
		return ticket, db.GitHubRepo{}, fmt.Errorf("ticket %s has no linked issue", ticketID)
	}
	var repo db.GitHubRepo
	if err := s.DB.First(&repo, "repo_remote = ?", ticket.RepoRemote).Error; err != nil {
		return ticket, repo, fmt.Errorf("load repo %s: %w", ticket.RepoRemote, err)
	}
	return ticket, repo, nil
}

// Decision: at MaxAttempts the row is left undone and stops being selected:
// parked. LastError is what the settings page shows, and its Retry button is
// the only thing that resets Attempts. A failure to persist the update is
// logged, not swallowed, since dropping it would leave the row retrying with
// no backoff.
func (s *Syncer) recordFailure(row db.GitHubOutbox, cause error) {
	attempts := row.Attempts + 1
	updates := map[string]any{
		"attempts":     attempts,
		"last_error":   cause.Error(),
		"next_attempt": time.Now().Add(Backoff(attempts)),
	}
	if attempts >= MaxAttempts {
		log.Printf("ghsync: parking outbox row %d (ticket %s, kind %s) after %d attempts: %v",
			row.ID, row.TicketID, row.Kind, attempts, cause)
	}
	if err := s.DB.Model(&db.GitHubOutbox{}).Where("id = ?", row.ID).Updates(updates).Error; err != nil {
		log.Printf("ghsync: outbox row %d failed delivery (%v) and the failure could not be recorded: %v",
			row.ID, cause, err)
	}
}

const DefaultTriggerLabel = "golem"

// Decision: lives here rather than in the UI because two callers need the
// same answer (the per-repo settings form and the startup check). A label
// inside the namespace is self-defeating: applyPhaseLabel removes every
// golem:* label it does not want, so the trigger would be stripped on the
// first phase change. Only that exact prefix is rejected: golem,
// golem-adjacent, Golem and team:golem work.
func ValidateTriggerLabel(label string) error {
	if strings.HasPrefix(label, PhaseLabelPrefix) {
		return fmt.Errorf("trigger label %q is inside the %s namespace Golem uses for phase labels, "+
			"so it would be removed from the issue on its first phase change, "+
			"un-enrolling it from its own trigger; choose a label outside that "+
			"namespace (the default is %q)", label, PhaseLabelPrefix, DefaultTriggerLabel)
	}
	return nil
}
