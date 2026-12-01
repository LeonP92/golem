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

// Decision: SyncTrigger requests an immediate ingest pass for one repository. It is
// satisfied by *ghsync.Worker; the interface keeps this package free of a
// dependency on the worker's internals and lets tests substitute a stub.
type SyncTrigger interface {
	TriggerSync(repoID uint) bool
}

// Decision: a defensive fallback so a missing cooldown never degrades into no
// cooldown at all, which would let a held-down button exhaust the hourly
// GitHub rate limit.
const defaultManualSyncCooldown = time.Minute

// Decision: defaultGitHubTokenEnv mirrors config.defaultTokenEnv. It is only ever used
// to name the variable in an error message when Handlers.GitHubTokenEnv was
// not wired; the token itself is never read in this package.
const defaultGitHubTokenEnv = "GOLEM_GITHUB_TOKEN"

// Decision: manual sync is session-authenticated only: it is a deliberate
// human action, and a shem with a valid API key must not drive GitHub
// polling.
func (h *Handlers) RegisterGitHubRoutes(mux *http.ServeMux) {
	mux.Handle("POST /api/github/repos/{id}/sync",
		auth.RequireSession(h.DB)(auth.RequireCSRF(http.HandlerFunc(h.manualSync))))
	mux.Handle("POST /api/tickets/{id}/branch-pushed",
		auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.branchPushed)))
	mux.Handle("POST /api/github/graph-build-result",
		auth.RequireAPIKey(h.DB)(http.HandlerFunc(h.graphBuildResult)))
}

// Decision: deliberately not scoped to the shem's declared repositories: a
// shem that declares a repo can already claim and run its tickets, so a
// tighter check would guard nothing and would break a shem whose declared set
// changed mid-build.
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

// Decision: the repo is resolved and its Enabled flag checked BEFORE
// h.Sync.TriggerSync, in that order: Worker.triggers is an unbounded map
// keyed by repo ID that is never pruned, so an unvalidated ID would let any
// caller grow it without bound. Do not reorder. LastManualSync is stamped
// only once TriggerSync was called. Every refusal answers JSON, since the
// Sync now button's fetch() refuses non-JSON bodies and would render distinct
// failures identically.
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

	// Decision: the remaining causes of a nil Sync are an unset token or a
	// client that failed to initialise, neither fixable from this page; name
	// the variable this deployment reads (github.token_env is configurable).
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

// Decision: whichever of the two events (ready-for-review, branch pushed)
// happens second enqueues; both call sites use ghsync.PRKey so a race yields
// exactly one pull request.
func enqueuePRIfReady(tx *gorm.DB, ticket db.Ticket) error {
	// Decision: only standalone tickets get a pull request; epic children
	// merge into the run's target ref directly and the run-level final pull
	// request is queued by ghsync.EnqueueFinalPR.
	if ticket.IssueNumber == nil || !ticket.BranchPushed || ticket.Phase != "ready-for-review" {
		return nil
	}
	base := ticket.BaseBranch
	if base == "" {
		base = "main"
	}
	// Decision: the closing reference is guaranteed here rather than trusted
	// to the generator: the issue auto-closing on merge is load-bearing.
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

	// Decision: a decode failure is treated as no body rather than a bad
	// request: withholding the pull request over a missing description would
	// be the wrong trade, since the branch is pushed and the work done.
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

// Decision: the fallback matters: a Handlers built without the field wired
// must still name the variable right for deployments that did not rename it.
func (h *Handlers) githubTokenEnv() string {
	if h.GitHubTokenEnv == "" {
		return defaultGitHubTokenEnv
	}
	return h.GitHubTokenEnv
}

// Decision: the error key is the one the 429 cooldown response uses, so the
// page has a single place to look.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
