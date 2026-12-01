package ws

import (
	"context"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
)

func StartHeartbeatMonitor(ctx context.Context, gdb *gorm.DB, hub *Hub, checkInterval, timeout time.Duration) {
	go func() {
		t := time.NewTicker(checkInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				cutoff := time.Now().Add(-timeout)
				var dead []db.Shem
				gdb.Where("status = 'online' AND last_heartbeat < ?", cutoff).Find(&dead)
				for _, s := range dead {
					sid := s.ID
					gdb.Model(&db.Shem{}).Where("id = ?", sid).Updates(map[string]any{
						"status": "offline", "current_ticket": nil,
					})
					// Decision: a stale heartbeat can also mean a live shem
					// whose heartbeat writes were delayed, so record where
					// each ticket came from: a shem still running it reclaims
					// it rather than redoing the phase. Every SET expression
					// reads the row as it was before the UPDATE, so
					// reaped_from_phase gets the old phase.
					gdb.Model(&db.Ticket{}).
						Where("assigned_shem = ? AND phase IN ('claimed','brainstorm','plan','implement','review')", sid).
						Updates(map[string]any{
							"reaped_from_shem":  sid,
							"reaped_from_phase": gorm.Expr("phase"),
							"phase":             "unassigned",
							"assigned_shem":     nil,
						})
					hub.Unregister(sid)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}
