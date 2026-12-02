package ui

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"github.com/leonp92/golem/internal/orchestrator/urlnorm"
	"github.com/leonp92/golem/internal/orchestrator/ws"
)

func (h *Handlers) githubSettings(w http.ResponseWriter, r *http.Request) {
	h.renderGitHubSettings(w, r, "")
}

func (h *Handlers) renderGitHubSettings(w http.ResponseWriter, r *http.Request, errMsg string) {
	var repos []db.GitHubRepo
	h.DB.Order("repo_remote asc").Find(&repos)

	known := make(map[string]bool, len(repos))
	for _, rp := range repos {
		known[rp.RepoRemote] = true
	}
	for _, remote := range h.shemsRepos() {
		if known[remote] {
			continue
		}
		owner, name := splitRemote(remote)
		repos = append(repos, db.GitHubRepo{
			RepoRemote: remote, Owner: owner, Name: name, Label: h.defaultLabel(),
		})
	}
	parked, err := ghsync.ParkedRows(h.DB)
	if err != nil {
		log.Printf("ui: load parked outbox rows: %v", err)
	}

	if errMsg != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
	}
	data := h.base(r, "github")
	data["Repos"] = repos
	data["Parked"] = parked
	data["Error"] = errMsg
	h.render(w, r, "github_settings", data)
}

func (h *Handlers) retryParkedOutboxRow(w http.ResponseWriter, r *http.Request) {
	id64, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil || id64 == 0 {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	retried, err := ghsync.RetryParkedRow(h.DB, uint(id64))
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if retried {
		log.Printf("ui: outbox row %d un-parked by an operator", id64)
	}
	http.Redirect(w, r, "/settings/github", http.StatusSeeOther)
}

func (h *Handlers) buildGraph(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	remote := urlnorm.Normalize(r.PostForm.Get("repo_remote"))
	if remote == "" {
		http.Error(w, "repo_remote is required", http.StatusBadRequest)
		return
	}

	repo, err := ghsync.StartGraphBuild(h.DB, remote, time.Now().UTC())
	switch {
	case errors.Is(err, ghsync.ErrGraphBuildRunning):
		h.renderGitHubSettings(w, r, "A graph build is already running for "+repo.Owner+"/"+repo.Name+".")
		return
	case errors.Is(err, ghsync.ErrNoRepo):
		h.renderGitHubSettings(w, r, "Enable that repository before building its graph.")
		return
	case err != nil:
		log.Printf("ui: start graph build for %s: %v", remote, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if h.Hub == nil {
		if ferr := ghsync.FinishGraphBuild(h.DB, remote,
			"the orchestrator has no websocket hub, so no shem could be asked", time.Now().UTC()); ferr != nil {
			log.Printf("ui: recording the unreachable-hub graph build failure: %v", ferr)
		}
		h.renderGitHubSettings(w, r, "No shem connection is available to run the build.")
		return
	}
	h.Hub.Broadcast(remote, ws.WSMessage{Type: "graph_build", Repo: remote})
	log.Printf("ui: graph build requested for %s", remote)
	http.Redirect(w, r, "/settings/github", http.StatusSeeOther)
}

func (h *Handlers) githubSettingsSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	remote := urlnorm.Normalize(r.PostForm.Get("repo_remote"))
	if remote == "" {
		http.Error(w, "repo_remote is required", http.StatusBadRequest)
		return
	}
	label := strings.TrimSpace(r.PostForm.Get("label"))
	if label != "" {
		if err := ghsync.ValidateTriggerLabel(label); err != nil {
			h.renderGitHubSettings(w, r, err.Error())
			return
		}
	}
	owner, name := splitRemote(remote)
	if owner == "" || name == "" {
		h.renderGitHubSettings(w, r,
			"That remote is not a GitHub repository URL. Expected "+
				"https://github.com/<owner>/<repo>.")
		return
	}

	var found []db.GitHubRepo
	if err := h.DB.Where("repo_remote = ?", remote).Limit(1).Find(&found).Error; err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	repo := db.GitHubRepo{RepoRemote: remote, Owner: owner, Name: name, Label: h.defaultLabel()}
	if len(found) > 0 {
		repo = found[0]
	}

	repo.Enabled = r.PostForm.Get("enabled") != ""
	if label != "" {
		repo.Label = label
	}
	if err := h.DB.Save(&repo).Error; err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/settings/github", http.StatusSeeOther)
}

const gitHubHost = "github.com"

func splitRemote(remote string) (string, string) {
	u, err := url.Parse(remote)
	if err != nil {
		return "", ""
	}
	if !strings.EqualFold(u.Hostname(), gitHubHost) {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", ""
	}
	return parts[0], parts[1]
}
