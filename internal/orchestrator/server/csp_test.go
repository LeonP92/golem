package server_test

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"golang.org/x/crypto/bcrypt"

	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/server"
	"github.com/leonp92/golem/internal/orchestrator/sse"
	"github.com/leonp92/golem/internal/orchestrator/ui"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
)

// Decision: a narrow pin of the inline script count; users.html's handlers
// moved from onclick= to addEventListener because the policy grants no
// unsafe-inline. Scans ui.TemplateFS(), the embedded filesystem the renderer
// uses. It does NOT prove the hashes authorize what a browser receives:
// TestCSPAuthorizesEveryRenderedInlineScript does.
func TestTemplateScanFindsExactlyEightInlineScripts(t *testing.T) {
	hashes, err := server.InlineScriptHashes(ui.TemplateFS())
	if err != nil {
		t.Fatalf("InlineScriptHashes: %v", err)
	}
	if len(hashes) != 8 {
		t.Errorf("found %d distinct inline scripts, want 8 (Amendment 4's six, plus users.html and epic_detail.html): %v", len(hashes), hashes)
	}
}

// Decision: the load-bearing test: an earlier version built a policy from
// InlineScriptHashes and asserted it contained them, which is tautological
// and could not catch html/template eliding JS comments (4 of 6 scripts
// hashed from the wrong bytes and blocked). This stands up server.Routes()
// over a real in-memory DB, fetches real pages, independently extracts the
// inline script bytes actually served (with regexes defined here: the scanner
// under test must not do the checking), hashes them directly and asserts each
// is authorized by the CSP header on the same response.
func TestCSPAuthorizesEveryRenderedInlineScript(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}

	passwordHash, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	user := db.User{Username: "admin", PasswordHash: string(passwordHash)}
	if err := gdb.Create(&user).Error; err != nil {
		t.Fatalf("create user: %v", err)
	}
	// Decision: A shem registered with a repo makes /tickets/new's AvailableRepos
	// non-empty, which is what puts that page's inline <script> (inside
	// {{if .AvailableRepos}}) on the page at all.
	shem := db.Shem{Name: "shem1", APIKeyHash: "x", Repos: `["https://github.com/example/repo.git"]`}
	if err := gdb.Create(&shem).Error; err != nil {
		t.Fatalf("create shem: %v", err)
	}
	ticket := db.Ticket{
		RepoRemote:  "https://github.com/example/repo.git",
		BaseBranch:  "main",
		Title:       "test ticket",
		Branch:      "golem/test-ticket",
		Description: "desc",
		Phase:       "unassigned",
	}
	if err := gdb.Create(&ticket).Error; err != nil {
		t.Fatalf("create ticket: %v", err)
	}

	srv := server.New(gdb, ws.NewHub(), sse.NewBroker(), false, "")
	srv.CSPMode = "enforce"
	handler := srv.Routes()

	sessionRec := httptest.NewRecorder()
	if err := auth.CreateSession(gdb, sessionRec, user.ID, false); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	cookies := sessionRec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("CreateSession set no session cookie")
	}
	sessionCookie := cookies[0]

	// Decision: Deliberately re-declared here rather than exported from csp.go: this
	// test's job is to check csp.go's output against an independently
	// derived view of what's actually on the page.
	inlineScriptRE := regexp.MustCompile(`(?is)<script([^>]*)>(.*?)</script>`)
	srcAttrRE := regexp.MustCompile(`(?i)\bsrc\s*=`)

	pages := []string{
		"/login",
		"/dashboard",
		"/shems",
		"/tickets/new",
		"/settings/github",
		"/tickets/" + ticket.ID,
	}

	for _, path := range pages {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.AddCookie(sessionCookie)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("GET %s: status = %d, want 200 (body: %s)", path, w.Code, w.Body.String())
			}
			policy := w.Header().Get("Content-Security-Policy")
			if policy == "" {
				t.Fatalf("GET %s: no Content-Security-Policy header on the response", path)
			}

			body := w.Body.Bytes()
			matches := inlineScriptRE.FindAllSubmatch(body, -1)
			checked := 0
			for _, m := range matches {
				attrs, scriptBody := m[1], m[2]
				if srcAttrRE.Match(attrs) {
					continue
				}
				checked++
				sum := sha256.Sum256(scriptBody)
				token := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
				if !strings.Contains(policy, token) {
					t.Errorf("GET %s: rendered inline <script> (%d bytes) hashes to %s, "+
						"which is NOT in the response's own Content-Security-Policy header "+
						"— this script is silently blocked in enforce mode\npolicy: %s",
						path, len(scriptBody), token, policy)
				}
			}
			if checked == 0 {
				t.Errorf("GET %s: found no inline <script> blocks in the response body — "+
					"the page didn't render the way this test expected, so it isn't "+
					"actually checking anything", path)
			}
		})
	}
}

// Decision: guards the prerequisite: a single native inline handler would
// force script-src unsafe-inline and re-permit the injected <img onerror=...>
// vector. hx-on::after-request is htmx's own attribute, not a native handler,
// and is covered by unsafe-eval. Scans ui.TemplateFS(), what is embedded and
// served.
func TestNoNativeInlineEventHandlers(t *testing.T) {
	handlerRE := regexp.MustCompile(`\son(change|click|load|error|submit|input|focus|blur)=`)
	fsys := ui.TemplateFS()
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(name, ".html") {
			return nil
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		if m := handlerRE.FindString(string(data)); m != "" {
			t.Errorf("%s: found native inline event handler %q", name, m)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk template FS: %v", err)
	}
}

func TestInlineScriptHashes_NilFSReturnsError(t *testing.T) {
	hashes, err := server.InlineScriptHashes(nil)
	if err == nil {
		t.Fatal("want error for a nil fs.FS, got nil")
	}
	if len(hashes) != 0 {
		t.Errorf("want no hashes alongside an error, got %v", hashes)
	}
}

type brokenFS struct{ err error }

func (b brokenFS) Open(string) (fs.File, error) { return nil, b.err }

func TestInlineScriptHashes_WalkErrorReturnsError(t *testing.T) {
	hashes, err := server.InlineScriptHashes(brokenFS{err: errors.New("boom")})
	if err == nil {
		t.Fatal("want error when the filesystem can't be walked, got nil")
	}
	if len(hashes) != 0 {
		t.Errorf("want no hashes alongside an error, got %v", hashes)
	}
}

// Decision: only a script WITHOUT src is hashed, over the exact bytes with no
// trimming (for a comment-free body rendering is a no-op); fstest.MapFS
// stands in for the template tree.
func TestInlineScriptHashes_ExactBytesAndSrcSkip(t *testing.T) {
	const inlineBody = "\n  console.log('hi');\n  var x = 1;\n"
	page := "<html><head>" +
		`<script src="https://cdn.example.com/lib.js"></script>` +
		"<script>" + inlineBody + "</script>" +
		"</head></html>"
	fsys := fstest.MapFS{
		"templates/page.html": &fstest.MapFile{Data: []byte(page)},
	}

	hashes, err := server.InlineScriptHashes(fsys)
	if err != nil {
		t.Fatalf("InlineScriptHashes: %v", err)
	}
	if len(hashes) != 1 {
		t.Fatalf("want exactly 1 hash (the external <script src> must be skipped), got %d: %v", len(hashes), hashes)
	}

	sum := sha256.Sum256([]byte(inlineBody))
	want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if hashes[0] != want {
		t.Errorf("hash = %s, want %s (exact unmodified bytes)", hashes[0], want)
	}
}

// Decision: Browsers hash a script after the HTML parser turns CRLF and lone CR into
// LF, so a CRLF checkout must hash the same as an LF one.
func TestInlineScriptHashes_NormalizesNewlines(t *testing.T) {
	const lf = "\n  var x = 1;\n  var y = 2;\n"
	for name, body := range map[string]string{
		"crlf": "\r\n  var x = 1;\r\n  var y = 2;\r\n",
		"cr":   "\r  var x = 1;\r  var y = 2;\r",
	} {
		fsys := fstest.MapFS{
			"templates/page.html": &fstest.MapFile{Data: []byte("<script>" + body + "</script>")},
		}
		hashes, err := server.InlineScriptHashes(fsys)
		if err != nil {
			t.Fatalf("%s: InlineScriptHashes: %v", name, err)
		}
		sum := sha256.Sum256([]byte(lf))
		want := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
		if len(hashes) != 1 || hashes[0] != want {
			t.Errorf("%s: hashes = %v, want [%s]", name, hashes, want)
		}
	}
}

// Decision: html/template elides JS comments while rendering (a line comment
// is dropped; a block comment collapses to a space or a newline), so source
// and served bytes differ; hashing the source silently blocks the script in
// enforce mode. Expected rendered values were confirmed against
// html/template's actual output.
func TestInlineScriptHashes_HashesRenderedBytesNotSourceBytes(t *testing.T) {
	tests := []struct {
		name     string
		src      string
		rendered string
	}{
		{
			name:     "line comment is dropped, trailing newline kept",
			src:      "var x = 1; // line comment\nvar y = 2;",
			rendered: "var x = 1; \nvar y = 2;",
		},
		{
			name:     "block comment spanning a line break collapses to one newline",
			src:      "var x = 1;\n/* block\ncomment */\nvar y = 2;",
			rendered: "var x = 1;\n\n\nvar y = 2;",
		},
		{
			name:     "single-line block comment collapses to one space",
			src:      "var x = 1; /* single line block */ var y = 2;",
			rendered: "var x = 1;   var y = 2;",
		},
		{
			name:     "// inside a string literal is not a comment and is preserved",
			src:      "var a = 'not // a comment';",
			rendered: "var a = 'not // a comment';",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"templates/page.html": &fstest.MapFile{Data: []byte("<html><script>" + tt.src + "</script></html>")},
			}
			hashes, err := server.InlineScriptHashes(fsys)
			if err != nil {
				t.Fatalf("InlineScriptHashes: %v", err)
			}
			if len(hashes) != 1 {
				t.Fatalf("want 1 hash, got %d: %v", len(hashes), hashes)
			}

			wantSum := sha256.Sum256([]byte(tt.rendered))
			want := "'sha256-" + base64.StdEncoding.EncodeToString(wantSum[:]) + "'"
			if hashes[0] != want {
				t.Errorf("hash = %s, want %s (sha256 of the RENDERED bytes %q)", hashes[0], want, tt.rendered)
			}

			if tt.src != tt.rendered {
				srcSum := sha256.Sum256([]byte(tt.src))
				srcHash := "'sha256-" + base64.StdEncoding.EncodeToString(srcSum[:]) + "'"
				if hashes[0] == srcHash {
					t.Errorf("hash matches the SOURCE bytes %q instead of the rendered bytes — this is exactly the fix round 2 regression", tt.src)
				}
			}
		})
	}
}

// Decision: a template action in the body makes the hash request-dependent so
// it would be silently blocked on every request; in the opening tag's
// attributes it is sharper: renderScriptBody slices the rendered output at
// the source tag's length, so it would produce a wrong hash with a nil error
// unless attrs are rejected first. Both must fail loudly.
func TestInlineScriptHashes_RejectsScriptWithTemplateAction(t *testing.T) {
	tests := []struct {
		name string
		html string
	}{
		{
			name: "template action in the script body",
			html: "<html><script>var csrf = '{{.CSRFToken}}';</script></html>",
		},
		{
			name: "template action in the opening tag's attributes",
			html: `<html><script nonce="{{.Nonce}}">doThing();</script></html>`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"templates/page.html": &fstest.MapFile{Data: []byte(tt.html)},
			}
			hashes, err := server.InlineScriptHashes(fsys)
			if err == nil {
				t.Fatal("want error for an inline <script> containing a template action, got nil")
			}
			if len(hashes) != 0 {
				t.Errorf("want no hashes alongside an error, got %v", hashes)
			}
			if !strings.Contains(err.Error(), "{{") {
				t.Errorf("error should name the offending \"{{\", got: %v", err)
			}
		})
	}
}

// Decision: HTML terminates a script at </script followed by any of tab,
// newline, formfeed, space, / , > or =; </script > is one a browser honors
// that the regex does not, the silent under-production this check exists to
// catch.
func TestInlineScriptHashes_NonStandardClosingTagErrors(t *testing.T) {
	fsys := fstest.MapFS{
		"templates/page.html": &fstest.MapFile{Data: []byte("<html><script>doThing();</script ></html>")},
	}
	hashes, err := server.InlineScriptHashes(fsys)
	if err == nil {
		t.Fatal("want error when a <script> is closed with a non-literal-'</script>' terminator, got nil")
	}
	if len(hashes) != 0 {
		t.Errorf("want no hashes alongside an error, got %v", hashes)
	}
}

func TestInlineScriptHashes_WalksPartialsSubdirectory(t *testing.T) {
	partial := "<div><script>doPartialThing();</script></div>"
	fsys := fstest.MapFS{
		"templates/partials/widget.html": &fstest.MapFile{Data: []byte(partial)},
	}

	hashes, err := server.InlineScriptHashes(fsys)
	if err != nil {
		t.Fatalf("InlineScriptHashes: %v", err)
	}
	if len(hashes) != 1 {
		t.Fatalf("want 1 hash from templates/partials, got %d: %v", len(hashes), hashes)
	}
}

func TestInlineScriptHashes_IgnoresNonHTMLFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"templates/notes.txt": &fstest.MapFile{Data: []byte("<script>should not be scanned</script>")},
		"templates/page.html": &fstest.MapFile{Data: []byte("<html><script>real();</script></html>")},
	}

	hashes, err := server.InlineScriptHashes(fsys)
	if err != nil {
		t.Fatalf("InlineScriptHashes: %v", err)
	}
	if len(hashes) != 1 {
		t.Fatalf("want 1 hash (only the .html file scanned), got %d: %v", len(hashes), hashes)
	}
}

func TestInlineScriptHashes_Deterministic(t *testing.T) {
	fsys := ui.TemplateFS()
	first, err := server.InlineScriptHashes(fsys)
	if err != nil {
		t.Fatalf("InlineScriptHashes (first): %v", err)
	}
	second, err := server.InlineScriptHashes(fsys)
	if err != nil {
		t.Fatalf("InlineScriptHashes (second): %v", err)
	}
	if strings.Join(first, ",") != strings.Join(second, ",") {
		t.Errorf("InlineScriptHashes is not deterministic:\n  first:  %v\n  second: %v", first, second)
	}
	for i := 1; i < len(first); i++ {
		if first[i-1] > first[i] {
			t.Errorf("hashes not sorted: %v", first)
			break
		}
	}
}

func TestBuildPolicy(t *testing.T) {
	tests := []struct {
		name    string
		hashes  []string
		wantAll []string
	}{
		{
			name:   "no inline scripts",
			hashes: nil,
			wantAll: []string{
				"default-src 'self'",
				"script-src 'self' 'unsafe-eval'",
				"style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net",
				"img-src 'self' data: https:",
				"font-src 'self' data:",
				"connect-src 'self' https://api.iconify.design https://api.simplesvg.com https://api.unisvg.com",
				"base-uri 'self'",
				"form-action 'self'",
				"frame-ancestors 'none'",
				"object-src 'none'",
				"https://cdn.tailwindcss.com",
				"https://unpkg.com",
				"https://cdn.jsdelivr.net",
				"https://code.iconify.design",
			},
		},
		{
			name:   "inline script hashes are threaded into script-src",
			hashes: []string{"'sha256-AAAA'", "'sha256-BBBB'"},
			wantAll: []string{
				"'sha256-AAAA'",
				"'sha256-BBBB'",
				"script-src 'self' 'unsafe-eval' 'sha256-AAAA' 'sha256-BBBB'",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := server.BuildPolicy(tt.hashes)
			for _, want := range tt.wantAll {
				if !strings.Contains(policy, want) {
					t.Errorf("policy missing %q\nfull policy: %s", want, policy)
				}
			}
			scriptSrc := policy[strings.Index(policy, "script-src"):]
			if end := strings.Index(scriptSrc, ";"); end != -1 {
				scriptSrc = scriptSrc[:end]
			}
			if strings.Contains(scriptSrc, "'unsafe-inline'") {
				t.Error("script-src must never contain 'unsafe-inline'")
			}
		})
	}
}

func TestCSPMiddleware(t *testing.T) {
	const policy = "default-src 'self'"

	tests := []struct {
		name           string
		mode           string
		wantEnforce    string
		wantReportOnly string
	}{
		{name: "enforce", mode: "enforce", wantEnforce: policy},
		{name: "report-only", mode: "report-only", wantReportOnly: policy},
		{name: "off", mode: "off"},
		{name: "empty mode defaults to enforce", mode: "", wantEnforce: policy},
		{name: "unrecognized mode defaults to enforce", mode: "bogus", wantEnforce: policy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			handler := server.CSPMiddleware(policy, tt.mode)(next)

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)

			if got := rec.Header().Get("Content-Security-Policy"); got != tt.wantEnforce {
				t.Errorf("Content-Security-Policy = %q, want %q", got, tt.wantEnforce)
			}
			if got := rec.Header().Get("Content-Security-Policy-Report-Only"); got != tt.wantReportOnly {
				t.Errorf("Content-Security-Policy-Report-Only = %q, want %q", got, tt.wantReportOnly)
			}
			if tt.mode == "off" {
				if rec.Header().Get("Content-Security-Policy") != "" || rec.Header().Get("Content-Security-Policy-Report-Only") != "" {
					t.Error("mode=off must set neither CSP header")
				}
			}
			if rec.Code != http.StatusOK {
				t.Errorf("next handler was not called: got status %d", rec.Code)
			}
		})
	}
}
