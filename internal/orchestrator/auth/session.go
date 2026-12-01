package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
)

type contextKey string

const sessionUserKey contextKey = "session_user"

const sessionTTL = 7 * 24 * time.Hour
const cookieName = "golem_session"

func CreateSession(gdb *gorm.DB, w http.ResponseWriter, userID uint, secure bool) error {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	token := hex.EncodeToString(raw)
	hash := sha256.Sum256([]byte(token))
	session := db.Session{
		UserID:    userID,
		TokenHash: hex.EncodeToString(hash[:]),
		ExpiresAt: time.Now().Add(sessionTTL),
	}
	if err := gdb.Create(&session).Error; err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		Expires:  session.ExpiresAt,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	return nil
}

// Decision: also stores the session's CSRF token in the context, where
// RequireCSRF and the templates read it; doing it here means a GET that only
// renders the token gets one without the enforcing middleware.
func RequireSession(gdb *gorm.DB) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cookie, err := r.Cookie(cookieName)
			if err != nil {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			hash := sha256.Sum256([]byte(cookie.Value))
			var session db.Session
			if err := gdb.Where("token_hash = ? AND expires_at > ?",
				hex.EncodeToString(hash[:]), time.Now()).
				First(&session).Error; err != nil {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			var user db.User
			if err := gdb.First(&user, session.UserID).Error; err != nil {
				http.Redirect(w, r, "/login", http.StatusFound)
				return
			}
			ctx := context.WithValue(r.Context(), sessionUserKey, &user)
			ctx = context.WithValue(ctx, csrfTokenKey, CSRFTokenForSession(cookie.Value))
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func SessionUser(r *http.Request) *db.User {
	u, _ := r.Context().Value(sessionUserKey).(*db.User)
	return u
}
