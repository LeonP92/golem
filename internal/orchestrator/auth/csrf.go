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

const CSRFHeader = "X-CSRF-Token"

const CSRFFormField = "csrf_token"

// Decision: domain-separates the CSRF token from the session token hash: both
// derive from the same cookie, so without a label a rendered token would be a
// usable session-lookup key.
const csrfDerivationLabel = "golem-csrf-v1|"

const csrfTokenKey contextKey = "csrf_token"

const LoginCSRFCookie = "golem_login_csrf"

const loginCSRFDerivationLabel = "golem-login-csrf-v1|"

const loginCSRFTTL = 2 * time.Hour

const maxCSRFFormBytes = 1 << 20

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

func RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			next.ServeHTTP(w, r)
			return
		}

		expected := CSRFToken(r)
		if expected == "" {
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

func ClearLoginCSRF(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:    LoginCSRFCookie,
		Value:   "",
		Path:    "/",
		MaxAge:  -1,
		Expires: time.Unix(0, 0),
	})
}
