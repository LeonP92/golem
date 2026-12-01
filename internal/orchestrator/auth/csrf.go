package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

// Decision: htmx requests get the token from the htmx:configRequest listener
// in layout.html; hand-written fetch() calls set it explicitly.
const CSRFHeader = "X-CSRF-Token"

// Decision: CSRFFormField is the form field name a plain (non-htmx) HTML form carries
// its CSRF token in, for forms submitted by the browser's own navigation
// rather than by JavaScript.
const CSRFFormField = "csrf_token"

// Decision: domain-separates the CSRF token from the session token hash
// stored in db.Session: both are SHA-256 of the same cookie value, so without
// a label a rendered CSRF token would be a usable session-lookup key.
const csrfDerivationLabel = "golem-csrf-v1|"

const csrfTokenKey contextKey = "csrf_token"

// Decision: login is the one state-changing POST that cannot use
// CSRFTokenForSession, because no session exists yet.
const LoginCSRFCookie = "golem_login_csrf"

// Decision: loginCSRFDerivationLabel domain-separates the login token from the session
// token exactly as csrfDerivationLabel does, so a value minted before sign-in
// can never be mistaken for one minted after it.
const loginCSRFDerivationLabel = "golem-login-csrf-v1|"

// Decision: loginCSRFTTL bounds how long a rendered login form stays submittable. Long
// enough that a page left open over a coffee break still works, short enough
// that a nonce captured from a shared machine is not useful tomorrow.
const loginCSRFTTL = 2 * time.Hour

// Decision: only reached for multipart submissions, which the dashboard does
// not make; urlencoded bodies go through ParseForm's own limit.
const maxCSRFFormBytes = 1 << 20

// Decision: derived rather than stored: no new column, migration or second
// store to keep in sync, and it is invalidated the moment the session is. The
// session cookie is HttpOnly so page content cannot read the derivation
// input; an attacker who can only make the browser issue same-origin requests
// cannot compute the token. An empty sessionToken yields an empty token,
// which RequireCSRF rejects, never matches against an empty presented token.
func CSRFTokenForSession(sessionToken string) string {
	if sessionToken == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(csrfDerivationLabel + sessionToken))
	return hex.EncodeToString(sum[:])
}

func CSRFToken(r *http.Request) string {
	t, _ := r.Context().Value(csrfTokenKey).(string)
	return t
}

// Decision: must be installed INSIDE RequireSession, which puts the expected
// token in the context. Safe methods pass untouched. SameSite=Lax is no
// substitute: an injected <form action=/api/...> in the dashboard's markdown
// sink posts same-origin so the cookie is attached; only a secret the
// injected markup cannot read tells the operator's click from a click on an
// attacker's overlay.
func RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			next.ServeHTTP(w, r)
			return
		}

		expected := CSRFToken(r)
		if expected == "" {
			// Decision: No session token to derive from: fail closed rather than
			// comparing "" against a presented "" and passing.
			http.Error(w, "forbidden: missing CSRF token", http.StatusForbidden)
			return
		}

		presented := r.Header.Get(CSRFHeader)
		if presented == "" {
			var err error
			presented, err = csrfTokenFromBody(r)
			if err != nil {
				http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
				return
			}
		}

		if subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) != 1 {
			http.Error(w, "forbidden: invalid CSRF token", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Decision: reads r.PostForm, never r.Form, so a token supplied in the URL
// query cannot satisfy the check with a value the attacker chose. Non-form
// bodies (JSON) must use the header; decoding them here would consume the
// body the handler needs.
func csrfTokenFromBody(r *http.Request) (string, error) {
	ct := r.Header.Get("Content-Type")
	switch {
	case strings.HasPrefix(ct, "application/x-www-form-urlencoded"):
		if err := r.ParseForm(); err != nil {
			return "", err
		}
	case strings.HasPrefix(ct, "multipart/form-data"):
		if err := r.ParseMultipartForm(maxCSRFFormBytes); err != nil {
			return "", err
		}
	default:
		return "", nil
	}
	return r.PostForm.Get(CSRFFormField), nil
}

func CSRFTokenForLogin(nonce string) string {
	if nonce == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(loginCSRFDerivationLabel + nonce))
	return hex.EncodeToString(sum[:])
}

// Decision: re-rendering with a nonce in hand keeps the existing one so two
// tabs do not invalidate each other. The cookie is HttpOnly: the form field
// is rendered server-side, so an attacker who can inject markup cannot read
// the nonce; they can make the browser send the cookie but not learn what
// value to put in the field.
func EnsureLoginCSRF(w http.ResponseWriter, r *http.Request, secure bool) (string, error) {
	if c, err := r.Cookie(LoginCSRFCookie); err == nil && c.Value != "" {
		return CSRFTokenForLogin(c.Value), nil
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	nonce := hex.EncodeToString(raw)
	http.SetCookie(w, &http.Cookie{
		Name:     LoginCSRFCookie,
		Value:    nonce,
		Path:     "/",
		Expires:  time.Now().Add(loginCSRFTTL),
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	return CSRFTokenForLogin(nonce), nil
}

// Decision: reads PostForm, never Form. A missing cookie is a failure: a
// cross-site POST from an attacker's form carries whatever cookies the
// browser holds, but the attacker never caused a login page to be rendered.
func VerifyLoginCSRF(r *http.Request) bool {
	c, err := r.Cookie(LoginCSRFCookie)
	if err != nil || c.Value == "" {
		return false
	}
	expected := CSRFTokenForLogin(c.Value)
	if expected == "" {
		return false
	}
	presented := r.PostForm.Get(CSRFFormField)
	if presented == "" {
		presented = r.Header.Get(CSRFHeader)
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

// Decision: ClearLoginCSRF expires the pre-session nonce. Called once a session exists,
// after which the session-derived token governs every state-changing request
// and leaving the login nonce in place would serve no purpose.
func ClearLoginCSRF(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:    LoginCSRFCookie,
		Value:   "",
		Path:    "/",
		MaxAge:  -1,
		Expires: time.Unix(0, 0),
	})
}
