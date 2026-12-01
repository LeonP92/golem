package admin

import (
	"fmt"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"gorm.io/gorm"
)

type BackfillResult struct {
	Scanned  int
	Repaired int
	Regated  int
	DryRun   bool
}

func (r BackfillResult) String() string {
	verb := "repaired"
	if r.DryRun {
		verb = "would repair"
	}
	return fmt.Sprintf("backfill body_hash: scanned %d ticket(s), %s %d, %s %d unbound approval(s) for re-review",
		r.Scanned, verb, r.Repaired, map[bool]string{true: "would return", false: "returned"}[r.DryRun], r.Regated)
}

// Decision: repairs GitHub-linked tickets left half-migrated by builds that
// shipped issue_number before body_hash and approved_body_hash; AutoMigrate
// adds missing columns at their zero value. They do not heal themselves:
// ingest rewrites body_hash only for issues returned by a label-filtered,
// cursor-bounded query, and reconcile never writes the ticket row. It writes
// body_hash and nothing else, using exactly ghsync.HashDescription over the
// row's own stored description; any other bytes would be rejected by the gate
// and strand the rows. It never grants approval (never sets intake_approved
// or a non-empty approved_body_hash) and must never be wired into
// actionStart, or approval would certify itself. Rows already carrying a
// body_hash are skipped: a non-empty value came from ingest. Safe to repeat
// and to run while the orchestrator is up: each update keeps the still-empty
// condition it was selected by.
func BackfillBodyHash(gdb *gorm.DB, dryRun bool) (BackfillResult, error) {
	var tickets []db.Ticket
	if err := gdb.
		Where("issue_number IS NOT NULL AND body_hash = ?", "").
		Find(&tickets).Error; err != nil {
		return BackfillResult{}, fmt.Errorf("select tickets needing a body_hash: %w", err)
	}

	res := BackfillResult{Scanned: len(tickets), DryRun: dryRun}
	for _, ticket := range tickets {
		if dryRun {
			res.Repaired++
			continue
		}
		result := gdb.Model(&db.Ticket{}).
			Where("id = ? AND body_hash = ?", ticket.ID, "").
			Update("body_hash", ghsync.HashDescription(ticket.Description))
		if result.Error != nil {
			return res, fmt.Errorf("write body_hash for ticket %s: %w", ticket.ID, result.Error)
		}
		// Decision: RowsAffected == 0 means ingest filled this row in between the
		// select and the update. That is the right outcome and not an error,
		// but it is not a repair this tool performed either.
		if result.RowsAffected > 0 {
			res.Repaired++
		}
	}

	regated, err := regateUnboundApprovals(gdb, dryRun)
	if err != nil {
		return res, err
	}
	res.Regated = regated
	return res, nil
}

// Decision: returns to pending-approval every GitHub-linked, unclaimed,
// non-closed ticket with intake_approved but an empty approved_body_hash. The
// claim predicates now refuse such a row and no dashboard control clears
// intake_approved, so without this a correct predicate would strand work. It
// performs applyIssue's re-gate with its own conditions (assigned_shem IS
// NULL so a running shem is never yanked; closing wins outright); it only
// clears approval, never grants it.
func regateUnboundApprovals(gdb *gorm.DB, dryRun bool) (int, error) {
	scope := gdb.Model(&db.Ticket{}).
		Where("issue_number IS NOT NULL AND intake_approved AND approved_body_hash = ? "+
			"AND assigned_shem IS NULL AND phase <> ?", "", "closed")
	if dryRun {
		var n int64
		if err := scope.Count(&n).Error; err != nil {
			return 0, fmt.Errorf("count approvals needing re-review: %w", err)
		}
		return int(n), nil
	}
	result := scope.Updates(map[string]any{
		"intake_approved":    false,
		"approved_body_hash": "",
		"phase":              "pending-approval",
	})
	if result.Error != nil {
		return 0, fmt.Errorf("return unbound approvals for re-review: %w", result.Error)
	}
	return int(result.RowsAffected), nil
}
