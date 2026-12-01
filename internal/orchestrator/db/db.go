package db

import (
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func Open(dsn string) (*gorm.DB, error) {
	var dialector gorm.Dialector
	isPostgres := strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://")
	if isPostgres {
		dialector = postgres.Open(dsn)
	} else {
		dialector = sqlite.Open(dsn)
	}
	gdb, err := gorm.Open(dialector, &gorm.Config{})
	if err != nil {
		return nil, err
	}
	if dsn == ":memory:" {
		// Decision: glebarez/sqlite's :memory: DSN has no shared cache: each
		// pooled connection sees a new empty database, so a concurrent caller
		// (ghsync ingest and drain beside the opener) can hit no such table
		// under -race. Pinning the pool to one connection keeps queries on
		// the same database; harmless for tests, never reached in production.
		sqlDB, err := gdb.DB()
		if err != nil {
			return nil, fmt.Errorf("get sql.DB handle for in-memory database: %w", err)
		}
		sqlDB.SetMaxOpenConns(1)
		// Decision: the pin only helps while the single connection is never
		// recycled: SetMaxIdleConns(1) stops idle closing and
		// SetConnMaxLifetime(0) stops closing on age; otherwise it would
		// close the sole connection and silently lose every table.
		sqlDB.SetMaxIdleConns(1)
		sqlDB.SetConnMaxLifetime(0)
	}
	// Decision: WAL lets multiple processes (server and admin CLI) use one
	// database file without exclusive-lock conflicts. Skipped on Postgres,
	// which has no PRAGMA and logged a syntax error every boot; on SQLite a
	// failure is logged, not fatal, as WAL is an optimisation.
	if !isPostgres {
		if err := gdb.Exec("PRAGMA journal_mode=WAL").Error; err != nil {
			log.Printf("db: enable WAL mode: %v", err)
		}
	}
	if err := gdb.AutoMigrate(
		&User{}, &Session{}, &Shem{}, &Ticket{}, &LogEntry{}, &HumanInput{},
		&GitHubRepo{}, &GitHubOutbox{},
		&Epic{}, &EpicPlanRevision{}, &TesterVerdict{}, &EpicIntegrationSlot{},
		&EpicPlanJob{},
	); err != nil {
		return nil, err
	}
	// Decision: One active plan job per epic. AutoMigrate cannot express the partial
	// index, so it is created here; identical on SQLite and Postgres.
	if err := gdb.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_epic_plan_jobs_active " +
		"ON epic_plan_jobs(epic_id) WHERE status IN ('queued','running')").Error; err != nil {
		return nil, err
	}
	if err := ensureAdmin(gdb); err != nil {
		return nil, err
	}
	return gdb, nil
}

// Decision: guarantees a non-empty users table has an admin: AutoMigrate
// backfills existing rows with the developer role, which would lock an
// upgraded deployment out of user management; also recovers a database whose
// last admin was deleted out-of-band. The role name is a literal because db
// must not import rbac, which imports db.
func ensureAdmin(gdb *gorm.DB) error {
	var admins int64
	if err := gdb.Model(&User{}).Where("role = ?", "admin").Count(&admins).Error; err != nil {
		return err
	}
	if admins > 0 {
		return nil
	}
	// Decision: Find rather than First: an empty users table is the normal first-run case,
	// and First would log a spurious "record not found" on every startup.
	var first []User
	if err := gdb.Order("id asc").Limit(1).Find(&first).Error; err != nil {
		return err
	}
	if len(first) == 0 {
		return nil
	}
	if err := gdb.Model(&first[0]).Update("role", "admin").Error; err != nil {
		return err
	}
	// Decision: Log it: this is a privilege grant, and an operator who lost their last
	// admin out-of-band should be able to see where the new one came from.
	log.Printf("no admin user found; promoted %q (id %d) to admin", first[0].Username, first[0].ID)
	return nil
}

// Decision: GORM surfaces gorm.ErrDuplicatedKey for drivers that translate;
// the string checks cover the SQLite and Postgres messages that reach us
// untranslated.
func IsDuplicateKey(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "unique_violation")
}
