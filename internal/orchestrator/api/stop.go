package api

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"gorm.io/gorm"
)

const PhaseStopped = "stopped"

var (
	errNotStoppable = errors.New("ticket cannot be stopped from this phase")
	errNotStopped   = errors.New("ticket is not stopped")
)

func (h *Handlers) actionStop(w http.ResponseWriter, r *http.Request, id string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "ticket not found", http.StatusNotFound)
		return
	}

	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase NOT IN ?", id,
				[]string{PhaseStopped, "closed", "pending-approval"}).
			Updates(map[string]any{
				"phase":                 PhaseStopped,
				"attention_token":       "",
				"attention_lease_until": nil,
				"attention_eligible":    false,
				"stopped_from_phase":    ticket.Phase,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotStoppable
		}
		return appendLogTx(tx, id, "STATUS", "human", "",
			fmt.Sprintf("Stopped by a human during %s. It will not be picked up again "+
				"until someone starts it.", ticket.Phase))
	})
	if errors.Is(txErr, errNotStoppable) {
		http.Error(w, "ticket cannot be stopped from this phase", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if ticket.AssignedShem != nil && h.Hub != nil {
		h.Hub.Push(*ticket.AssignedShem, ws.WSMessage{ //nolint:errcheck
			Type: "ticket_stop", TicketID: &id, Repo: ticket.RepoRemote,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) actionResume(w http.ResponseWriter, r *http.Request, id string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "ticket not found", http.StatusNotFound)
		return
	}
	back := ticket.StoppedFromPhase
	if back == "" {
		back = "unassigned"
	}

	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase = ?", id, PhaseStopped).
			Updates(map[string]any{"phase": back, "stopped_from_phase": ""})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotStopped
		}
		return appendLogTx(tx, id, "STATUS", "human", "",
			fmt.Sprintf("Started again by a human; continuing from %s.", back))
	})
	if errors.Is(txErr, errNotStopped) {
		http.Error(w, "ticket is not stopped", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func appendLogTx(tx *gorm.DB, ticketID, entryType, fromRole, toRole, message string) error {
	var maxSeq struct{ Max *uint }
	tx.Model(&db.LogEntry{}).Select("MAX(sequence_num) as max").
		Where("ticket_id = ?", ticketID).Scan(&maxSeq)
	var next uint = 1
	if maxSeq.Max != nil {
		next = *maxSeq.Max + 1
	}
	return tx.Create(&db.LogEntry{
		TicketID: ticketID, SequenceNum: next, EntryType: entryType,
		FromRole: fromRole, ToRole: toRole, Message: message, CreatedAt: time.Now(),
	}).Error
}
