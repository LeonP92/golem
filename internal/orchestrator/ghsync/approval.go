package ghsync

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
)

// Decision: binds an intake approval to the exact text a human reviewed:
// actionStart records it as ApprovedBodyHash and applyIssue recomputes it on
// every poll to detect a post-approval edit; both must use this function over
// the same bytes. THE INVARIANT: db.Ticket.BodyHash ==
// HashDescription(db.Ticket.Description) at every site that writes either
// column. It takes the DESCRIPTION, not the body: once the title became part
// of the description it became part of what reaches an agent prompt, and the
// hash must cover EVERY byte of untrusted issue text that can reach one;
// hashing the body alone let a title edit pass unreviewed. Anything added to
// the description must be composed inside Issue.TicketDescription so this
// stays true.
func HashDescription(description string) string {
	sum := sha256.Sum256([]byte(description))
	return hex.EncodeToString(sum[:])
}

// Decision: mirrors api.Handlers.appendLog; ghsync cannot import api (api
// imports ghsync), so this is a small separate copy for recording a
// post-approval issue-body edit.
func appendLog(gdb *gorm.DB, ticketID, entryType, fromRole, toRole, message string) error {
	var maxSeq struct{ Max *uint }
	// Decision: the error is returned, not discarded: on failure nextSeq
	// would fall back to 1 and the Create would violate idx_ticket_seq,
	// showing a unique-constraint error instead of the real cause and
	// freezing the ingest cursor.
	if err := gdb.Model(&db.LogEntry{}).
		Select("MAX(sequence_num) as max").
		Where("ticket_id = ?", ticketID).
		Scan(&maxSeq).Error; err != nil {
		return fmt.Errorf("next log sequence for ticket %s: %w", ticketID, err)
	}
	nextSeq := uint(1)
	if maxSeq.Max != nil {
		nextSeq = *maxSeq.Max + 1
	}
	entry := db.LogEntry{
		TicketID:    ticketID,
		SequenceNum: nextSeq,
		EntryType:   entryType,
		FromRole:    fromRole,
		ToRole:      toRole,
		Message:     message,
		CreatedAt:   time.Now(),
	}
	return gdb.Create(&entry).Error
}
