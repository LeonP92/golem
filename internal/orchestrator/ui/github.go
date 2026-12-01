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

// Decision: repos are discovered from registered shems, so a repo appears as
// soon as a shem serving it registers; enabling sync stays a deliberate human
// action. A repo with no db.GitHubRepo row is shown as a disabled placeholder
// with ID 0, which the template keeps from offering Sync now (POST .../0/sync
// would 404).
func (h *Handlers) githubSettings(w http.ResponseWriter, r *http.Request) {
	h.renderGitHubSettings(w, r, "")
}

// Decision: errMsg != empty also switches the response to 400: a rejected
// submission must not look successful to anything reading the status code.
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
	// Decision: parked outbox rows are rendered here because this is the only
	// page about the GitHub integration; they were rendered nowhere, so a
	// parked write was lost behind one log line. A failure to load them
	// degrades to an empty list rather than blanking the page.
	parked, err := ghsync.ParkedRows(h.DB)
	if err != nil {
		log.Printf("ui: load parked outbox rows: %v", err)
	}

	if errMsg != "" {
		// Decision: Content-Type must be set before WriteHeader, or render's own
		// Set() lands after the headers have already gone out.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
	}
	// Decision: built from h.base like every other page: it supplies the
	// identity and permission flags the nav gates its controls on; a literal
	// map lost an admin's Users link and account menu with no error.
	data := h.base(r, "github")
	data["Repos"] = repos
	data["Parked"] = parked
	data["Error"] = errMsg
	h.render(w, r, "github_settings", data)
}

// Decision: nothing else resets GitHubOutbox.Attempts, so without this a
// parked row was undeliverable for the life of the deployment. An unknown or
// already-retried id redirects rather than erroring: the button is rendered
// from a possibly stale list and a double click must not look like a fault.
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

// Decision: the orchestrator cannot build the graph itself, only the shem has
// the checkout: the button claims the slot in the database and pushes a
// message over the websocket; Hub.Broadcast targets shems by declared repos.
// Fire and record, not fire and forget: a build takes minutes and there is no
// ticket to stream into, so the outcome lands on the repo row.
func (h *Handlers) buildGraph(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	// Decision: PostForm, not FormValue: nothing here should be settable from a link.
	remote := urlnorm.Normalize(r.PostForm.Get("repo_remote"))
	if remote == "" {
		http.Error(w, "repo_remote is required", http.StatusBadRequest)
		return
	}

	repo, err := ghsync.StartGraphBuild(h.DB, remote, time.Now().UTC())
	switch {
	case errors.Is(err, ghsync.ErrGraphBuildRunning):
		// Decision: Not an error worth a page: the operator double-clicked, or a
		// colleague got there first. The row already says it is building.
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
		// Decision: Recorded as failed rather than left reading "building…" for the
		// timeout: nothing is going to pick this up.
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
	// Decision: r.PostForm, not r.FormValue: ParseForm merges the URL query
	// into r.Form for a POST, and nothing here should be settable from a
	// link.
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
	// Decision: an empty pair means the remote is not a github.com repository
	// URL; refuse rather than store: Owner and Name are interpolated into
	// GitHub API paths, so a guess would make the sync loop act on some other
	// repository.
	owner, name := splitRemote(remote)
	if owner == "" || name == "" {
		h.renderGitHubSettings(w, r,
			"That remote is not a GitHub repository URL. Expected "+
				"https://github.com/<owner>/<repo>.")
		return
	}

	// Decision: Find rather than First: no row yet is the NORMAL case (every
	// first save of a shem-declared repo), and First logs a red
	// record-not-found at error level at the moment it worked.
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

// Decision: the only host whose repositories this integration can act on:
// there is no GitHub Enterprise support, the API client talks to
// api.github.com unconditionally.
const gitHubHost = "github.com"

// Decision: anything but a github.com repository URL yields empty strings,
// which callers treat as cannot-be-synced. Owner and Name are interpolated
// into GitHub API paths, so they decide which repository is read and written.
// It used to take the last two path segments of any string, so a look-alike
// host (github.com.evil.example/acme/widgets) produced a plausible pair and
// the orchestrator synced the github.com repository of that name, one the
// operator never named; parsing the URL and requiring an exact host closes
// that and the wrong-repository shapes (tree/main, github.com/acme).
func splitRemote(remote string) (string, string) {
	u, err := url.Parse(remote)
	if err != nil {
		return "", ""
	}
	// Decision: Hostname() drops :port and IPv6 brackets, so
	// https://github.com:443/acme/widgets matches while
	// github.com.evil.example does not.
	if !strings.EqualFold(u.Hostname(), gitHubHost) {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	// Decision: exactly owner/name: fewer cannot address a repository; more
	// means a URL to something inside one, and picking two segments guesses
	// at the repository.
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", ""
	}
	return parts[0], parts[1]
}
