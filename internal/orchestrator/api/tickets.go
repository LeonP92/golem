package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/epics"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"github.com/leonp92/golem/internal/orchestrator/rbac"
	"github.com/leonp92/golem/internal/orchestrator/urlnorm"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"github.com/leonp92/golem/internal/slug"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ticketResponse struct {
	db.Ticket
	CreatedBy    string `json:"created_by"`
	DisplayPhase string `json:"display_phase"`
}

func toTicketResponse(t db.Ticket, names map[uint]string) ticketResponse {
	created := ""
	if t.CreatedByUserID != nil {
		created = names[*t.CreatedByUserID]
	}
	return ticketResponse{Ticket: t, CreatedBy: created, DisplayPhase: t.DisplayPhase()}
}

type ClaimResponse struct {
	TicketID         string            `json:"ticket_id"`
	Branch           string            `json:"branch"`
	BaseBranch       string            `json:"base_branch"`
	Title            string            `json:"title"`
	RepoRemote       string            `json:"repo_remote"`
	Description      string            `json:"description"`
	CheckpointPhase  *string           `json:"checkpoint_phase"`
	CheckpointSHA    *string           `json:"checkpoint_sha"`
	RetryPhase       string            `json:"retry_phase,omitempty"`
	LogEntries       []db.LogEntry     `json:"log_entries"`
	Backend          string            `json:"backend"`
	Models           map[string]string `json:"models"`
	ManualApproval   bool              `json:"manual_approval"`
	TesterRequired   bool              `json:"tester_required"`
	VerifyDisabled   bool              `json:"verify_disabled"`
	AskDecisions     bool              `json:"ask_decisions"`
	DecisionGuidance string            `json:"decision_guidance"`
	Epic             *EpicClaim        `json:"epic,omitempty"`
}

type EpicClaim struct {
	EpicID             string   `json:"epic_id"`
	NodeKey            string   `json:"node_key"`
	BaseFallback       string   `json:"base_fallback"`
	TesterRequired     bool     `json:"tester_required"`
	AcceptanceCommands []string `json:"acceptance_commands,omitempty"`
}

// Decision: claim is atomic (one winner). Externally-sourced tickets need
// intake_approved with a non-empty approved_body_hash equal to body_hash:
// emptiness is not approval, and a stale approval must not survive an issue
// edit.
func (h *Handlers) ClaimTicket(ticketID string, shemID uint) (*ClaimResponse, error) {
	shem, err := h.shemRow(shemID)
	if err != nil {
		return nil, err
	}
	if until := shem.UsageLimit(); until != nil {
		return nil, fmt.Errorf("shem %s is held by a usage limit until %s", shem.Name, until.UTC().Format(time.RFC3339))
	}
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", ticketID).Error; err != nil {
		return nil, fmt.Errorf("ticket not available")
	}
	if !shem.ModelCatalog().Has(ticket.ModelSelections()) {
		return nil, fmt.Errorf("shem %s's catalog does not have every model this ticket selects", shem.Name)
	}
	result := h.DB.Where(epicWorkerGate, shemID).Model(&db.Ticket{}).
		Where("id = ? AND phase = 'unassigned' AND "+
			"(issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash)) AND "+
			epicGatePool+" AND "+
			"(model_backend = '' OR model_backend = ?) AND (migrated_backend = '' OR migrated_backend = ?) AND models = ?", ticketID, shem.Backend, shem.Backend, ticket.Models).
		Updates(map[string]any{"phase": "claimed", "assigned_shem": shemID})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected == 0 {
		return nil, fmt.Errorf("ticket not available")
	}
	h.DB.First(&ticket, "id = ?", ticketID)
	return h.claimResponse(ticket, shem), nil
}

func (h *Handlers) RegisterTicketRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/tickets",
		auth.RequireSession(h.DB)(auth.RequireCSRF(rbac.Require(rbac.PermTicketCreate)(http.HandlerFunc(h.createTicket)))))
	sessionList := auth.RequireSession(h.DB)(rbac.Require(rbac.PermTicketView)(http.HandlerFunc(h.listTickets)))
	shemList := auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.listTickets))
	mux.Handle("GET /api/tickets", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Shem-Name") != "" {
			shemList.ServeHTTP(w, r)
			return
		}
		sessionList.ServeHTTP(w, r)
	}))
	mux.Handle("GET /api/tickets/available", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.availableTickets)))
	mux.Handle("GET /api/tickets/resumable", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.resumableTickets)))
	mux.Handle("GET /api/tickets/assigned", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.assignedTickets)))
	mux.Handle("GET /api/tickets/reaped", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.reapedTickets)))
	mux.Handle("GET /api/tickets/{id}",
		auth.RequireSession(h.DB)(rbac.Require(rbac.PermTicketView)(http.HandlerFunc(h.getTicket))))
	mux.Handle("POST /api/tickets/{id}/claim", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.claimTicket)))
	mux.Handle("GET /api/tickets/attention", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.attentionTickets)))
	mux.Handle("POST /api/tickets/{id}/attention-claim", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.claimAttention)))
	mux.Handle("POST /api/tickets/{id}/attention-result", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.resolveAttention)))
	mux.Handle("POST /api/backend-limit", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.reportBackendLimit)))
	mux.Handle("POST /api/tickets/{id}/migrate", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.migrateTicket)))
	mux.Handle("POST /api/tickets/{id}/release", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.releaseTicket)))
	mux.Handle("POST /api/tickets/{id}/revise-claim", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.reviseClaim)))
	mux.Handle("POST /api/tickets/{id}/reclaim", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.reclaimTicket)))
	mux.Handle("POST /api/tickets/{id}/tester-verdict", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.postTicketVerdict)))
	mux.Handle("PATCH /api/tickets/{id}/phase", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.updatePhase)))
	mux.Handle("PATCH /api/tickets/{id}/checkpoint", auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.updateCheckpoint)))
}

func (h *Handlers) assignedTickets(w http.ResponseWriter, r *http.Request) {
	shem := auth.ShemFromRequest(r)
	var tickets []db.Ticket
	h.DB.Where("assigned_shem = ? AND phase NOT IN ?", shem.ID, []string{"unassigned", "closed"}).
		Select("id, phase, repo_remote, branch, epic_id, epic_node_key, epic_integrated_sha").Find(&tickets)
	type summary struct {
		TicketID          string `json:"ticket_id"`
		Phase             string `json:"phase"`
		RepoRemote        string `json:"repo_remote"`
		Branch            string `json:"branch,omitempty"`
		EpicID            string `json:"epic_id,omitempty"`
		EpicNodeKey       string `json:"epic_node_key,omitempty"`
		EpicIntegratedSHA string `json:"epic_integrated_sha,omitempty"`
	}
	out := make([]summary, len(tickets))
	for i, t := range tickets {
		out[i] = summary{TicketID: t.ID, Phase: t.Phase, RepoRemote: t.RepoRemote, Branch: t.Branch,
			EpicNodeKey: t.EpicNodeKey, EpicIntegratedSHA: t.EpicIntegratedSHA}
		if t.EpicID != nil {
			out[i].EpicID = *t.EpicID
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out) //nolint:errcheck
}

func (h *Handlers) resumableTickets(w http.ResponseWriter, r *http.Request) {
	shem := auth.ShemFromRequest(r)
	shemRow, err := h.shemRow(shem.ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var tickets []db.Ticket
	h.DB.Where(epicWorkerGate, shem.ID).Where(
		"assigned_shem = ? AND phase NOT IN ? AND "+
			"(issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash)) AND "+
			epicGateResume,
		shem.ID,
		[]string{"unassigned", "ready-for-review", "revising", "closed", "needs-attention", "stopped"},
	).Find(&tickets)

	claims := make([]ClaimResponse, 0, len(tickets))
	for _, t := range tickets {
		claims = append(claims, *h.claimResponse(t, shemRow))
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(claims) //nolint:errcheck
}

func (h *Handlers) createTicket(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RepoRemote       string            `json:"repo_remote"`
		Branch           string            `json:"branch"`
		Title            string            `json:"title"`
		Description      string            `json:"description"`
		Backend          string            `json:"backend"`
		Models           map[string]string `json:"models"`
		ManualApproval   bool              `json:"manual_approval"`
		TesterRequired   bool              `json:"tester_required"`
		VerifyDisabled   bool              `json:"verify_disabled"`
		AskDecisions     bool              `json:"ask_decisions"`
		DecisionGuidance string            `json:"decision_guidance"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if body.RepoRemote == "" || body.Branch == "" || body.Title == "" || body.Description == "" {
		http.Error(w, "repo_remote, branch, title, and description are required", http.StatusBadRequest)
		return
	}
	user := auth.SessionUser(r)
	id := uuid.NewString()
	ticket := db.Ticket{
		ID:               id,
		RepoRemote:       urlnorm.Normalize(body.RepoRemote),
		BaseBranch:       body.Branch,
		Title:            body.Title,
		Branch:           slug.Branch(body.Title, id),
		Description:      body.Description,
		Phase:            "unassigned",
		ManualApproval:   body.ManualApproval,
		TesterRequired:   body.TesterRequired,
		VerifyDisabled:   body.VerifyDisabled,
		AskDecisions:     body.AskDecisions,
		DecisionGuidance: body.DecisionGuidance,
	}
	if user != nil {
		ticket.CreatedByUserID = &user.ID
	}
	fleet, err := db.LoadFleet(h.DB)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sel, bound, err := models.ValidateSelections(fleet.Catalogs(), body.Backend, body.Models)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ticket.SetModelSelections(sel)
	ticket.ModelBackend = bound
	if err := h.DB.Create(&ticket).Error; err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	names := db.CreatorNames(h.DB, []db.Ticket{ticket})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(toTicketResponse(ticket, names)) //nolint:errcheck
}

func (h *Handlers) listTickets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	attention, migratable := q.Get("attention") == "true", q.Get("migratable") == "true"
	if attention || migratable {
		shem := auth.ShemFromRequest(r)
		if shem == nil {
			http.Error(w, "attention and migratable filters require shem credentials", http.StatusBadRequest)
			return
		}
		if attention && migratable {
			http.Error(w, "attention and migratable are mutually exclusive", http.StatusBadRequest)
			return
		}
		filtered, err := h.supervisedTickets(shem.ID, migratable)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		h.writeTicketList(w, filtered)
		return
	}
	if auth.ShemFromRequest(r) != nil {
		http.Error(w, "shem callers must pass a filter: ?attention=true or ?migratable=true", http.StatusBadRequest)
		return
	}
	var tickets []db.Ticket
	h.DB.Order("created_at desc").Find(&tickets)
	h.writeTicketList(w, tickets)
}

func (h *Handlers) writeTicketList(w http.ResponseWriter, tickets []db.Ticket) {
	names := db.CreatorNames(h.DB, tickets)
	resp := make([]ticketResponse, len(tickets))
	for i, t := range tickets {
		resp[i] = toTicketResponse(t, names)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp) //nolint:errcheck
}

func (h *Handlers) getTicket(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", id).Error; err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	names := db.CreatorNames(h.DB, []db.Ticket{ticket})
	var entries []db.LogEntry
	h.DB.Where("ticket_id = ?", id).Order("sequence_num asc").Find(&entries)
	if entries == nil {
		entries = []db.LogEntry{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
		"ticket":      toTicketResponse(ticket, names),
		"log_entries": entries,
	})
}

func (h *Handlers) availableTickets(w http.ResponseWriter, r *http.Request) {
	shem, err := h.shemRow(auth.ShemFromRequest(r).ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if shem.UsageLimit() != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]")) //nolint:errcheck // a held shem is offered nothing
		return
	}
	repo := r.URL.Query().Get("repo")
	query := h.DB.Where(epicWorkerGate, shem.ID).Where("phase = 'unassigned' AND "+
		"(issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash)) AND "+
		epicGatePool+" AND "+
		"(model_backend = '' OR model_backend = ?) AND (migrated_backend = '' OR migrated_backend = ?)", shem.Backend, shem.Backend)
	if repo != "" {
		query = query.Where("repo_remote = ?", urlnorm.Normalize(repo))
	}
	var rows []db.Ticket
	query.Order("created_at asc").Find(&rows)
	catalog := shem.ModelCatalog()
	tickets := []db.Ticket{}
	for _, t := range rows {
		if catalog.Has(t.ModelSelections()) {
			tickets = append(tickets, t)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(tickets) //nolint:errcheck
}

func (h *Handlers) claimTicket(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	shem := auth.ShemFromRequest(r)
	resp, err := h.ClaimTicket(id, shem.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	h.Hub.Broadcast(resp.RepoRemote, ws.WSMessage{
		Type:     "ticket_claimed",
		TicketID: strPtr(resp.TicketID),
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp) //nolint:errcheck
}

func (h *Handlers) ReviseClaim(ticketID string, shemID uint) (*ClaimResponse, error) {
	var ticket db.Ticket
	result := h.DB.Where(epicWorkerGate, shemID).
		Where("id = ? AND phase = 'revising' AND assigned_shem = ? AND "+
			"(issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash)) AND "+
			epicGateResume,
			ticketID, shemID).
		First(&ticket)
	if result.Error != nil {
		return nil, fmt.Errorf("ticket not available for revision")
	}
	shem, err := h.shemRow(shemID)
	if err != nil {
		return nil, err
	}
	revisingPhase := "revising"
	resp := h.claimResponse(ticket, shem)
	resp.CheckpointPhase = &revisingPhase
	return resp, nil
}

func (h *Handlers) reviseClaim(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	shem := auth.ShemFromRequest(r)
	resp, err := h.ReviseClaim(id, shem.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp) //nolint:errcheck
}

func (h *Handlers) updatePhase(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	shem := auth.ShemFromRequest(r)
	var body struct {
		Phase           string `json:"phase"`
		AttentionReason string `json:"attention_reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Phase == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	validPhases := map[string]bool{
		"brainstorm": true, "plan": true, "implement": true,
		"review": true, "ready-for-review": true, "revising": true, "needs-attention": true,
		"in-progress": true,
	}
	if !validPhases[body.Phase] {
		http.Error(w, "invalid phase", http.StatusBadRequest)
		return
	}

	// Decision: the phase update and its GitHub follow-ups commit together
	// (transactional outbox), so a phase is never recorded without its writes
	// queued.
	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		updates := db.PhaseUpdates(body.Phase)
		if body.Phase != "needs-attention" {
			updates["retry_phase"] = gorm.Expr("CASE WHEN retry_phase = ? THEN retry_phase ELSE '' END", body.Phase)
		}
		if body.Phase == "needs-attention" && strings.TrimSpace(body.AttentionReason) != "" {
			var failed db.Ticket
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&failed, "id = ? AND assigned_shem = ? AND phase IN ?", id, shem.ID,
				[]string{"claimed", "in-progress", "brainstorm", "plan", "implement", "review", "revising"}).Error; err != nil {
				return errNotOwner
			}
			markAttention(updates, failed, body.AttentionReason)
			if eligible, _ := updates["attention_eligible"].(bool); !eligible {
				if err := appendLogTx(tx, id, "BLOCKER", "orchestrator", "", updates["attention_reason"].(string)); err != nil {
					return err
				}
			}
		}
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND assigned_shem = ? AND phase NOT IN ?", id, shem.ID, []string{PhaseStopped, "closed", "needs-attention"}).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotOwner
		}
		var fresh db.Ticket
		if err := tx.First(&fresh, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		return enqueueGitHubPhase(tx, fresh, body.Phase, h.BaseURL)
	})
	if errors.Is(txErr, errNotOwner) {
		http.Error(w, "ticket not owned by this shem", http.StatusConflict)
		return
	}
	if txErr != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var errNotOwner = errors.New("ticket not owned by this shem")

// Decision: shem-facing writes check ownership of this ticket, not just that
// the caller is a shem: otherwise any shem could write into any ticket's log.
func (h *Handlers) writeTicketOwnership(w http.ResponseWriter, r *http.Request, ticketID string) bool {
	shem := auth.ShemFromRequest(r)
	if shem == nil {
		http.Error(w, errNotOwner.Error(), http.StatusConflict)
		return false
	}
	var count int64
	if err := h.DB.Model(&db.Ticket{}).
		Where("id = ? AND assigned_shem = ?", ticketID, shem.ID).
		Count(&count).Error; err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return false
	}
	if count == 0 {
		http.Error(w, errNotOwner.Error(), http.StatusConflict)
		return false
	}
	return true
}

func enqueueGitHubPhase(tx *gorm.DB, ticket db.Ticket, phase, baseURL string) error {
	if ticket.IssueNumber == nil {
		return nil
	}
	if err := ghsync.EnqueuePhaseLabel(tx, ticket, phase); err != nil {
		return err
	}

	updated := ticket
	updated.Phase = phase
	if err := enqueuePRIfReady(tx, updated); err != nil {
		return err
	}

	milestone, body, ok := ghsync.MilestoneComment(phase, ticket.ID, baseURL)
	if !ok {
		return nil
	}
	commentPayload, err := json.Marshal(ghsync.CommentPayload{Body: body})
	if err != nil {
		return fmt.Errorf("marshal comment payload: %w", err)
	}
	if err := ghsync.Enqueue(tx, db.GitHubOutbox{
		TicketID:       ticket.ID,
		Kind:           ghsync.KindComment,
		Payload:        string(commentPayload),
		IdempotencyKey: ghsync.CommentKey(ticket.ID, milestone),
	}); err != nil {
		return fmt.Errorf("enqueue comment: %w", err)
	}
	return nil
}

func (h *Handlers) updateCheckpoint(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	shem := auth.ShemFromRequest(r)
	var body struct {
		Phase string `json:"checkpoint_phase"`
		SHA   string `json:"checkpoint_sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	result := h.DB.Model(&db.Ticket{}).
		Where("id = ? AND assigned_shem = ?", id, shem.ID).
		Updates(map[string]any{
			"checkpoint_phase": body.Phase,
			"checkpoint_sha":   body.SHA,
		})
	if result.RowsAffected == 0 {
		http.Error(w, "not found or not owner", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func parseIDFromPath(r *http.Request) (string, error) {
	raw := r.PathValue("id")
	if raw == "" {
		parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/"), "/")
		raw = parts[len(parts)-1]
	}
	if raw == "" {
		return "", fmt.Errorf("missing id")
	}
	return raw, nil
}

func strPtr(v string) *string { return &v }

func (h *Handlers) postTicketVerdict(w http.ResponseWriter, r *http.Request) {
	var v db.TesterVerdict
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	v = db.TesterVerdict{TicketID: r.PathValue("id"), HeadSHA: v.HeadSHA, BaseSHA: v.BaseSHA,
		Verdict: v.Verdict, Scenarios: v.Scenarios, Evidence: v.Evidence, Backend: v.Backend}
	if v.HeadSHA == "" {
		http.Error(w, "head_sha is required", http.StatusBadRequest)
		return
	}
	var ticket db.Ticket
	if err := h.DB.Select("id", "epic_id").First(&ticket, "id = ?", v.TicketID).Error; err != nil || ticket.EpicID != nil {
		http.Error(w, errNotOwner.Error(), http.StatusConflict)
		return
	}
	if !h.writeTicketOwnership(w, r, ticket.ID) {
		return
	}
	writeEpicResult(w, http.StatusCreated, v, epics.RecordVerdict(h.DB, v))
}
