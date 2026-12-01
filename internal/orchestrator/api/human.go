package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"github.com/leonp92/golem/internal/orchestrator/rbac"
	"github.com/leonp92/golem/internal/orchestrator/sse"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"gorm.io/gorm"
)

func (h *Handlers) RegisterHumanRoutes(mux *http.ServeMux) {
	// Decision: Shem-facing: CRUD for human inputs (API key auth, scoped to the
	// calling shem's own ticket — see writeTicketOwnership).
	mux.Handle("POST /api/tickets/{id}/human-inputs",
		auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.createHumanInput)))
	mux.Handle("GET /api/tickets/{id}/human-inputs",
		auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.listHumanInputs)))
	mux.Handle("PATCH /api/tickets/{id}/human-inputs/{inputID}",
		auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.resolveHumanInput)))

	// Decision: RequireCSRF sits inside RequireSession because it reads the
	// expected token from the context RequireSession populates. Without it,
	// injected markup can make the operator's browser POST here (same origin,
	// so SameSite=Lax does not help) and start is the sole writer of
	// intake_approved.
	mux.Handle("POST /api/tickets/{id}/actions",
		auth.RequireSession(h.DB)(auth.RequireCSRF(rbac.Require(rbac.PermTicketManage)(http.HandlerFunc(h.ticketAction)))))
}

// Decision: caps the in-memory portion of a multipart submission; the
// dashboard only sends urlencoded bodies and multipart is for hand-written
// clients.
const maxActionFormBytes = 1 << 20

// Decision: every parameter is read from the request BODY only; nothing is
// taken from the URL query string (see the r.PostForm comment below). Also
// accepts application/x-www-form-urlencoded.
func (h *Handlers) ticketAction(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}

	var body struct {
		Action   string `json:"action"`
		Feedback string `json:"feedback"`
		InputID  uint   `json:"input_id"`
		Response string `json:"response"`
		// Decision: the ticket's body_hash as it was when the page carrying
		// the control was rendered, i.e. the fingerprint of the description
		// the operator read; only start uses it.
		ReviewedBodyHash string            `json:"reviewed_body_hash"`
		Models           map[string]string `json:"models"`
		Backend          string            `json:"backend"`
		// Decision: a pointer so an absent value is refused rather than read
		// as turning approvals off.
		ManualApproval *bool `json:"manual_approval"`
	}

	ct := r.Header.Get("Content-Type")
	isURLEncoded := strings.HasPrefix(ct, "application/x-www-form-urlencoded")
	isMultipart := strings.HasPrefix(ct, "multipart/form-data")
	if isURLEncoded || isMultipart {
		// Decision: ParseForm alone does not read a multipart body into
		// PostForm, so dispatch on the content type rather than relying on
		// r.FormValue, which would re-introduce the query-string merge.
		var parseErr error
		if isMultipart {
			parseErr = r.ParseMultipartForm(maxActionFormBytes)
		} else {
			parseErr = r.ParseForm()
		}
		if parseErr != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		// Decision: r.PostForm, not r.FormValue: ParseForm merges the URL
		// query into r.Form, so an action supplied entirely in the query
		// string of an empty POST would be accepted. That is how an injected
		// <form action=...?action=start> works, since DOMPurify strips name=
		// from inputs; the dashboard's own controls put every parameter in
		// the body.
		body.Action = r.PostForm.Get("action")
		body.Feedback = r.PostForm.Get("feedback")
		body.Response = r.PostForm.Get("response")
		body.ReviewedBodyHash = r.PostForm.Get("reviewed_body_hash")
		if idStr := r.PostForm.Get("input_id"); idStr != "" {
			id64, _ := strconv.ParseUint(idStr, 10, 64)
			body.InputID = uint(id64)
		}
		body.Models, body.Backend = models.FromValues(r.PostForm)
		if v := r.PostForm.Get("manual_approval"); v == "true" || v == "false" {
			b := v == "true"
			body.ManualApproval = &b
		}
	} else {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Action == "" {
			http.Error(w, "action is required", http.StatusBadRequest)
			return
		}
	}

	if body.Action == "" {
		http.Error(w, "action is required", http.StatusBadRequest)
		return
	}

	switch body.Action {
	case "approve":
		h.actionApprove(w, r, id)
	case "requeue":
		h.actionRequeue(w, r, id, body.Feedback, body.Models, body.Backend)
	case "retry-current-step":
		h.actionRetryCurrentStep(w, r, id, body.Feedback, body.Models, body.Backend)
	case "close":
		h.actionClose(w, r, id)
	case "needs-attention":
		h.actionNeedsAttention(w, r, id)
	case "stop":
		h.actionStop(w, r, id)
	case "resume":
		h.actionResume(w, r, id)
	case "request-changes":
		if body.Feedback == "" {
			http.Error(w, "feedback is required for request-changes", http.StatusBadRequest)
			return
		}
		h.actionRequestChanges(w, r, id, body.Feedback, body.Models, body.Backend)
	case "set-approval-mode":
		if body.ManualApproval == nil {
			http.Error(w, "manual_approval (true or false) is required for set-approval-mode", http.StatusBadRequest)
			return
		}
		h.actionSetApprovalMode(w, r, id, *body.ManualApproval)
	case "set-models":
		h.actionSetModels(w, r, id, body.Models, body.Backend)
	case "answer":
		if body.InputID == 0 || body.Response == "" {
			http.Error(w, "input_id and response are required for answer", http.StatusBadRequest)
			return
		}
		h.actionAnswer(w, r, id, body.InputID, body.Response)
	case "start":
		// Decision: an absent hash is not no opinion: it is the shape a page
		// cached from before this check produces, and the shape a caller
		// wanting to skip the check would use, so it is refused.
		if body.ReviewedBodyHash == "" {
			http.Error(w, "reviewed_body_hash is required for start; "+
				"reload the ticket page and read the description again", http.StatusBadRequest)
			return
		}
		h.actionStart(w, r, id, body.ReviewedBodyHash, body.Models, body.Backend)
	default:
		http.Error(w, "unknown action: "+body.Action, http.StatusBadRequest)
	}
}

func (h *Handlers) actionApprove(w http.ResponseWriter, r *http.Request, id string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	nextPhase, ok := nextApprovalPhase(ticket.Phase)
	if !ok {
		http.Error(w, "ticket phase does not accept approval", http.StatusBadRequest)
		return
	}

	var hi db.HumanInput
	if err := h.DB.
		Where("ticket_id = ? AND kind = 'approval' AND resolved_at IS NULL", id).
		Order("created_at asc").
		First(&hi).Error; err != nil {
		http.Error(w, "no pending approval found", http.StatusNotFound)
		return
	}

	now := time.Now()
	result := h.DB.Model(&db.HumanInput{}).
		Where("id = ? AND resolved_at IS NULL", hi.ID).
		Updates(map[string]any{"response": "approved", "resolved_at": now})
	if result.Error != nil || result.RowsAffected == 0 {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	// Decision: the phase change and its GitHub label write commit together
	// like every other transition; a bare Update queued nothing, so a linked
	// ticket kept a stale golem:* label until a reconcile, which is skipped
	// on a 304.
	if err := h.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&db.Ticket{}).Where("id = ?", id).
			Update("phase", nextPhase).Error; err != nil {
			return err
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		return enqueueGitHubPhase(tx, fresh, nextPhase, h.BaseURL)
	}); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := h.appendLog(id, "ANSWER", "human", "", "Approved: "+hi.Prompt); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if ticket.AssignedShem != nil {
		h.Hub.Push(*ticket.AssignedShem, ws.WSMessage{ //nolint:errcheck
			Type:     "human_input_resolved",
			TicketID: strPtr(id),
			InputID:  &hi.ID,
			Response: "approved",
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) actionRequeue(w http.ResponseWriter, r *http.Request, id string, feedback string, raw map[string]string, backend string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "ticket not found", http.StatusNotFound)
		return
	}

	// Decision: pending-approval is deliberately excluded: requeue is a
	// generic unstick action for a ticket a shem has touched, not a
	// substitute for the human review start performs on a never-run,
	// externally-sourced ticket. The phase change and its label write commit
	// together. The submitted default replaces the stored set, so merge is
	// false.
	cols, ok := h.selectionColumns(w, ticket, raw, backend, false, nil)
	if !ok {
		return
	}
	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{
			"phase":            "unassigned",
			"assigned_shem":    nil,
			"checkpoint_phase": nil,
			"checkpoint_sha":   nil,
			"retry_phase":      "",
		}
		maps.Copy(updates, resetAttention())
		for k, v := range cols {
			updates[k] = v
		}
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase NOT IN ('unassigned', 'pending-approval', 'closed')", id).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotRequeueable
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		return enqueueGitHubPhase(tx, fresh, "unassigned", h.BaseURL)
	})
	if errors.Is(txErr, errNotRequeueable) {
		http.Error(w, "ticket is unassigned, closed, or awaiting intake approval", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	h.DB.Where("ticket_id = ? AND resolved_at IS NULL", id).Delete(&db.HumanInput{})

	if feedback != "" {
		if err := h.appendLog(id, "HUMAN_FEEDBACK", "human", "", feedback); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
	}

	if ticket.AssignedShem != nil {
		h.Hub.Push(*ticket.AssignedShem, ws.WSMessage{ //nolint:errcheck
			Type:     "ticket_requeued",
			TicketID: strPtr(id),
			Repo:     ticket.RepoRemote,
		})
	}

	h.Hub.Broadcast(ticket.RepoRemote, ws.WSMessage{
		Type:     "ticket_available",
		TicketID: strPtr(id),
		Repo:     ticket.RepoRemote,
	})
	w.WriteHeader(http.StatusNoContent)
}

// Decision: unlike requeue, this must have a recoverable SHA so another shem
// can reconstruct the same branch state.
func (h *Handlers) actionRetryCurrentStep(w http.ResponseWriter, r *http.Request, id, feedback string, raw map[string]string, backend string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "ticket not found", http.StatusNotFound)
		return
	}
	phase := retryPhaseForTicket(ticket)
	if ticket.Phase == "unassigned" {
		http.Error(w, "ticket is already queued and waiting for a shem; nothing to retry", http.StatusConflict)
		return
	}
	if ticket.Phase == "needs-attention" && (ticket.CheckpointSHA == nil || strings.TrimSpace(*ticket.CheckpointSHA) == "") {
		// Decision: Nothing was saved, so the current step is the first one: a requeue is the same restart.
		h.actionRequeue(w, r, id, feedback, raw, backend)
		return
	}
	if ticket.Phase != "needs-attention" || phase == "" || ticket.CheckpointPhase == nil || strings.TrimSpace(*ticket.CheckpointPhase) == "" || ticket.CheckpointSHA == nil || strings.TrimSpace(*ticket.CheckpointSHA) == "" {
		http.Error(w, "ticket has no saved checkpoint for a current-step retry; use requeue instead", http.StatusConflict)
		return
	}
	cols, ok := h.selectionColumns(w, ticket, raw, backend, false, nil)
	if !ok {
		return
	}
	var assigned *uint
	if err := h.DB.Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{"phase": "unassigned", "assigned_shem": nil, "retry_phase": phase}
		maps.Copy(updates, resetAttention())
		for k, v := range cols {
			updates[k] = v
		}
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase = 'needs-attention' AND retry_phase = ? AND checkpoint_sha = ?", id, ticket.RetryPhase, *ticket.CheckpointSHA).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotRetryable
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		assigned = ticket.AssignedShem
		if err := tx.Where("ticket_id = ? AND resolved_at IS NULL", id).Delete(&db.HumanInput{}).Error; err != nil {
			return err
		}
		if err := appendLogTx(tx, id, "STATUS", "human", "", "Retrying from saved checkpoint at phase "+phase); err != nil {
			return err
		}
		if feedback != "" {
			if err := tx.Create(&db.HumanInput{TicketID: id, Kind: "feedback", Prompt: feedback, CreatedAt: time.Now()}).Error; err != nil {
				return err
			}
			if err := appendLogTx(tx, id, "HUMAN_FEEDBACK", "human", "developer", feedback); err != nil {
				return err
			}
		}
		return enqueueGitHubPhase(tx, fresh, "unassigned", h.BaseURL)
	}); err != nil {
		if errors.Is(err, errNotRetryable) {
			http.Error(w, "ticket changed; refresh and try again", http.StatusConflict)
		} else {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
		return
	}
	if assigned != nil {
		h.Hub.Push(*assigned, ws.WSMessage{Type: "ticket_requeued", TicketID: strPtr(id), Repo: ticket.RepoRemote}) //nolint:errcheck
	}
	h.Hub.Broadcast(ticket.RepoRemote, ws.WSMessage{Type: "ticket_available", TicketID: strPtr(id), Repo: ticket.RepoRemote})
	w.WriteHeader(http.StatusNoContent)
}

var errNotRetryable = errors.New("ticket is not retryable")

func retryWorkerPhase(phase string) string {
	switch phase {
	case "brainstorm", "plan", "implement", "revising":
		return phase
	case "claimed", "in-progress":
		return "brainstorm"
	case "review", "ready-for-review":
		return "implement"
	default:
		return ""
	}
}

func retryPhaseForTicket(ticket db.Ticket) string {
	if phase := retryWorkerPhase(ticket.RetryPhase); phase != "" {
		return phase
	}
	// Decision: Older needs-attention tickets predate RetryPhase. Their latest saved
	// checkpoint identifies the next step; a failed work/review gate at the
	// attention phase itself retries implementation against the saved head.
	if ticket.CheckpointPhase != nil {
		switch *ticket.CheckpointPhase {
		case "brainstorm":
			return "plan"
		case "plan":
			return "implement"
		case "revising":
			return "revising"
		}
	}
	return "implement"
}

func (h *Handlers) actionClose(w http.ResponseWriter, r *http.Request, id string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "ticket not found", http.StatusNotFound)
		return
	}

	// Decision: the close and its GitHub close-issue write commit together so
	// a close is never recorded without its follow-up queued. The
	// issue-linkage decision is made from a row re-read inside this
	// transaction, not from the earlier snapshot, which is the pattern that
	// produced the stale-snapshot defect.
	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		_, err := closeTicketTx(tx, id)
		return err
	})
	if errors.Is(txErr, errAlreadyClosed) {
		http.Error(w, "ticket already closed", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if ticket.AssignedShem != nil {
		h.Hub.Push(*ticket.AssignedShem, ws.WSMessage{ //nolint:errcheck
			Type:     "ticket_closed",
			TicketID: &id,
			Repo:     ticket.RepoRemote,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

func closeTicketTx(tx *gorm.DB, id string) (db.Ticket, error) {
	var fresh db.Ticket
	result := tx.Model(&db.Ticket{}).
		Where("id = ? AND phase != 'closed'", id).
		Update("phase", "closed")
	if result.Error != nil {
		return fresh, result.Error
	}
	if result.RowsAffected == 0 {
		return fresh, errAlreadyClosed
	}
	if err := tx.Where("ticket_id = ? AND resolved_at IS NULL", id).Delete(&db.HumanInput{}).Error; err != nil {
		return fresh, err
	}
	if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
		return fresh, fmt.Errorf("reload ticket %s: %w", id, err)
	}
	if fresh.IssueNumber == nil {
		return fresh, nil
	}
	if err := ghsync.Enqueue(tx, db.GitHubOutbox{
		TicketID:       id,
		Kind:           ghsync.KindClose,
		Payload:        "{}",
		IdempotencyKey: ghsync.CloseKey(id),
	}); err != nil {
		return fresh, fmt.Errorf("enqueue close: %w", err)
	}
	return fresh, nil
}

var errAlreadyClosed = errors.New("ticket already closed")

var errNotRequeueable = errors.New("ticket is not requeueable")

var errNotFlaggable = errors.New("ticket is not flaggable")

var errNotInReview = errors.New("ticket is not in ready-for-review")

func (h *Handlers) actionNeedsAttention(w http.ResponseWriter, r *http.Request, id string) {
	// Decision: pending-approval is excluded for the same reason requeue
	// excludes it: flagging a never-run external ticket moves it into a phase
	// requeue releases, routing around the intake review. The phase change
	// and label write commit together.
	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase != 'pending-approval'", id).
			Updates(db.PhaseUpdates("needs-attention"))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotFlaggable
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		return enqueueGitHubPhase(tx, fresh, "needs-attention", h.BaseURL)
	})
	if errors.Is(txErr, errNotFlaggable) {
		var count int64
		if err := h.DB.Model(&db.Ticket{}).Where("id = ?", id).Count(&count).Error; err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if count == 0 {
			http.Error(w, "ticket not found", http.StatusNotFound)
			return
		}
		http.Error(w, "ticket is awaiting intake approval", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) actionRequestChanges(w http.ResponseWriter, r *http.Request, id string, feedback string, raw map[string]string, backend string) {
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "ticket not found", http.StatusNotFound)
		return
	}
	if ticket.Phase == "ready-for-review" {
		h.requestChangesFromReview(w, r, ticket, feedback, raw, backend)
		return
	}
	// Decision: The pending-approval path reruns brainstorm or plan on an already-claimed
	// ticket and never reaches the revise stage, so it writes no selections.

	var hi db.HumanInput
	if err := h.DB.
		Where("ticket_id = ? AND kind = 'approval' AND resolved_at IS NULL", id).
		Order("created_at asc").
		First(&hi).Error; err != nil {
		http.Error(w, "no pending approval found", http.StatusNotFound)
		return
	}
	now := time.Now()
	result := h.DB.Model(&db.HumanInput{}).
		Where("id = ? AND resolved_at IS NULL", hi.ID).
		Updates(map[string]any{"response": "changes_requested", "resolved_at": now})
	if result.Error != nil || result.RowsAffected == 0 {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	fb := db.HumanInput{
		TicketID:  id,
		Kind:      "feedback",
		Prompt:    feedback,
		CreatedAt: now,
	}
	if err := h.DB.Create(&fb).Error; err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := h.appendLog(id, "HUMAN_FEEDBACK", "human", "developer", feedback); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) requestChangesFromReview(w http.ResponseWriter, r *http.Request, ticket db.Ticket, feedback string, raw map[string]string, backend string) {
	if ticket.AssignedShem == nil {
		http.Error(w, "ticket has no assigned shem; use requeue instead", http.StatusConflict)
		return
	}
	// Decision: the phase change and its label write commit together; a
	// revise-stage override leaves the other stages alone, pinned to the
	// assigned shem, which runs the revision.
	var pinned *db.Shem
	if len(raw) > 0 {
		shem, err := h.shemRow(*ticket.AssignedShem)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		pinned = &shem
	}
	cols, ok := h.selectionColumns(w, ticket, raw, backend, true, pinned)
	if !ok {
		return
	}
	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		updates := map[string]any{"phase": "revising"}
		for k, v := range cols {
			updates[k] = v
		}
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND phase = 'ready-for-review'", ticket.ID).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotInReview
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", ticket.ID).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", ticket.ID, err)
		}
		return enqueueGitHubPhase(tx, fresh, "revising", h.BaseURL)
	})
	if errors.Is(txErr, errNotInReview) {
		http.Error(w, "ticket not in ready-for-review phase", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	fb := db.HumanInput{
		TicketID:  ticket.ID,
		Kind:      "feedback",
		Prompt:    feedback,
		CreatedAt: time.Now(),
	}
	if err := h.DB.Create(&fb).Error; err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if err := h.appendLog(ticket.ID, "HUMAN_FEEDBACK", "human", "developer", feedback); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	h.Hub.Push(*ticket.AssignedShem, ws.WSMessage{ //nolint:errcheck
		Type:     "ticket_revise",
		TicketID: strPtr(ticket.ID),
		Repo:     ticket.RepoRemote,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handlers) actionAnswer(w http.ResponseWriter, r *http.Request, id string, inputID uint, response string) {
	var hi db.HumanInput
	if err := h.DB.
		Where("id = ? AND ticket_id = ? AND resolved_at IS NULL", inputID, id).
		First(&hi).Error; err != nil {
		http.Error(w, "not found or already resolved", http.StatusNotFound)
		return
	}

	var originEntry db.LogEntry
	toRole := ""
	if h.DB.
		Where("ticket_id = ? AND message = ? AND to_role = 'human'", id, hi.Prompt).
		Order("sequence_num desc").
		First(&originEntry).Error == nil {
		toRole = originEntry.FromRole
	}

	now := time.Now()
	result := h.DB.Model(&db.HumanInput{}).
		Where("id = ? AND resolved_at IS NULL", hi.ID).
		Updates(map[string]any{"response": response, "resolved_at": now})
	if result.Error != nil || result.RowsAffected == 0 {
		http.Error(w, "already resolved", http.StatusConflict)
		return
	}

	if err := h.appendLog(id, "ANSWER", "human", toRole, response); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if h.Broker != nil {
		h.Broker.Publish(id, sse.LogEntryEvent{
			EntryType: "ANSWER",
			FromRole:  "human",
			ToRole:    toRole,
			Message:   response,
		})
	}

	var ticket db.Ticket
	if h.DB.First(&ticket, "id = ?", id).Error == nil && ticket.AssignedShem != nil {
		h.Hub.Push(*ticket.AssignedShem, ws.WSMessage{ //nolint:errcheck
			Type:     "human_input_resolved",
			TicketID: strPtr(id),
			InputID:  &hi.ID,
			Response: response,
		})
	}
	w.WriteHeader(http.StatusNoContent)
}

func nextApprovalPhase(current string) (string, bool) {
	switch current {
	case "brainstorm":
		return "plan", true
	case "plan":
		return "implement", true
	}
	return "", false
}

func (h *Handlers) appendLog(ticketID string, entryType, fromRole, toRole, message string) error {
	var maxSeq struct{ Max *uint }
	h.DB.Model(&db.LogEntry{}).
		Select("MAX(sequence_num) as max").
		Where("ticket_id = ?", ticketID).
		Scan(&maxSeq)
	var nextSeq uint = 1
	if maxSeq.Max != nil {
		nextSeq = *maxSeq.Max + 1
	}
	entry := db.LogEntry{
		TicketID:    ticketID,
		SequenceNum: nextSeq,
		EntryType:   entryType,
		FromRole:    fromRole,
		ToRole:      toRole,
		Message:     message,
		CreatedAt:   time.Now(),
	}
	return h.DB.Create(&entry).Error
}
