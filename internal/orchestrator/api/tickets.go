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
	CreatedBy string `json:"created_by"`
	// Decision: DisplayPhase is phase with automatic recovery made visible: diagnosing,
	// recovering, or needs-attention only when a human must act. phase stays
	// the stored value every shem and guard keys on.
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
	TicketID string `json:"ticket_id"`
	Branch   string `json:"branch"`
	// Decision: BaseBranch is what a conflict is resolved against. The shem fetches
	// it into the agent's repo so `git merge origin/<base>` works without
	// handing the agent a credential, and it cannot be read from the
	// worktree's own config because the agent owns and can rewrite that.
	BaseBranch      string            `json:"base_branch"`
	Title           string            `json:"title"`
	RepoRemote      string            `json:"repo_remote"`
	Description     string            `json:"description"`
	CheckpointPhase *string           `json:"checkpoint_phase"`
	CheckpointSHA   *string           `json:"checkpoint_sha"`
	RetryPhase      string            `json:"retry_phase,omitempty"`
	LogEntries      []db.LogEntry     `json:"log_entries"`
	Backend         string            `json:"backend"`
	Models          map[string]string `json:"models"`
	ManualApproval  bool              `json:"manual_approval"`
	// Decision: set for any ticket that asks for it and for epic children
	// whose run requires it; the claim also ORs the run's policy so children
	// created before the ticket flag existed keep their gate.
	TesterRequired bool `json:"tester_required"`
	// Decision: VerifyDisabled: skip the worker's self-verification before the
	// review gate. Verification is the default; a ticket opts out at
	// creation.
	VerifyDisabled   bool       `json:"verify_disabled"`
	AskDecisions     bool       `json:"ask_decisions"`
	DecisionGuidance string     `json:"decision_guidance"`
	Epic             *EpicClaim `json:"epic,omitempty"`
}

type EpicClaim struct {
	EpicID  string `json:"epic_id"`
	NodeKey string `json:"node_key"`
	// Decision: BaseFallback (the run's base branch) seeds the integration ref
	// until the first child creates it.
	BaseFallback       string   `json:"base_fallback"`
	TesterRequired     bool     `json:"tester_required"`
	AcceptanceCommands []string `json:"acceptance_commands,omitempty"`
}

// Decision: claims atomically: exactly one concurrent caller wins. The
// (issue_number IS NULL OR (intake_approved AND approved_body_hash <> empty
// AND approved_body_hash = body_hash)) half is provenance, not phase: an
// externally-sourced ticket must have been released by actionStart however it
// moved since. Equality, not just intake_approved: a claimed ticket keeps
// intake_approved and a stale approved_body_hash when the issue is edited
// (the running shem is not yanked) while body_hash tracks the live issue, so
// it would be claimable again with the attacker's text after requeue or reap,
// neither of which re-checks. The non-empty test is not redundant: migrated
// approved rows can carry two empty hashes and an empty string equals itself;
// emptiness is not approval. Web-form tickets (issue_number NULL)
// short-circuit. admin.BackfillBodyHash repairs such rows;
// TestEmptyHashesAreNotAnApproval pins all four predicates.
func (h *Handlers) ClaimTicket(ticketID string, shemID uint) (*ClaimResponse, error) {
	shem, err := h.shemRow(shemID)
	if err != nil {
		return nil, err
	}
	// Decision: Enforced here, not only in the worker: a stale or restarted client must
	// not take work for a shem that is limited.
	if until := shem.UsageLimit(); until != nil {
		return nil, fmt.Errorf("shem %s is held by a usage limit until %s", shem.Name, until.UTC().Format(time.RFC3339))
	}
	var ticket db.Ticket
	if err := h.DB.First(&ticket, "id = ?", ticketID).Error; err != nil {
		return nil, fmt.Errorf("ticket not available")
	}
	// Decision: A shem whose catalog lacks a selected id would run the wrong model;
	// another shem of the same backend may have it. The update below only
	// claims the selections checked here.
	if !shem.ModelCatalog().Has(ticket.ModelSelections()) {
		return nil, fmt.Errorf("shem %s's catalog does not have every model this ticket selects", shem.Name)
	}
	result := h.DB.Where(epicWorkerGate, shemID).Model(&db.Ticket{}).
		Where("id = ? AND phase = 'unassigned' AND "+
			"(issue_number IS NULL OR (intake_approved AND approved_body_hash <> '' AND approved_body_hash = body_hash)) AND "+
			epicGatePool+" AND "+
			"(model_backend = '' OR model_backend = ?) AND (migrated_backend = '' OR migrated_backend = ?) AND models = ?", ticketID, shem.Backend, shem.Backend, ticket.Models).
		// Decision: The phase change also ends any reaped record (Ticket.BeforeUpdate),
		// so the shem it was reaped from cannot take it from the new owner.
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
	// Decision: One list endpoint for both readers: a browser session gets the full
	// list; a shem (X-Shem-Name header) gets the same resource narrowed by a
	// filter (listTickets rejects a shem's unfiltered call).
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
	// Decision: Deprecated alias for GET /api/tickets?attention=true, kept for shems
	// built before the filter moved onto the list endpoint.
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
		TicketID   string `json:"ticket_id"`
		Phase      string `json:"phase"`
		RepoRemote string `json:"repo_remote"`
		// Decision: Branch and the epic coordinates let a restarted shem re-run the
		// integration lane for a child it finished but never merged.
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

// Decision: assigned to this shem in an active execution phase, i.e. mid-run
// when the shem died. A checkpoint is NOT required: it used to be, which
// stranded a ticket whose shem restarted during the first phase (assigned,
// unclaimable, never resumed). The checkpoint only says which phases are
// done; its absence means start the phase over. The approval clause matches
// ClaimTicket's (approved_body_hash = body_hash): if the issue was edited
// after approval while claimed, Description is refreshed but the ticket is
// not yanked, so without this clause a restarting shem would resume from the
// edited text; excluding it leaves the ticket assigned until a human
// re-approves.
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
		// Decision: needs-attention is excluded: it means a run failed and a
		// human must look; resuming it re-ran failed work on every shem
		// restart, burning a full implementation pass each time. The way out
		// is a human: Re-queue or Close. stopped is excluded because a human
		// said not to resume; a stop a restart undoes is not a stop.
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

// Decision: listTickets is the one ticket read: a session gets every ticket; a shem
// must narrow it with ?attention=true (its recoverable needs-attention
// tickets due now) or ?migratable=true (the limit-waiting subset it may move
// to the pool). Both filters keep the ownership and eligibility checks on
// the server, and both return the same ticket shape as the full list.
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

// Decision: resumes a ticket already assigned to this shem in revising
// without changing phase or assigned_shem. The approval clause matches
// resumableTickets: a ticket can sit in ready-for-review for days, and if the
// issue is edited and the routine request-changes moves it to revising,
// applyIssue refreshes Description/BodyHash but deliberately does not yank
// it, so without approved_body_hash = body_hash revise-claim would serve
// edited, never-reviewed text into buildRevisePrompt; a mismatch refuses the
// resume and leaves a human to re-approve.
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

	// Decision: the phase update and its GitHub follow-ups commit together,
	// so a phase is never recorded without its writes queued. The ticket
	// handed to enqueueGitHubPhase is reloaded via tx.First AFTER the Updates
	// call, not read before the transaction: a plain read takes no lock, so a
	// concurrent branch-pushed commit could land in the gap and both writers
	// would see their own precondition as unmet, leaving phase =
	// ready-for-review and branch_pushed = true with zero PR rows, never
	// recovered. No backend lets a second writer commit against this row
	// while the transaction holds it, so the reload sees every committed
	// write plus our own. This applies to every field enqueueGitHubPhase and
	// enqueuePRIfReady read.
	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		updates := db.PhaseUpdates(body.Phase)
		if body.Phase != "needs-attention" {
			// Decision: A retry must remain a retry if this shem dies after its first
			// phase report, before the executor completes the saved phase.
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
			// Decision: phase <> stopped is what makes a stop hold:
			// cancelling the agent is asynchronous, so a phase report is
			// likely in flight, and without this clause it wrote over the
			// stop. closed and needs-attention are excluded too: a late
			// report must not reopen a finished ticket or overwrite a parked
			// one.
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

// Decision: postLog, postLogDocument and the human-input endpoints checked
// that the caller was a shem, not this ticket's shem, so any shem could write
// into any ticket's log (the dashboard's markdown sink) and overwrite SPEC or
// PLAN; it matters more because a GitHub-sourced ticket's text is written by
// strangers and drives an agent holding the shem's API key. 409 with the same
// message as the newer shem writes: an authenticated request aimed at someone
// else's ticket is a conflict, and says nothing about whether the ticket
// exists.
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

// Decision: unlinked tickets (nil IssueNumber) are a no-op: every web-UI
// ticket is unlinked and those flows must see no outbox activity.
func enqueueGitHubPhase(tx *gorm.DB, ticket db.Ticket, phase, baseURL string) error {
	if ticket.IssueNumber == nil {
		// Decision: Epic children get no pull request of their own (they merge into
		// the run's target ref directly), so an unlinked ticket produces
		// no outbox activity at all.
		return nil
	}
	// Decision: ticket must be the row re-read inside tx after this
	// transaction's own phase write, or the label's transition ordinal comes
	// from a snapshot another writer has superseded.
	if err := ghsync.EnqueuePhaseLabel(tx, ticket, phase); err != nil {
		return err
	}

	// Decision: the PR check runs for every phase transition, so it must not
	// sit behind the !ok early return below. phase is set on a copy
	// explicitly rather than trusting ticket.Phase: updatePhase's caller
	// reloads but actionStart's passes unassigned, a phase that can never
	// satisfy the ready-for-review check, and enqueueGitHubPhase must give
	// both callers the same guarantee.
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

// Decision: the verdict is evidence on the ticket, never an order: nothing
// auto-merges a standalone ticket on its strength. A shem vouches only for
// the ticket it holds.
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
		// Decision: Epic children report to their run's endpoint; a verdict for a
		// ticket that does not exist, or one that belongs to a run, is not
		// this endpoint's to record.
		http.Error(w, errNotOwner.Error(), http.StatusConflict)
		return
	}
	if !h.writeTicketOwnership(w, r, ticket.ID) {
		return
	}
	writeEpicResult(w, http.StatusCreated, v, epics.RecordVerdict(h.DB, v))
}
