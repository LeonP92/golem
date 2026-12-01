package ghsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/config"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
)

func (s *Syncer) MonitorPullRequests(ctx context.Context) {
	var tickets []db.Ticket
	if err := s.DB.Where("pr_number IS NOT NULL AND phase NOT IN ?",
		[]string{"closed", "stopped"}).Find(&tickets).Error; err != nil {
		log.Printf("pr monitor: load tickets: %v", err)
		return
	}
	for _, ticket := range tickets {
		if err := ctx.Err(); err != nil {
			return
		}
		if err := s.monitorPullRequest(ctx, ticket); err != nil {
			log.Printf("pr monitor: ticket %s: %v", ticket.ID, err)
		}
	}
}

func (s *Syncer) monitorPullRequest(ctx context.Context, ticket db.Ticket) error {
	if ticket.EpicID != nil {
		return nil
	}
	var repo db.GitHubRepo
	if err := s.DB.First(&repo, "repo_remote = ?", ticket.RepoRemote).Error; err != nil {
		return fmt.Errorf("load repo %s: %w", ticket.RepoRemote, err)
	}
	status, err := s.GH.GetPullRequest(ctx, repo.Owner, repo.Name, *ticket.PRNumber)
	if err != nil {
		return err
	}

	if status.State == "closed" {
		if status.Merged {
			return s.closeMergedTicket(ticket, status)
		}
		return s.setPhase(ticket, "needs-attention",
			fmt.Sprintf("Pull request #%d was closed without merging. "+
				"Nothing further will happen automatically.", status.Number))
	}

	if ticket.Phase != "ready-for-review" {
		return nil
	}
	if status.Conflicted() {
		base := status.BaseRef
		if base == "" {
			base = ticket.BaseBranch
		}
		return s.needsFixing(ticket, status.HeadSHA, fmt.Sprintf(
			"Pull request #%d no longer merges cleanly into %s.\n\n"+
				"Resolve it in the existing worktree, on the existing branch:\n"+
				"  git merge origin/%s\n"+
				"Fix every conflicted file, keeping both sides' intent, then commit the merge. "+
				"Do not rebase and do not start the ticket over.",
			status.Number, base, base))
	}

	failures, checksErr := s.GH.ListFailedChecks(ctx, repo.Owner, repo.Name, status.HeadSHA)

	if err := s.recordObservation(ticket, status, failures, checksErr); err != nil {
		log.Printf("pr monitor: ticket %s: record observation: %v", ticket.ID, err)
	}

	if len(failures) == 0 {
		if checksErr != nil {
			return fmt.Errorf("list checks for pull request #%d: %w", status.Number, checksErr)
		}
		return nil
	}
	for _, f := range failures {
		if f.NeedsHuman {
			return s.setPhase(ticket, "needs-attention",
				"This pull request needs a person; no commit will clear it.\n\n"+
					describeFailures(status.Number, failures))
		}
	}
	return s.needsFixing(ticket, status.HeadSHA, describeFailures(status.Number, failures))
}

func describeFailures(prNumber int, failures []github.CheckFailure) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d check(s) are failing on pull request #%d.\n\n", len(failures), prNumber)
	for _, f := range failures {
		fmt.Fprintf(&b, "- %s (%s)\n", f.Name, f.Conclusion)
		if f.NeedsHuman {
			fmt.Fprintf(&b, "    Waiting on approval from someone with write access "+
				"— \"Approve and run\" on the checks tab. No commit clears this.\n")
		}
		if sum := strings.TrimSpace(f.Summary); sum != "" {
			fmt.Fprintf(&b, "    %s\n", sum)
		}
		if f.DetailsURL != "" {
			fmt.Fprintf(&b, "    %s\n", f.DetailsURL)
		}
	}
	b.WriteString("\nReproduce each failure locally where you can, fix the cause, and commit " +
		"on the existing branch. Do not start the ticket over, and do not edit CI " +
		"configuration to make a check pass.")
	return b.String()
}

func (s *Syncer) needsFixing(ticket db.Ticket, headSHA, feedback string) error {
	var cfg config.GitHubConfig
	max := cfg.MaxPRFixAttempts()
	if max != config.UnlimitedPRFixAttempts && ticket.PRFixAttempts >= max {
		stuck := ""
		if headSHA != "" && ticket.PRDispatchedSHA == headSHA {
			stuck = " The last attempt produced no new commit, so this is " +
				"probably not something the agent can fix from the repository."
		}
		return s.setPhase(ticket, "needs-attention", fmt.Sprintf(
			"Stopping after %d automatic fix attempt(s) — the limit set by "+
				"GOLEM_PR_FIX_ATTEMPTS.%s The pull request still needs work:\n\n%s",
			ticket.PRFixAttempts, stuck, feedback))
	}

	if headSHA != "" && ticket.PRDispatchedSHA == headSHA {
		return nil
	}

	if ticket.AssignedShem == nil {
		return s.setPhase(ticket, "needs-attention",
			"No shem is assigned, so this cannot be fixed automatically.\n\n"+feedback)
	}

	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase = ?", ticket.ID, "ready-for-review").
			Updates(map[string]any{
				"phase":             "revising",
				"pr_fix_attempts":   ticket.PRFixAttempts + 1,
				"pr_dispatched_sha": headSHA,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		if err := tx.Create(&db.HumanInput{
			TicketID:  ticket.ID,
			Kind:      "feedback",
			Prompt:    feedback,
			CreatedAt: time.Now(),
		}).Error; err != nil {
			return err
		}
		return appendLog(tx, ticket.ID, "HUMAN_FEEDBACK", "orchestrator", "developer", feedback)
	}); err != nil {
		return err
	}

	if s.NotifyShem != nil {
		s.NotifyShem(*ticket.AssignedShem, "ticket_revise", ticket.ID, ticket.RepoRemote)
	}
	return nil
}

func observation(status github.PullRequestStatus, failures []github.CheckFailure, checksErr error) string {
	checksErrPartial := checksErr != nil && len(failures) > 0
	switch {
	case checksErr != nil && len(failures) == 0:
		return fmt.Sprintf("Pull request #%d: checks could not be read (%s). "+
			"Grant the GitHub token Actions: Read (or Checks: Read).",
			status.Number, condenseAPIError(checksErr))
	case status.Conflicted():
		return fmt.Sprintf("Pull request #%d: conflicts with %s.", status.Number, status.BaseRef)
	case len(failures) == 0:
		return fmt.Sprintf("Pull request #%d: all checks passing, merges cleanly.", status.Number)
	case checksErrPartial:
		names := failureNames(failures)
		return fmt.Sprintf("Pull request #%d: %d check(s) failing (%s); some checks could not be read.",
			status.Number, len(failures), strings.Join(names, ", "))
	default:
		return fmt.Sprintf("Pull request #%d: %d check(s) failing (%s).",
			status.Number, len(failures), strings.Join(failureNames(failures), ", "))
	}
}

func failureNames(failures []github.CheckFailure) []string {
	names := make([]string, 0, len(failures))
	for _, f := range failures {
		names = append(names, f.Name)
	}
	return names
}

func (s *Syncer) recordObservation(ticket db.Ticket, status github.PullRequestStatus, failures []github.CheckFailure, checksErr error) error {
	seen := observation(status, failures, checksErr)
	if seen == ticket.PRLastState {
		return nil
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&db.Ticket{}).Where("id = ?", ticket.ID).
			Update("pr_last_state", seen).Error; err != nil {
			return err
		}
		return appendLog(tx, ticket.ID, "STATUS", "orchestrator", "", seen)
	})
}

func (s *Syncer) closeMergedTicket(ticket db.Ticket, status github.PullRequestStatus) error {
	return s.closeTicket(ticket, fmt.Sprintf("Pull request #%d was merged.", status.Number))
}

func (s *Syncer) closeTicket(ticket db.Ticket, message string) error {
	if err := s.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase <> ?", ticket.ID, "closed").
			Update("phase", "closed")
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errAlreadyClosed
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", ticket.ID).Error; err != nil {
			return err
		}
		if err := appendLog(tx, ticket.ID, "STATUS", "orchestrator", "", message); err != nil {
			return err
		}
		if fresh.IssueNumber == nil {
			return nil
		}
		return Enqueue(tx, db.GitHubOutbox{
			TicketID:       ticket.ID,
			Kind:           KindClose,
			Payload:        "{}",
			IdempotencyKey: CloseKey(ticket.ID),
		})
	}); err != nil {
		if errors.Is(err, errAlreadyClosed) {
			return nil
		}
		return err
	}

	s.DB.Where("ticket_id = ? AND resolved_at IS NULL", ticket.ID).Delete(&db.HumanInput{})
	if ticket.AssignedShem != nil && s.NotifyShem != nil {
		s.NotifyShem(*ticket.AssignedShem, "ticket_closed", ticket.ID, ticket.RepoRemote)
	}
	return nil
}

func (s *Syncer) setPhase(ticket db.Ticket, phase, message string) error {
	if ticket.Phase == phase {
		return nil
	}
	return s.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase = ?", ticket.ID, ticket.Phase).
			Updates(db.PhaseUpdates(phase))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil
		}
		if err := appendLog(tx, ticket.ID, "STATUS", "orchestrator", "", message); err != nil {
			return err
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", ticket.ID).Error; err != nil {
			return err
		}
		return EnqueuePhaseLabel(tx, fresh, phase)
	})
}

func EnqueuePhaseLabel(tx *gorm.DB, ticket db.Ticket, phase string) error {
	if ticket.IssueNumber == nil {
		return nil
	}
	payload, err := json.Marshal(LabelPayload{Phase: phase})
	if err != nil {
		return fmt.Errorf("marshal label payload: %w", err)
	}
	seq := ticket.LabelSeq
	if ticket.LabelPhase != phase {
		seq++
	}
	if err := Enqueue(tx, db.GitHubOutbox{
		TicketID:       ticket.ID,
		Kind:           KindLabel,
		Payload:        string(payload),
		IdempotencyKey: LabelKey(ticket.ID, phase, seq),
	}); err != nil {
		return fmt.Errorf("enqueue label: %w", err)
	}
	if ticket.LabelPhase != phase {
		if err := tx.Model(&db.Ticket{}).Where("id = ?", ticket.ID).
			Updates(map[string]any{"label_phase": phase, "label_seq": seq}).Error; err != nil {
			return fmt.Errorf("record label transition for ticket %s: %w", ticket.ID, err)
		}
	}
	return nil
}

var apiStatusRe = regexp.MustCompile(`\b([45]\d{2}) ([^\[\n]+)`)

func condenseAPIError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if m := apiStatusRe.FindStringSubmatch(msg); m != nil {
		return strings.TrimSpace(m[1] + " " + m[2])
	}
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	return strings.TrimSpace(msg)
}

var errAlreadyClosed = errors.New("ticket already closed")
