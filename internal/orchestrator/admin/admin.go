package admin

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/rbac"
	"gorm.io/gorm"
)

var ErrLastAdmin = errors.New("refusing to leave the orchestrator with no admin user")

var ErrUnknownRole = errors.New("unknown role")

var ErrWeakPassword = errors.New("password too weak")

var ErrWrongPassword = errors.New("current password is incorrect")

// Decision: enforced at every entry point (CLI, HTTP form,
// GOLEM_ADMIN_PASSWORD env var).
const MinPasswordLen = 8

// Decision: the single source of truth so the UI, CLI and env-var seed cannot
// drift.
func ValidatePassword(pass string) error {
	if len(pass) < MinPasswordLen {
		return fmt.Errorf("%w: must be at least %d characters", ErrWeakPassword, MinPasswordLen)
	}
	return nil
}

func wouldOrphanAdmins(gdb *gorm.DB, u db.User) (bool, error) {
	if u.Role != string(rbac.RoleAdmin) {
		return false, nil
	}
	var admins int64
	err := gdb.Model(&db.User{}).Where("role = ?", string(rbac.RoleAdmin)).Count(&admins).Error
	return admins <= 1, err
}

func roleList() string {
	names := make([]string, 0, len(rbac.Roles()))
	for _, r := range rbac.Roles() {
		names = append(names, string(r))
	}
	return strings.Join(names, ", ")
}

func UsersAdd(gdb *gorm.DB, username, role string) error {
	parsed, ok := rbac.ParseRole(role)
	if !ok {
		return fmt.Errorf("%w %q (valid: %s)", ErrUnknownRole, role, roleList())
	}
	var pass []byte
	if env := os.Getenv("GOLEM_ADMIN_PASSWORD"); env != "" {
		pass = []byte(env)
	} else {
		fmt.Printf("Password for %s: ", username)
		var err error
		pass, err = term.ReadPassword(int(os.Stdin.Fd()))
		if err != nil {
			return err
		}
		fmt.Println()
	}
	if err := ValidatePassword(string(pass)); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword(pass, bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	return gdb.Create(&db.User{Username: username, PasswordHash: string(hash), Role: string(parsed)}).Error
}

func UsersList(gdb *gorm.DB) ([]db.User, error) {
	var users []db.User
	return users, gdb.Order("username asc").Find(&users).Error
}

func UsersSetRole(gdb *gorm.DB, username, role string) error {
	parsed, ok := rbac.ParseRole(role)
	if !ok {
		return fmt.Errorf("%w %q (valid: %s)", ErrUnknownRole, role, roleList())
	}
	var user db.User
	if err := gdb.Where("username = ?", username).First(&user).Error; err != nil {
		return err
	}
	if parsed == rbac.Role(user.Role) {
		return nil
	}
	if orphan, err := wouldOrphanAdmins(gdb, user); err != nil {
		return err
	} else if orphan {
		return ErrLastAdmin
	}
	return gdb.Model(&user).Update("role", string(parsed)).Error
}

// Decision: hard-deletes the user along with their sessions so access is
// revoked immediately; refuses to remove the last admin.
func UsersRemove(gdb *gorm.DB, username string) error {
	var user db.User
	if err := gdb.Where("username = ?", username).First(&user).Error; err != nil {
		return err
	}
	if orphan, err := wouldOrphanAdmins(gdb, user); err != nil {
		return err
	} else if orphan {
		return ErrLastAdmin
	}
	if err := gdb.Where("user_id = ?", user.ID).Delete(&db.Session{}).Error; err != nil {
		return err
	}
	return gdb.Delete(&user).Error
}

func ShemsAdd(gdb *gorm.DB, name string) error {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	key := hex.EncodeToString(raw)
	hash, err := bcrypt.GenerateFromPassword([]byte(key), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := gdb.Create(&db.Shem{
		Name:       name,
		APIKeyHash: string(hash),
		Repos:      "[]",
		Status:     "offline",
	}).Error; err != nil {
		return err
	}
	fmt.Printf("API key for %s (shown once): %s\n", name, key)
	return nil
}

func ShemsAddOrUpdate(gdb *gorm.DB, name, key string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(key), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	var shem db.Shem
	err = gdb.Where("name = ?", name).First(&shem).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return gdb.Create(&db.Shem{Name: name, APIKeyHash: string(hash), Repos: "[]", Status: "offline"}).Error
	}
	if err != nil {
		return err
	}
	return gdb.Model(&shem).Update("api_key_hash", string(hash)).Error
}

func UsersAddOrUpdate(gdb *gorm.DB, username, password, role string) error {
	parsed, ok := rbac.ParseRole(role)
	if !ok {
		return fmt.Errorf("%w %q (valid: %s)", ErrUnknownRole, role, roleList())
	}
	if err := ValidatePassword(password); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	var user db.User
	err = gdb.Where("username = ?", username).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return gdb.Create(&db.User{Username: username, PasswordHash: string(hash), Role: string(parsed)}).Error
	}
	if err != nil {
		return err
	}
	return gdb.Model(&user).Updates(map[string]any{
		"password_hash": string(hash),
		"role":          string(parsed),
	}).Error
}

func ShemsRemove(gdb *gorm.DB, name string) error {
	return gdb.Where("name = ?", name).Delete(&db.Shem{}).Error
}

// Decision: sessions are not revoked so the caller stays signed in on the
// device they used to change it.
func ChangePassword(gdb *gorm.DB, userID uint, oldPass, newPass string) error {
	var user db.User
	if err := gdb.First(&user, userID).Error; err != nil {
		return err
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(oldPass)); err != nil {
		return ErrWrongPassword
	}
	if err := ValidatePassword(newPass); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPass), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	return gdb.Model(&user).Update("password_hash", string(hash)).Error
}

var ErrRepoInUse = errors.New("repo still has tickets")

// Decision: the settings page shows the union of these rows and the remotes
// registered shems declare; only rows are removable, since a declared remote
// returns on the shem's next registration.
func ReposList(gdb *gorm.DB) ([]db.GitHubRepo, error) {
	var repos []db.GitHubRepo
	err := gdb.Order("id asc").Find(&repos).Error
	return repos, err
}

// Decision: refuses while tickets from that repo exist unless force is set:
// they keep their issue_number and repo_remote and the claim predicates
// require a matching approval, so deleting the row underneath leaves work
// that can never sync. The caller is told the count.
func ReposRemove(gdb *gorm.DB, remote string, force bool) error {
	// Decision: Find rather than First: "no such repo" is ordinary, and First
	// logs a scary record-not-found line at error level. Same reasoning as
	// ensureAdmin in the db package.
	var found []db.GitHubRepo
	if err := gdb.Where("repo_remote = ?", remote).Limit(1).Find(&found).Error; err != nil {
		return err
	}
	if len(found) == 0 {
		return fmt.Errorf("no repo row for %q (a remote a shem declares has no row until you save its settings)", remote)
	}

	var tickets int64
	if err := gdb.Model(&db.Ticket{}).Where("repo_remote = ?", remote).Count(&tickets).Error; err != nil {
		return err
	}
	if tickets > 0 && !force {
		return fmt.Errorf("%w: %d ticket(s) came from %s; re-run with --force to remove it anyway",
			ErrRepoInUse, tickets, remote)
	}

	return gdb.Transaction(func(tx *gorm.DB) error {
		// Decision: outbox rows are keyed by ticket, so they are cleared via
		// the remote's tickets; left behind they would retry forever against
		// settings that no longer exist.
		var ticketIDs []string
		if err := tx.Model(&db.Ticket{}).Where("repo_remote = ?", remote).
			Pluck("id", &ticketIDs).Error; err != nil {
			return err
		}
		if len(ticketIDs) > 0 {
			if err := tx.Where("ticket_id IN ?", ticketIDs).
				Delete(&db.GitHubOutbox{}).Error; err != nil {
				return err
			}
		}
		return tx.Where("repo_remote = ?", remote).Delete(&db.GitHubRepo{}).Error
	})
}
