package rbac

import (
	"net/http"

	"github.com/leonp92/golem/internal/orchestrator/auth"
	"github.com/leonp92/golem/internal/orchestrator/db"
)

type Role string

type Permission string

const (
	RoleAdmin     Role = "admin"
	RoleDeveloper Role = "developer"
)

const (
	PermUserManage   Permission = "user:manage"
	PermShemManage   Permission = "shem:manage"
	PermShemView     Permission = "shem:view"
	PermTicketCreate Permission = "ticket:create"
	PermTicketView   Permission = "ticket:view"
	PermTicketManage Permission = "ticket:manage"
)

// Decision: deny by default: a role absent from the table has no permissions.
var rolePermissions = map[Role][]Permission{
	RoleAdmin: {
		PermUserManage, PermShemManage, PermShemView,
		PermTicketCreate, PermTicketView, PermTicketManage,
	},
	RoleDeveloper: {
		PermShemView, PermTicketCreate, PermTicketView, PermTicketManage,
	},
}

var roleOrder = []Role{RoleAdmin, RoleDeveloper}

func Roles() []Role { return append([]Role(nil), roleOrder...) }

func ParseRole(s string) (Role, bool) {
	r := Role(s)
	if _, ok := rolePermissions[r]; !ok {
		return "", false
	}
	return r, true
}

func Can(u *db.User, p Permission) bool {
	if u == nil {
		return false
	}
	for _, have := range rolePermissions[Role(u.Role)] {
		if have == p {
			return true
		}
	}
	return false
}

func Require(p Permission) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !Can(auth.SessionUser(r), p) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
