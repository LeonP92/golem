package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

// Decision: the routes are registered in human.go beside the human-facing
// action dispatcher: a shem raises a question or approval request here and a
// human answers it there.

func (h *Handlers) createHumanInput(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	if !h.writeTicketOwnership(w, r, id) {
		return
	}

	var body struct {
		Kind   string `json:"kind"`
		Prompt string `json:"prompt"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Kind == "" || body.Prompt == "" {
		http.Error(w, "kind and prompt are required", http.StatusBadRequest)
		return
	}

	hi := db.HumanInput{
		TicketID:  id,
		Kind:      body.Kind,
		Prompt:    body.Prompt,
		CreatedAt: time.Now(),
	}
	if err := h.DB.Create(&hi).Error; err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(hi) //nolint:errcheck
}

func (h *Handlers) listHumanInputs(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	if !h.writeTicketOwnership(w, r, id) {
		return
	}

	query := h.DB.Where("ticket_id = ?", id)
	if kind := r.URL.Query().Get("kind"); kind != "" {
		query = query.Where("kind = ?", kind)
	}
	if r.URL.Query().Get("resolved") == "false" {
		query = query.Where("resolved_at IS NULL")
	}

	var inputs []db.HumanInput
	query.Order("created_at asc").Find(&inputs)
	if inputs == nil {
		inputs = []db.HumanInput{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(inputs) //nolint:errcheck
}

func (h *Handlers) resolveHumanInput(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	if !h.writeTicketOwnership(w, r, id) {
		return
	}
	rawInputID := r.PathValue("inputID")
	inputID, err := strconv.ParseInt(rawInputID, 10, 64)
	if err != nil || inputID <= 0 {
		http.Error(w, "invalid inputID", http.StatusBadRequest)
		return
	}

	var body struct {
		Response string `json:"response"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	now := time.Now()
	// Decision: kind = 'feedback' is the point of this clause: this endpoint
	// authenticates with a SHEM API KEY, whose only legitimate use is
	// consumeFeedback acking read feedback. Without it the same key could
	// resolve any unresolved input on the shem's ticket, including an
	// approval (the human gate); an agent that reaches the key could answer a
	// question meant for a person.
	result := h.DB.Model(&db.HumanInput{}).
		Where("id = ? AND ticket_id = ? AND resolved_at IS NULL AND kind = ?", inputID, id, "feedback").
		Updates(map[string]any{
			"response":    body.Response,
			"resolved_at": now,
		})
	if result.Error != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if result.RowsAffected == 0 {
		http.Error(w, "not found or already resolved", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
