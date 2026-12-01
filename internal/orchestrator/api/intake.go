package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"gorm.io/gorm"
)

// Decision: the intake approval gate is split out of human.go because it is a
// security boundary, not workflow bookkeeping: everything needed to reason
// about what approved means is in this file.

// Decision: actionStart is the ONLY writer of intake_approved and
// approved_body_hash. Claimability is enforced against those columns, not
// phase, since other handlers legitimately move a ticket through phases. The
// guard is provenance-based (issue_number set, intake_approved false, not
// closed, not claimed) so a ticket that leaves pending-approval by another
// route stays unclaimable yet recoverable; under a phase-only guard one
// misclick of Close or Re-queue bricked it, because re-ingesting is blocked
// by the unique (repo_remote, issue_number) index. A closed ticket is
// excluded: reopening is a separate action. assigned_shem IS NULL is required
// so a claimed-but-unapproved ticket cannot be double-claimed.
func (h *Handlers) actionStart(w http.ResponseWriter, r *http.Request, id, reviewedBodyHash string, raw map[string]string, backend string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "ticket not found", http.StatusNotFound)
		return
	}

	cols, ok := h.selectionColumns(w, ticket, raw, backend, false, nil)
	if !ok {
		return
	}

	// Decision: the release transition and its GitHub label write commit
	// together, so a release is never recorded without its follow-up queued.
	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		// Decision: assigned_shem IS NULL: a claimed ticket has nothing for
		// start to do, and un-claiming is requeue's job (which also pushes
		// ticket_requeued to the running shem); start must not perform
		// requeue's job under a different name. One statement, so a refusal
		// or stale-hash rollback writes no selections either.
		updates := map[string]any{"phase": "unassigned", "intake_approved": true}
		for k, v := range cols {
			updates[k] = v
		}
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND issue_number IS NOT NULL AND intake_approved = false "+
				"AND phase != 'closed' AND assigned_shem IS NULL", id).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotStartable
		}
		// Decision: reload inside the transaction, after its own write, and
		// hash THAT Description: a plain pre-transaction read takes no lock,
		// so a ghsync.applyIssue commit in the gap stamped approved_body_hash
		// = H(old) while body_hash moved to H(new), failing closed with no
		// in-product recovery. This deliberately does NOT write body_hash and
		// must never be tidied up to: body_hash is ghsync's alone, the record
		// of what the live issue says; stamping both from one read would make
		// the ticket claimable by construction regardless of edits. Writing
		// only approved_body_hash keeps approval able to certify only text
		// that ingest already hashed.
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		// Decision: approvedHash binds the approval to the exact description
		// on the ticket now; ghsync.applyIssue re-gates if a later poll finds
		// the live issue no longer hashes to it, for any unclaimed ticket.
		// Description is the COMPOSED text (github.Issue.TicketDescription),
		// the same bytes ghsync hashes; the title is included because it is
		// interpolated into agent prompts, so a hash skipping it would let an
		// edited title through unread.
		approvedHash := ghsync.HashDescription(fresh.Description)

		// Decision: reviewedBodyHash binds the approval to the text the
		// operator was SHOWN: the window between page render and click is
		// however long a human spends reading, and an ingest pass landing in
		// it would otherwise be certified unreviewed. Both comparisons are
		// required: reviewedBodyHash == fresh.BodyHash is the check;
		// approvedHash == fresh.BodyHash also refuses a row whose description
		// and body_hash disagree (ghsync's invariant broken), which would
		// otherwise return a silent 204 and strand the ticket. The check is
		// deliberately after the UPDATE: the row is held against concurrent
		// writers only once this transaction has written it. Refusing rolls
		// everything back, including the outbox row.
		if reviewedBodyHash != fresh.BodyHash || approvedHash != fresh.BodyHash {
			return errStaleReview
		}

		if err := tx.Model(&db.Ticket{}).Where("id = ?", id).
			Update("approved_body_hash", approvedHash).Error; err != nil {
			return fmt.Errorf("record approved body hash for ticket %s: %w", id, err)
		}
		fresh.ApprovedBodyHash = approvedHash
		return enqueueGitHubPhase(tx, fresh, "unassigned", h.BaseURL)
	})
	if errors.Is(txErr, errStaleReview) {
		http.Error(w, "the GitHub issue changed since this page was loaded; "+
			"reload the ticket and read the new description before approving it", http.StatusConflict)
		return
	}
	if errors.Is(txErr, errNotStartable) {
		http.Error(w, "ticket is already approved, already claimed, not linked to a GitHub issue, or closed", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := h.appendLog(id, "STATUS", "human", "", "Approved and released for execution"); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	h.Hub.Broadcast(ticket.RepoRemote, ws.WSMessage{
		Type:     "ticket_available",
		TicketID: strPtr(id),
		Repo:     ticket.RepoRemote,
	})
	w.WriteHeader(http.StatusNoContent)
}

var errNotStartable = errors.New("ticket is not startable")

// Decision: the description the operator approved is no longer the ticket's:
// an ingest pass committed an edit between render and approval. Recovery is a
// reload; nothing is written.
var errStaleReview = errors.New("ticket body changed since it was reviewed")
