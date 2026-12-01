package ghsync_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
)

type statement struct {
	sql string
	err error
}

type sqlRecorder struct {
	logger.Interface
	mu   sync.Mutex
	seen []statement
}

func (r *sqlRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), err error) {
	sql, _ := fc()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, statement{sql: sql, err: err})
}

func (r *sqlRecorder) inserts() []statement {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []statement
	for _, s := range r.seen {
		if strings.Contains(strings.ToUpper(s.sql), "INSERT INTO") &&
			strings.Contains(s.sql, "git_hub_outboxes") {
			out = append(out, s)
		}
	}
	return out
}

// Decision: Enqueue must not let the database RAISE on a duplicate key: on
// PostgreSQL a raised 23505 aborts the caller's transaction. The Postgres
// regressions are skipped without a DSN, and on SQLite both implementations
// look identical, so these assertions distinguish them on any dialect: the
// generated SQL carries the conflict clause, and the driver answered no error
// for the duplicate.
func TestEnqueueUsesOnConflictDoNothing(t *testing.T) {
	gdb, err := db.Open(":memory:")
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}

	key := ghsync.CommentKey("t1", "spec")
	row := func() db.GitHubOutbox {
		return db.GitHubOutbox{
			TicketID:       "t1",
			Kind:           ghsync.KindComment,
			Payload:        `{"body":"spec ready"}`,
			IdempotencyKey: key,
		}
	}
	if err := ghsync.Enqueue(gdb, row()); err != nil {
		t.Fatalf("seed the first row: %v", err)
	}

	rec := &sqlRecorder{Interface: gdb.Logger}
	watched := gdb.Session(&gorm.Session{Logger: rec})

	// Decision: The duplicate goes in inside a transaction that then does more work,
	// exactly as enqueueGitHubPhase does: a raise here would poison
	// everything after it.
	txErr := watched.Transaction(func(tx *gorm.DB) error {
		if err := ghsync.Enqueue(tx, row()); err != nil {
			return err
		}
		// Decision: The caller's own write, after the duplicate. On PostgreSQL this is
		// the statement that used to fail 25P02.
		return tx.Create(&db.Ticket{
			ID: "t1", RepoRemote: "https://github.com/org/repo",
			Title: "t", Branch: "b", Description: "d", Phase: "unassigned",
		}).Error
	})
	if txErr != nil {
		t.Fatalf("the caller's transaction failed after a duplicate enqueue: %v", txErr)
	}

	got := rec.inserts()
	if len(got) != 1 {
		t.Fatalf("recorded %d outbox INSERTs, want exactly 1: %v", len(got), got)
	}
	dup := got[0]
	if !strings.Contains(strings.ToUpper(dup.sql), "ON CONFLICT DO NOTHING") {
		t.Errorf("the outbox INSERT carries no ON CONFLICT DO NOTHING clause, so a duplicate "+
			"key makes the database raise — on PostgreSQL that aborts the caller's whole "+
			"transaction (finding C1).\nSQL: %s", dup.sql)
	}
	if dup.err != nil {
		t.Errorf("the database raised %v on the duplicate insert; it must raise nothing, "+
			"because Enqueue runs inside the caller's transaction (finding C1).\nSQL: %s",
			dup.err, dup.sql)
	}

	var rows int64
	gdb.Model(&db.GitHubOutbox{}).Where("idempotency_key = ?", key).Count(&rows)
	if rows != 1 {
		t.Errorf("outbox rows for %q = %d, want 1", key, rows)
	}
	var tickets int64
	gdb.Model(&db.Ticket{}).Where("id = ?", "t1").Count(&tickets)
	if tickets != 1 {
		t.Error("the caller's ticket write did not survive the duplicate enqueue")
	}
}
