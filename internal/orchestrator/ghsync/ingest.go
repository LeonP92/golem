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

// Decision: cursorOverlap is subtracted from the newest issue timestamp when advancing
// the sync cursor, so clock skew between GitHub and the orchestrator cannot
// skip an issue. The resulting re-reads are harmless: creates are blocked by
// the unique index on (repo_remote, issue_number) and updates are idempotent.
const cursorOverlap = time.Minute

type Syncer struct {
	DB *gorm.DB
	GH github.Client

	// Decision: a function rather than the hub so this package does not
	// depend on the transport and a test can observe the push; every message
	// is best effort, the phase in the database is authoritative.
	NotifyShem func(shemID uint, msgType, ticketID, repoRemote string)
}

func NewSyncer(gdb *gorm.DB, client github.Client) *Syncer {
	return &Syncer{DB: gdb, GH: client}
}

// Decision: GitHub is the source of truth for Title and Description; Phase,
// Branch and BaseBranch are Golem-owned and never overwritten here, except
// that a closed issue moves its ticket to closed.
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

		// Decision: a 304 means nothing GitHub-visible changed, so skipping
		// reconcile is safe for GitHub-side drift and avoids a GetIssue per
		// linked ticket on a quiet repo. The one drift it cannot see is
		// Golem-side: an outbox row that parked after MaxAttempts was never
		// applied, so updated_at never moves and every poll returns 304
		// forever; reconcile is the only thing that can correct it, so it
		// runs anyway when the repo has any parked row, at the cost of one
		// cheap COUNT per 304.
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
			// Decision: one bad issue must not abandon the rest of the page
			// (creates and updates are idempotent), but the cursor must NOT
			// advance past the failure, or the next poll's since would
			// permanently exclude the issue.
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

	// Decision: logged on success too: a pass that finds nothing and one that
	// ingests fifty used to look identical from outside, so an operator could
	// not tell working-but-nothing-matched from not running. Naming the label
	// matters: the most common legitimate zero is that no issue carries it.
	if applied == 0 && failure == nil {
		log.Printf("ghsync: %s: polled, no issues carrying label %q", repo.RepoRemote, repo.Label)
	} else if failure == nil {
		log.Printf("ghsync: %s: polled, %d issue(s) with label %q applied",
			repo.RepoRemote, applied, repo.Label)
	}

	updates := map[string]any{"last_polled_at": now}
	if failure != nil {
		// Decision: surface the stall so an operator can see why a labeled
		// issue never became a ticket. Deliberately skip advancing
		// last_issue_sync and etag: retrying the page is safe (creates
		// blocked by the unique index, updates idempotent) and a fresh ETag
		// could make GitHub answer 304 though the failed issue was never
		// applied.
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

	// Decision: reconciliation runs even on a partial failure: ReconcileRepo
	// never writes last_issue_sync, etag or last_error, so it cannot
	// un-freeze the retry the guard set up, while skipping it would let one
	// bad issue abandon reconciliation of every other ticket. It reads only
	// committed rows, so nothing half-applied is visible. Rides the slow
	// ingest ticker so drift self-heals within one cycle; a parked outbox row
	// is a separate case (see the NotModified branch).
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
			// Decision: Golem does not resurrect issues closed before it saw them.
			return nil
		}
		return s.createTicketFromIssue(ctx, repo, issue)
	}
	if err != nil {
		return fmt.Errorf("look up ticket for issue #%d: %w", issue.Number, err)
	}

	// Decision: bodyHash tracks the CURRENT description and is written
	// everywhere description is written, so the claim predicates can require
	// approved_body_hash = body_hash: approval then means a human approved
	// THIS text, enforced at the point of use whatever the bookkeeping below
	// does. That is what makes the claimed-ticket branch (which leaves
	// intake_approved and a stale approved_body_hash) safe: when a
	// claimed-and-edited ticket returns to the pool by ANY path, body_hash no
	// longer matches and it is unclaimable until re-approved. Guarding
	// requeue and reap individually was the repeated mistake; this is the
	// structural fix. description and bodyHash are computed together from one
	// value so the BodyHash == HashDescription(Description) invariant cannot
	// drift; the description is title+body, which the CLI also stores, so the
	// hash covers the title.
	description := issue.TicketDescription()
	bodyHash := HashDescription(description)
	updates := map[string]any{
		"title":       issue.Title,
		"description": description,
		"issue_url":   issue.HTMLURL,
		"body_hash":   bodyHash,
	}

	if issue.State == "closed" {
		// Decision: Closing wins outright: it does not matter whether the body also
		// changed, and a closed ticket is never claimable regardless of
		// IntakeApproved, so there is nothing to re-gate.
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

	// Decision: whether to re-gate depends on the ticket still being
	// unclaimed, but ticket.AssignedShem was read earlier, so a concurrent
	// claim could land in the window. Checking assigned_shem IS NULL in the
	// same update, inside a transaction with the base field sync, decides
	// atomically on current database state, so a ticket is never both claimed
	// and re-gated back to pending-approval.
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
			// Decision: not yet claimed: the approval was for the old text
			// and nobody has started work on its strength, so pull it back
			// for a human to re-review.
			logMsg = "Issue body changed after approval; a human must re-approve before this ticket can be claimed."
		} else {
			// Decision: already claimed (at the outer read or by a race just
			// now): the assigned shem has the previously-approved text and
			// may be mid-run, so do not yank the ticket; body_hash already
			// makes it unclaimable once it returns to the pool; make the
			// change loudly visible in its own log.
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

// Decision: createTicketFromIssue opens a new ticket for an issue, gated in
// pending-approval. A human releases it to unassigned from the dashboard
// before any shem can claim it through the existing /api/tickets/available
// path.
func (s *Syncer) createTicketFromIssue(ctx context.Context, repo *db.GitHubRepo, issue github.Issue) error {
	// Decision: the default-branch lookup may fail the whole create: falling
	// back to main silently pinned a ticket's BaseBranch after one transient
	// 403, and enqueuePRIfReady takes it verbatim into the pull request (422
	// every attempt, or a pull request into a non-default branch where Closes
	// #N never fires). Returning the error puts the issue through the
	// partial-failure guard: the rest applies, cursor and ETag stay,
	// repo.LastError says why, and the next poll retries. An empty name from
	// a successful call is treated the same way, since guessing has exactly
	// the failure mode being removed.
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
	// Decision: Computed once and hashed from that same value, so the
	// BodyHash == HashDescription(Description) invariant holds by
	// construction here exactly as it does in applyIssue. See
	// HashDescription for why the hash has to cover the title.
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
		// the issue body is authored by anyone who can open an issue here and
		// is interpolated into agent prompts, one of which has shell and repo
		// write access. A human releases the ticket after reading it.
		Phase:       "pending-approval",
		IssueNumber: &number,
		IssueURL:    issue.HTMLURL,
	}
	createErr := s.DB.Create(&ticket).Error
	if createErr != nil && db.IsDuplicateKey(createErr) {
		// Decision: A concurrent pass already created this ticket; its row is the one
		// that counts.
		return nil
	}
	if createErr != nil {
		return fmt.Errorf("create ticket for issue #%d: %w", issue.Number, createErr)
	}
	return nil
}

// Decision: recordRepoError stores a poll failure on the repo row so the dashboard can
// show it. A failure for one repo never stops the others. The write is
// best-effort: if it fails too, the original GitHub error (already returned
// to the caller) is what matters, so this only logs rather than compounding
// the error return.
func (s *Syncer) recordRepoError(repo *db.GitHubRepo, err error) {
	now := time.Now()
	if uerr := s.DB.Model(repo).Updates(map[string]any{
		"last_polled_at": now,
		"last_error":     err.Error(),
	}).Error; uerr != nil {
		log.Printf("ghsync: repo %s: failed to record poll error: %v", repo.RepoRemote, uerr)
	}
}
