// Decision: the policy is deliberately a compile-time table rather than a
// policy engine; Can is the single seam to swap if policy ever needs to be
// runtime-editable.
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
	PermUserManage Permission = "user:manage"
	// Decision: guards registering and removing shems, which is how
	// repositories enter the system; no HTTP route requires it yet (shems
	// register via CLI and API key, which carry no session role); it exists
	// so the admin/developer split is in the table rather than implied.
	PermShemManage   Permission = "shem:manage"
	PermShemView     Permission = "shem:view"
	PermTicketCreate Permission = "ticket:create"
	PermTicketView   Permission = "ticket:view"
	PermTicketManage Permission = "ticket:manage"
)

// Decision: the single source of truth: adding a role means adding an entry
// here and nothing else; deny by default, a role absent from the map has zero
// permissions.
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

// Decision: ParseRole validates a role string against the table. It is exact-match and
// case-sensitive; every write path (CLI, UI form, auto-provision) must call it.
func ParseRole(s string) (Role, bool) {
	r := Role(s)
	if _, ok := rolePermissions[r]; !ok {
		return "", false
	}
	return r, true
}

// Decision: Can reports whether u holds permission p. A nil user or a role that is not
// in the table (e.g. hand-edited in the database) holds nothing.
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

// Decision: must be applied inside auth.RequireSession; a nil context user
// means the route was mis-wired and is refused rather than passed through.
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
