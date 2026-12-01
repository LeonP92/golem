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
		sqlDB, err := gdb.DB()
		if err != nil {
			return nil, fmt.Errorf("get sql.DB handle for in-memory database: %w", err)
		}
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		sqlDB.SetConnMaxLifetime(0)
	}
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
	if err := gdb.Exec("CREATE UNIQUE INDEX IF NOT EXISTS idx_epic_plan_jobs_active " +
		"ON epic_plan_jobs(epic_id) WHERE status IN ('queued','running')").Error; err != nil {
		return nil, err
	}
	if err := ensureAdmin(gdb); err != nil {
		return nil, err
	}
	return gdb, nil
}

func ensureAdmin(gdb *gorm.DB) error {
	var admins int64
	if err := gdb.Model(&User{}).Where("role = ?", "admin").Count(&admins).Error; err != nil {
		return err
	}
	if admins > 0 {
		return nil
	}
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
	log.Printf("no admin user found; promoted %q (id %d) to admin", first[0].Username, first[0].ID)
	return nil
}

func IsDuplicateKey(err error) bool {
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "unique_violation")
}
