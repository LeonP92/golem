package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"github.com/leonp92/golem/internal/orchestrator/urlnorm"
	"gorm.io/gorm"
)

type SyncTrigger interface {
	TriggerSync(repoID uint) bool
}

const defaultManualSyncCooldown = time.Minute

const defaultGitHubTokenEnv = "GOLEM_GITHUB_TOKEN"

// Decision: manual sync is session-authenticated only: a shem API key must
// not drive GitHub polling.
func (h *Handlers) RegisterGitHubRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/github/repos/{id}/sync",
		auth.RequireSession(h.DB)(auth.RequireCSRF(http.HandlerFunc(h.manualSync))))
	mux.Handle("POST /api/tickets/{id}/branch-pushed",
		auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.branchPushed)))
	mux.Handle("POST /api/github/graph-build-result",
		auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.graphBuildResult)))
}

func (h *Handlers) graphBuildResult(w http.ResponseWriter, r *http.Request) {
	var body struct {
		RepoRemote string `json:"repo_remote"`
		Error      string `json:"error"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid body"})
		return
	}
	remote := urlnorm.Normalize(body.RepoRemote)
	if remote == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "repo_remote is required"})
		return
	}
	if err := ghsync.FinishGraphBuild(h.DB, remote, body.Error, time.Now().UTC()); err != nil {
		if errors.Is(err, ghsync.ErrNoRepo) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such repository"})
			return
		}
		log.Printf("api: recording the graph build result for %s: %v", remote, err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if body.Error == "" {
		log.Printf("api: graph build for %s reported successful", remote)
	} else {
		log.Printf("api: graph build for %s reported failed", remote)
	}
	w.WriteHeader(http.StatusNoContent)
}

// Decision: resolve the repo and check Enabled before TriggerSync:
// Worker.triggers is an unbounded map keyed by repo ID, so an unvalidated ID
// would grow it without bound.
func (h *Handlers) manualSync(w http.ResponseWriter, r *http.Request) {
	id64, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid repository id")
		return
	}
	repoID := uint(id64)

	var repo db.GitHubRepo
	if err := h.DB.First(&repo, repoID).Error; err != nil {
		writeJSONError(w, http.StatusNotFound,
			"repository not found — reload this page, it may have been removed since it was rendered")
		return
	}
	if !repo.Enabled {
		writeJSONError(w, http.StatusConflict,
			"sync is not enabled for this repository — tick Enabled above first")
		return
	}

	if h.Sync == nil {
		writeJSONError(w, http.StatusServiceUnavailable,
			"GitHub sync is not running on this orchestrator — "+h.githubTokenEnv()+
				" was unset or invalid at startup; set it and restart")
		return
	}

	cooldown := h.ManualSyncCooldown
	if cooldown <= 0 {
		cooldown = defaultManualSyncCooldown
	}
	if repo.LastManualSync != nil {
		if remaining := cooldown - time.Since(*repo.LastManualSync); remaining > 0 {
			retryAfter := int(remaining.Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":            "manual sync is cooling down",
				"retry_after_secs": retryAfter,
			})
			return
		}
	}

	queued := h.Sync.TriggerSync(repoID)

	if err := h.DB.Model(&repo).Updates(map[string]any{"last_manual_sync": time.Now()}).Error; err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued": queued,
	})
}

func enqueuePRIfReady(tx *gorm.DB, ticket db.Ticket) error {
	if ticket.IssueNumber == nil || !ticket.BranchPushed || ticket.Phase != "ready-for-review" {
		return nil
	}
	base := ticket.BaseBranch
	if base == "" {
		base = "main"
	}
	prBody := strings.TrimSpace(ticket.PRBody)
	if closes := fmt.Sprintf("Closes #%d", *ticket.IssueNumber); prBody == "" {
		prBody = closes + "\n\nOpened by Golem."
	} else if !strings.Contains(prBody, closes) {
		prBody += "\n\n" + closes
	}
	payload, err := json.Marshal(ghsync.PRPayload{
		Head:  ticket.Branch,
		Base:  base,
		Title: ticket.Title,
		Body:  prBody,
	})
	if err != nil {
		return fmt.Errorf("marshal pr payload: %w", err)
	}
	if err := ghsync.Enqueue(tx, db.GitHubOutbox{
		TicketID:       ticket.ID,
		Kind:           ghsync.KindPR,
		Payload:        string(payload),
		IdempotencyKey: ghsync.PRKey(ticket.ID),
	}); err != nil {
		return fmt.Errorf("enqueue pr: %w", err)
	}
	return nil
}

func (h *Handlers) branchPushed(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	shem := auth.ShemFromRequest(r)

	var body struct {
		PRBody string `json:"pr_body"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	updates := map[string]any{"branch_pushed": true}
	if strings.TrimSpace(body.PRBody) != "" {
		updates["pr_body"] = body.PRBody
	}

	txErr := h.DB.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&db.Ticket{}).
			Where("id = ? AND assigned_shem = ?", id, shem.ID).
			Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return errNotOwner
		}
		var ticket db.Ticket
		if err := tx.First(&ticket, "id = ?", id).Error; err != nil {
			return fmt.Errorf("reload ticket %s: %w", id, err)
		}
		return enqueuePRIfReady(tx, ticket)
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

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body) //nolint:errcheck
}

func (h *Handlers) githubTokenEnv() string {
	if h.GitHubTokenEnv == "" {
		return defaultGitHubTokenEnv
	}
	return h.GitHubTokenEnv
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
