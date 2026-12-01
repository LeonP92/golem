// Decision: inbound work (issues to tickets) runs on a slow ingest ticker;
// outbound work runs through a transactional outbox drained on a fast ticker.
package ghsync

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	KindComment = "comment"
	KindLabel   = "label"
	KindClose   = "close_issue"
	KindPR      = "pr"
)

type CommentPayload struct {
	Body string `json:"body"`
}

// Decision: LabelPayload is the JSON payload for a KindLabel row. The worker removes any
// other golem:* label before applying golem:<Phase>.
type LabelPayload struct {
	Phase string `json:"phase"`
}

// Decision: ClosePayload is the JSON payload for a KindClose row. It carries no fields;
// the ticket's issue linkage supplies everything needed.
type ClosePayload struct{}

type PRPayload struct {
	Head  string `json:"head"`
	Base  string `json:"base"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

func CommentKey(ticketID, milestone string) string {
	return ticketID + ":comment:" + milestone
}

// Decision: seq is the ticket's label-transition ordinal, which makes the key
// unique per phase TRANSITION, not per (ticket, phase): the phase graph has
// cycles, so the second arrival at a phase reused the first's key and the
// insert was suppressed. seq advances only when the phase last queued
// actually changes, so a genuine retry of the same transition still computes
// the same key and is de-duplicated.
func LabelKey(ticketID, phase string, seq uint) string {
	return ticketID + ":label:" + phase + ":" + strconv.FormatUint(uint64(seq), 10)
}

func CloseKey(ticketID string) string {
	return ticketID + ":close"
}

// Decision: PRKey returns the idempotency key for opening the pull request. Both the
// ready-for-review transition and the branch-pushed callback use this same
// key, so a race between them yields exactly one pull request.
func PRKey(ticketID string) string {
	return ticketID + ":pr"
}

func EpicPRKey(epicID string) string {
	return "epic:" + epicID + ":pr"
}

// Decision: EnqueueFinalPR queues the integration branch's pull request to base. It is
// the GitHub add-on's one hook into the run's core flow, hung on the
// transition to awaiting-final-review (see epics.RecordIntegration), and a
// no-op without the add-on: a trunk-flags run is already on base, and a run
// on a remote with no enabled repository has nowhere to open a pull
// request. The core behaves identically either way.
func EnqueueFinalPR(tx *gorm.DB, e *db.Epic) error {
	if e.IntegrationRef == "" {
		return nil
	}
	var enabled int64
	if err := tx.Model(&db.GitHubRepo{}).
		Where("repo_remote = ? AND enabled", e.RepoRemote).Count(&enabled).Error; err != nil {
		return err
	}
	if enabled == 0 {
		return nil
	}
	payload, err := json.Marshal(PRPayload{
		Head:  e.IntegrationRef,
		Base:  e.BaseBranch,
		Title: e.Title,
		Body:  "Every node of this run is integrated. The final review and merge are yours.\n\nOpened by Golem.",
	})
	if err != nil {
		return fmt.Errorf("marshal final pr payload: %w", err)
	}
	return Enqueue(tx, db.GitHubOutbox{
		EpicID:         e.ID,
		Kind:           KindPR,
		Payload:        string(payload),
		IdempotencyKey: EpicPRKey(e.ID),
	})
}

// Decision: a row whose IdempotencyKey exists means the event was already
// queued (retry, crash recovery, concurrent writer) and is reported as
// success; that de-duplication prevents duplicate comments. It uses ON
// CONFLICT DO NOTHING, not catching the violation: on PostgreSQL a raised
// 23505 aborts the whole transaction, so swallowing it silently discarded the
// caller's ticket write. With DO NOTHING nothing is raised on either backend.
// db.IsDuplicateKey stays for createTicketFromIssue, whose Create is
// standalone. Do not simplify back to a plain Create: the PostgreSQL
// regressions skip without a DSN and the two spellings look identical on
// SQLite; TestEnqueueUsesOnConflictDoNothing asserts the clause and the
// absent error everywhere.
func Enqueue(tx *gorm.DB, row db.GitHubOutbox) error {
	if row.NextAttempt.IsZero() {
		row.NextAttempt = time.Now()
	}
	err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
	if err != nil && db.IsDuplicateKey(err) {
		return nil
	}
	return err
}

// Decision: MilestoneComment returns the milestone slug and comment body for a phase
// transition, and whether that phase has a milestone at all. The slug becomes
// part of the idempotency key, so it must be stable across releases.
func MilestoneComment(phase, ticketID, baseURL string) (string, string, bool) {
	link := strings.TrimSuffix(baseURL, "/") + "/tickets/" + ticketID
	switch phase {
	case "plan":
		return "spec-written", "Golem wrote a spec for this issue.\n\n" + link, true
	case "implement":
		return "plan-approved", "Plan approved; implementation starting.\n\n" + link, true
	case "ready-for-review":
		return "implementation-complete", "Implementation complete, ready for review.\n\n" + link, true
	default:
		return "", "", false
	}
}

// Decision: ParkedRow is one outbox row that has exhausted MaxAttempts: left undone,
// no longer selected by Drain, and therefore never going to reach GitHub
// without an operator asking for it again. TicketTitle comes from the joined
// ticket so the settings page can name the work rather than a UUID.
type ParkedRow struct {
	ID          uint   `gorm:"column:id"`
	TicketID    string `gorm:"column:ticket_id"`
	TicketTitle string `gorm:"column:ticket_title"`
	Kind        string `gorm:"column:kind"`
	Attempts    int    `gorm:"column:attempts"`
	LastError   string `gorm:"column:last_error"`
}

// Decision: a parked comment or pull-request write was lost permanently
// behind one log line, and hasParkedOutboxRows stayed true forever so every
// 304 poll paid a full reconcile; this query makes both visible and
// RetryParkedRow clears them.
func ParkedRows(gdb *gorm.DB) ([]ParkedRow, error) {
	var rows []ParkedRow
	err := gdb.Model(&db.GitHubOutbox{}).
		Select("git_hub_outboxes.id, git_hub_outboxes.ticket_id, git_hub_outboxes.kind, "+
			"git_hub_outboxes.attempts, git_hub_outboxes.last_error, tickets.title AS ticket_title").
		Joins("LEFT JOIN tickets ON tickets.id = git_hub_outboxes.ticket_id").
		Where("git_hub_outboxes.done_at IS NULL AND git_hub_outboxes.attempts >= ?", MaxAttempts).
		Order("git_hub_outboxes.id asc").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("query parked outbox rows: %w", err)
	}
	return rows, nil
}

// Decision: returns one parked row to the queue (attempts to zero,
// next_attempt brought forward); never touches done_at, and only matches a
// row that is actually parked, so a double-submitted retry cannot reset a
// mid-backoff row. Reports whether a row was un-parked.
func RetryParkedRow(gdb *gorm.DB, id uint) (bool, error) {
	result := gdb.Model(&db.GitHubOutbox{}).
		Where("id = ? AND done_at IS NULL AND attempts >= ?", id, MaxAttempts).
		Updates(map[string]any{
			"attempts":     0,
			"next_attempt": time.Now(),
			"last_error":   "",
		})
	if result.Error != nil {
		return false, fmt.Errorf("retry outbox row %d: %w", id, result.Error)
	}
	return result.RowsAffected > 0, nil
}
