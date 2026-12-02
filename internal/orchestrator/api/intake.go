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

// Decision: actionStart is the ONLY writer of intake_approved and
// approved_body_hash; claimability is enforced against those columns, not
// phase.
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

	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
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
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		approvedHash := ghsync.HashDescription(fresh.Description)

		// Decision: approval is bound to the text the operator was SHOWN
		// (reviewedBodyHash), not to whatever is current at click time; an
		// ingest landing in between must not be certified unreviewed.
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

var errStaleReview = errors.New("ticket body changed since it was reviewed")
