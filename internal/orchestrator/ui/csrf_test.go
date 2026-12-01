package ui_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/rbac"
	"github.com/leonp92/golem/internal/orchestrator/ui"
)

func withSession(req *http.Request, cookie *http.Cookie) *http.Request {
	req.AddCookie(cookie)
	req.Header.Set(auth.CSRFHeader, auth.CSRFTokenForSession(cookie.Value))
	return req
}

// Decision: proves the token reaches the browser on every
// session-authenticated page (the meta element the htmx listener reads, and a
// hidden field for pages submitted by ordinary navigation): a server that
// enforces a token the page never renders is an outage.
func TestPagesPublishCSRFToken(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	repo := db.GitHubRepo{RepoRemote: "https://github.com/org/repo",
		Owner: "org", Name: "repo", Enabled: true, Label: "golem"}
	if err := gdb.Create(&repo).Error; err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	ticket := db.Ticket{ID: "csrf-page-1", RepoRemote: "https://github.com/org/repo",
		BaseBranch: "main", Branch: "b", Title: "t", Description: "d", Phase: "unassigned"}
	if err := gdb.Create(&ticket).Error; err != nil {
		t.Fatalf("seed ticket: %v", err)
	}
	user := db.User{Username: "leon", PasswordHash: "x", Role: string(rbac.RoleAdmin)}
	gdb.Create(&user)

	rec := httptest.NewRecorder()
	if err := auth.CreateSession(gdb, rec, user.ID, false); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := rec.Result().Cookies()[0]
	token := auth.CSRFTokenForSession(cookie.Value)

	tmpls, err := ui.LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	h := ui.NewHandlersWithMap(gdb, tmpls, false)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	tests := []struct {
		path           string
		wantHiddenForm bool
	}{
		{path: "/dashboard"},
		{path: "/shems"},
		{path: "/settings/github", wantHiddenForm: true},
		{path: "/tickets/new", wantHiddenForm: true},
		{path: "/tickets/csrf-page-1"},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.AddCookie(cookie)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
			}
			body := w.Body.String()
			if !strings.Contains(body, `<meta name="csrf-token" content="`+token+`">`) {
				t.Error("page does not publish the session's CSRF token in a meta element")
			}
			if tc.wantHiddenForm &&
				!strings.Contains(body, `name="csrf_token" value="`+token+`"`) {
				t.Error("page has a natively-submitted form with no hidden csrf_token field")
			}
		})
	}
}

// Decision: /settings/github is session-authenticated and state-changing, so
// it is reachable by the same injected same-origin form as the ticket action
// dispatcher.
func TestGitHubSettingsSubmit_RequiresCSRFToken(t *testing.T) {
	const formBody = "repo_remote=https://github.com/org/new&enabled=on&label=evil"

	tests := []struct {
		name     string
		token    func(cookie *http.Cookie) string
		wantCode int
	}{
		{name: "no token", token: func(*http.Cookie) string { return "" }, wantCode: http.StatusForbidden},
		{name: "wrong token", token: func(*http.Cookie) string { return "nope" }, wantCode: http.StatusForbidden},
		{
			name:     "correct token",
			token:    func(c *http.Cookie) string { return auth.CSRFTokenForSession(c.Value) },
			wantCode: http.StatusSeeOther,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gdb, err := db.Open(":memory:")
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			user := db.User{Username: "leon", PasswordHash: "x", Role: string(rbac.RoleAdmin)}
			gdb.Create(&user)
			rec := httptest.NewRecorder()
			if err := auth.CreateSession(gdb, rec, user.ID, false); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			cookie := rec.Result().Cookies()[0]

			tmpls, err := ui.LoadTemplates()
			if err != nil {
				t.Fatalf("LoadTemplates: %v", err)
			}
			h := ui.NewHandlersWithMap(gdb, tmpls, false)
			mux := http.NewServeMux()
			h.RegisterRoutes(mux)

			req := httptest.NewRequest(http.MethodPost, "/settings/github",
				strings.NewReader(formBody))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.AddCookie(cookie)
			if tok := tc.token(cookie); tok != "" {
				req.Header.Set(auth.CSRFHeader, tok)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("status = %d, want %d: %s", w.Code, tc.wantCode, w.Body.String())
			}
			var count int64
			gdb.Model(&db.GitHubRepo{}).Count(&count)
			wantRows := int64(0)
			if tc.wantCode == http.StatusSeeOther {
				wantRows = 1
			}
			if count != wantRows {
				t.Errorf("github_repos rows = %d, want %d", count, wantRows)
			}
		})
	}
}

// Decision: applyPhaseLabel strips every golem:* label except the one it
// applies, so a trigger label inside that namespace is removed on the first
// phase transition and the issue leaves its own opt-in filter; the default
// golem and near-misses outside the namespace must keep working.
func TestGitHubSettingsSubmit_RejectsTriggerLabelInGolemNamespace(t *testing.T) {
	tests := []struct {
		name       string
		label      string
		wantCode   int
		wantStored string
	}{
		{name: "default label", label: "golem", wantCode: http.StatusSeeOther, wantStored: "golem"},
		{name: "hyphen near-miss", label: "golem-adjacent", wantCode: http.StatusSeeOther, wantStored: "golem-adjacent"},
		{name: "suffix near-miss", label: "golemite", wantCode: http.StatusSeeOther, wantStored: "golemite"},
		{name: "case near-miss", label: "Golem", wantCode: http.StatusSeeOther, wantStored: "Golem"},
		{name: "colon but not a prefix", label: "team:golem", wantCode: http.StatusSeeOther, wantStored: "team:golem"},
		{name: "unrelated label", label: "needs-triage", wantCode: http.StatusSeeOther, wantStored: "needs-triage"},
		{name: "owned namespace", label: "golem:triage", wantCode: http.StatusBadRequest},
		{name: "owned namespace, a real phase", label: "golem:implement", wantCode: http.StatusBadRequest},
		{name: "owned namespace, bare prefix", label: "golem:", wantCode: http.StatusBadRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gdb, err := db.Open(":memory:")
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			user := db.User{Username: "leon", PasswordHash: "x", Role: string(rbac.RoleAdmin)}
			gdb.Create(&user)
			rec := httptest.NewRecorder()
			if err := auth.CreateSession(gdb, rec, user.ID, false); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			cookie := rec.Result().Cookies()[0]

			tmpls, err := ui.LoadTemplates()
			if err != nil {
				t.Fatalf("LoadTemplates: %v", err)
			}
			h := ui.NewHandlersWithMap(gdb, tmpls, false)
			mux := http.NewServeMux()
			h.RegisterRoutes(mux)

			form := url.Values{}
			form.Set("repo_remote", "https://github.com/org/repo")
			form.Set("enabled", "on")
			form.Set("label", tc.label)
			req := httptest.NewRequest(http.MethodPost, "/settings/github",
				strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, withSession(req, cookie))

			if w.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.wantCode, w.Body.String())
			}

			var repos []db.GitHubRepo
			gdb.Find(&repos)
			if tc.wantCode == http.StatusBadRequest {
				if len(repos) != 0 {
					t.Errorf("a rejected label was still persisted: %+v", repos)
				}
				if !strings.Contains(w.Body.String(), "namespace Golem uses for phase labels") {
					t.Error("rejection gives the operator no visible explanation")
				}
				return
			}
			if len(repos) != 1 {
				t.Fatalf("expected exactly one repo row, got %d", len(repos))
			}
			if repos[0].Label != tc.wantStored {
				t.Errorf("Label = %q, want %q", repos[0].Label, tc.wantStored)
			}
		})
	}
}

// Decision: /logout cleared the session cookie on a GET: img src survives the
// markdown sanitizer by design, so ![](/logout) in an issue body logged the
// operator out on every page load; a state-changing GET reachable from
// untrusted text, so logout is POST-only.
func TestLogoutIsNotReachableByGET(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	user := db.User{Username: "leon", PasswordHash: "x", Role: string(rbac.RoleAdmin)}
	gdb.Create(&user)
	rec := httptest.NewRecorder()
	if err := auth.CreateSession(gdb, rec, user.ID, false); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookie := rec.Result().Cookies()[0]

	tmpls, err := ui.LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates: %v", err)
	}
	h := ui.NewHandlersWithMap(gdb, tmpls, false)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	clearsSession := func(w *httptest.ResponseRecorder) bool {
		for _, c := range w.Result().Cookies() {
			if c.Name == "golem_session" && c.MaxAge < 0 {
				return true
			}
		}
		return false
	}

	tests := []struct {
		name      string
		build     func() *http.Request
		wantClear bool
		why       string
	}{
		{
			name: "GET, as an injected <img src> would issue it",
			build: func() *http.Request {
				req := httptest.NewRequest(http.MethodGet, "/logout", nil)
				req.AddCookie(cookie)
				return req
			},
			wantClear: false,
			why:       "a GET must not change state; this is the shape `![](/logout)` produces",
		},
		{
			name: "POST without a CSRF token",
			build: func() *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/logout", nil)
				req.AddCookie(cookie)
				return req
			},
			wantClear: false,
			why:       "a cross-site POST has the cookie but cannot read the token",
		},
		{
			name: "POST with the session's CSRF token, as the nav form sends it",
			build: func() *http.Request {
				req := httptest.NewRequest(http.MethodPost, "/logout",
					strings.NewReader(url.Values{
						"csrf_token": {auth.CSRFTokenForSession(cookie.Value)},
					}.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.AddCookie(cookie)
				return req
			},
			wantClear: true,
			why:       "the operator must still be able to log out",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, tc.build())
			if got := clearsSession(w); got != tc.wantClear {
				t.Errorf("clears the session = %v, want %v — %s (status %d)",
					got, tc.wantClear, tc.why, w.Code)
			}
		})
	}
}

// Decision: TestLayoutLogoutControlPostsWithAToken keeps the server-side change above
// from breaking the only way an operator logs out. A plain <a href> can no
// longer reach the handler, so the nav control has to be a form.
func TestLayoutLogoutControlPostsWithAToken(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("templates", "layout.html"))
	if err != nil {
		t.Fatalf("read layout.html: %v", err)
	}
	body := string(src)
	if strings.Contains(body, `<a href="/logout"`) {
		t.Error("the nav still links to /logout with an anchor; a GET no longer logs out")
	}
	// Decision: Attribute order and case are the template author's business, so match on
	// the tag's contents rather than one exact spelling — the claim under test
	// is "logging out is a POST form", not "the attributes appear in this
	// order". An earlier version pinned the spelling and broke when RBAC
	// merged a form written the other way round.
	logoutForm := regexp.MustCompile(`(?is)<form[^>]*action="/logout"[^>]*>`)
	tag := logoutForm.FindString(body)
	if tag == "" || !regexp.MustCompile(`(?i)method="post"`).MatchString(tag) {
		t.Error("the nav has no POST form for /logout, so there is no way to log out")
	}
	idx := strings.Index(body, `action="/logout"`)
	if idx == -1 {
		return
	}
	form := body[idx:]
	if end := strings.Index(form, "</form>"); end != -1 {
		form = form[:end]
	}
	if !strings.Contains(form, `name="csrf_token"`) {
		t.Error("the logout form carries no csrf_token field, so RequireCSRF will refuse it")
	}
}
