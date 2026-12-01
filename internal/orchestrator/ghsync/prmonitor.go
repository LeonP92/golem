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

// Decision: reaching ready-for-review used to be where Golem stopped, with CI
// going red or the base moving unseen. The work goes through the EXISTING
// revise path: a failing check is the same as a human request-changes,
// feedback on pushed work, so the shem needs nothing new. Runs on the drain
// ticker, not ingest's: here a slow answer is a pull request sitting red with
// nobody told, and the calls are per ticket.
func (s *Syncer) MonitorPullRequests(ctx context.Context) {
	var tickets []db.Ticket
	// Decision: phase != closed rather than == ready-for-review: a pull
	// request closing mid-revision must still end the watch; only check and
	// conflict handling is limited to ready-for-review. stopped is excluded
	// too: dispatching a fix onto a human-interrupted ticket would overrule
	// them.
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
	// Decision: epic children have no pull requests of their own: the shem
	// merges into the run's target ref directly (epics.GateIntegration); a
	// child still carrying a pr_number predates that flow and is a human's to
	// finish.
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

	// Decision: a merge is the work landing, a close without a merge is a
	// person rejecting it; calling the second closed would record abandoned
	// work as delivered.
	if status.State == "closed" {
		if status.Merged {
			return s.closeMergedTicket(ticket, status)
		}
		return s.setPhase(ticket, "needs-attention",
			fmt.Sprintf("Pull request #%d was closed without merging. "+
				"Nothing further will happen automatically.", status.Number))
	}

	// Decision: anything other than ready-for-review means the shem is
	// already working; the checks readable still describe the head it started
	// from, so acting would spend an attempt on a fix still being written.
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

	// Decision: checksErr is carried, not returned: an unreadable check list
	// is something to REPORT; returning meant nothing was recorded, so a
	// token without Checks:Read made the monitor silent.
	failures, checksErr := s.GH.ListFailedChecks(ctx, repo.Owner, repo.Name, status.HeadSHA)

	// Decision: record only when it differs from last time: without it a
	// healthy pull request produced no activity, so watching-all-fine and
	// not-running looked the same.
	if err := s.recordObservation(ticket, status, failures, checksErr); err != nil {
		log.Printf("pr monitor: ticket %s: record observation: %v", ticket.ID, err)
	}

	// Decision: a partial view is not a clean one: empty means nothing
	// visible, not nothing wrong, so it must not be promoted to green nor
	// dispatch the agent at a permission no commit can grant. Visible
	// failures are still acted on, since the deployed token reads commit
	// statuses while refused check runs.
	if len(failures) == 0 {
		if checksErr != nil {
			return fmt.Errorf("list checks for pull request #%d: %w", status.Number, checksErr)
		}
		return nil
	}
	// Decision: a check no commit can clear stops the ticket outright: each
	// attempt would push a change that cannot affect the outcome, reaching
	// the cap having achieved only noise. The whole set is reported so the
	// person clearing it sees the fixable failures too.
	for _, f := range failures {
		if f.NeedsHuman {
			return s.setPhase(ticket, "needs-attention",
				"This pull request needs a person; no commit will clear it.\n\n"+
					describeFailures(status.Number, failures))
		}
	}
	return s.needsFixing(ticket, status.HeadSHA, describeFailures(status.Number, failures))
}

// Decision: the agent's only account of what went wrong: each check's name,
// conclusion, own summary where it has one, and the URL a human would open.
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
	// Decision: the cap is checked FIRST, ahead of the same-commit guard: in
	// the reverse order, a ticket whose agents made no commits hit the cap,
	// the guard then returned early on every pass, and the ticket sat polled
	// and silent with its budget spent. The guard preventing wasted work must
	// not prevent the ticket admitting defeat.
	var cfg config.GitHubConfig
	max := cfg.MaxPRFixAttempts()
	if max != config.UnlimitedPRFixAttempts && ticket.PRFixAttempts >= max {
		stuck := ""
		if headSHA != "" && ticket.PRDispatchedSHA == headSHA {
			// Decision: Every attempt ran and the commit never changed, so the agent
			// produced nothing. That is the signal worth surfacing: the
			// failure is not one it can reach from the code.
			stuck = " The last attempt produced no new commit, so this is " +
				"probably not something the agent can fix from the repository."
		}
		return s.setPhase(ticket, "needs-attention", fmt.Sprintf(
			"Stopping after %d automatic fix attempt(s) — the limit set by "+
				"GOLEM_PR_FIX_ATTEMPTS.%s The pull request still needs work:\n\n%s",
			ticket.PRFixAttempts, stuck, feedback))
	}

	// Decision: already dispatched for this exact commit: the shem is still
	// working or CI has not re-run, so the reported failure is the one being
	// fixed; spending another attempt burns the budget on work in flight.
	if headSHA != "" && ticket.PRDispatchedSHA == headSHA {
		return nil
	}

	// Decision: nothing owns an unassigned ticket, so moving it to revising
	// strands it: the poll loop offers only AVAILABLE tickets and
	// resumableTickets excludes revising.
	if ticket.AssignedShem == nil {
		return s.setPhase(ticket, "needs-attention",
			"No shem is assigned, so this cannot be fixed automatically.\n\n"+feedback)
	}

	// Decision: phase change, attempt count, feedback and log entry commit
	// together: feedback without the phase change is an instruction nobody
	// acts on, and a phase change without the count is an attempt that does
	// not count against the cap, which lets the loop back in.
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
			// Decision: Something moved the ticket between the read and here — a
			// human requesting changes, a requeue. Theirs wins.
			return nil
		}
		// Decision: the HumanInput row is what the shem reads
		// (consumeFeedback fetches kind=feedback, not the log); the log entry
		// is for the operator's feed; two consumers, both needed.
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

	// Decision: Wake the shem AFTER the transaction commits, so it cannot look for
	// work that is not visible yet. Best effort: if the push fails the
	// ticket is still correctly in revising, and the shem finds it when it
	// next reconnects.
	if s.NotifyShem != nil {
		s.NotifyShem(*ticket.AssignedShem, "ticket_revise", ticket.ID, ticket.RepoRemote)
	}
	return nil
}

// Decision: observation renders what the monitor saw into a line for the activity log.
// The same text is the change-detection fingerprint, so the two can never
// disagree about whether something changed.
func observation(status github.PullRequestStatus, failures []github.CheckFailure, checksErr error) string {
	checksErrPartial := checksErr != nil && len(failures) > 0
	switch {
	case checksErr != nil && len(failures) == 0:
		// Decision: named so the operator can act: the common cause is a
		// fine-grained token without Checks:Read, and the raw API error never
		// names the permission.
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

// Decision: compare against a stored fingerprint rather than the previous log
// entry: reading back the last entry would depend on nothing else ever
// writing one, and the phase transitions write their own.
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

// Decision: does everything closing by hand does: setPhase alone only wrote
// the phase and a log row, which looked right, but api.actionClose also
// closes the linked GitHub issue, clears unanswered inputs and tells the shem
// to remove the worktree and branch; skipping those leaked them with nothing
// on screen to suggest it.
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
		// Decision: Re-read inside the transaction rather than trusting the snapshot
		// this pass started from, the same rule the api close path follows.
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

	// Decision: Outside the transaction, as the api path does: neither is part of the
	// close being durable, and a failure in either must not roll it back.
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
		// Decision: The label follows the phase. Without this a ticket the monitor
		// parked read needs-attention in Golem while the issue still
		// carried the label of the phase before it.
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", ticket.ID).Error; err != nil {
			return err
		}
		return EnqueuePhaseLabel(tx, fresh, phase)
	})
}

// Decision: the key carries a transition ordinal, advanced only when the
// phase last queued differs from this one: entering a new phase must reach
// GitHub, the same transition arriving twice must stay a no-op. ticket must
// be the row re-read inside tx after the phase write. Exported here so the
// monitor and human actions queue labels the same way.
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

// Decision: go-github errors read <what we were doing>: GET <url>: 403
// Resource not accessible...; only the tail is worth showing, since the URL
// and commit SHA are most of the length.
var apiStatusRe = regexp.MustCompile(`\b([45]\d{2}) ([^\[\n]+)`)

// Decision: anything unrecognised is returned as its first line rather than
// dropped: an error whose shape we did not anticipate is the one worth
// reading.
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
