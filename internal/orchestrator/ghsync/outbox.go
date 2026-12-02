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

type LabelPayload struct {
	Phase string `json:"phase"`
}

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

func LabelKey(ticketID, phase string, seq uint) string {
	return ticketID + ":label:" + phase + ":" + strconv.FormatUint(uint64(seq), 10)
}

func CloseKey(ticketID string) string {
	return ticketID + ":close"
}

func PRKey(ticketID string) string {
	return ticketID + ":pr"
}

func EpicPRKey(epicID string) string {
	return "epic:" + epicID + ":pr"
}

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

// Decision: ON CONFLICT DO NOTHING, not catching the duplicate: on PostgreSQL
// a raised unique violation aborts the caller's whole transaction.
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

type ParkedRow struct {
	ID          uint   `gorm:"column:id"`
	TicketID    string `gorm:"column:ticket_id"`
	TicketTitle string `gorm:"column:ticket_title"`
	Kind        string `gorm:"column:kind"`
	Attempts    int    `gorm:"column:attempts"`
	LastError   string `gorm:"column:last_error"`
}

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
