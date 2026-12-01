package ghsync

import (
	"errors"
	"fmt"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
	"gorm.io/gorm"
)

var ErrGraphBuildRunning = errors.New("a graph build is already running for this repository")

var ErrNoRepo = errors.New("no repo row for that remote")

// Decision: the claim is the UPDATE's own WHERE clause, not a read then a
// write: two operators pressing the button together would both dispatch and
// the shem would run two builds over one checkout; RowsAffected == 0 means
// somebody else won.
func StartGraphBuild(gdb *gorm.DB, remote string, now time.Time) (db.GitHubRepo, error) {
	var found []db.GitHubRepo
	if err := gdb.Where("repo_remote = ?", remote).Limit(1).Find(&found).Error; err != nil {
		return db.GitHubRepo{}, fmt.Errorf("loading %s: %w", remote, err)
	}
	if len(found) == 0 {
		return db.GitHubRepo{}, fmt.Errorf("%w: %s", ErrNoRepo, remote)
	}

	stale := now.Add(-db.GraphBuildTimeout)
	res := gdb.Model(&db.GitHubRepo{}).
		Where("repo_remote = ?", remote).
		// Decision: free when no build was started, the last one finished, or
		// the holder started long enough ago that its shem is gone, so a
		// crashed build cannot disable the button forever.
		Where("graph_build_started_at IS NULL OR "+
			"(graph_build_finished_at IS NOT NULL AND graph_build_finished_at >= graph_build_started_at) OR "+
			"graph_build_started_at < ?", stale).
		Updates(map[string]any{
			"graph_build_started_at":  now,
			"graph_build_finished_at": nil,
			"graph_build_error":       "",
		})
	if res.Error != nil {
		return db.GitHubRepo{}, fmt.Errorf("claiming the graph build for %s: %w", remote, res.Error)
	}
	if res.RowsAffected == 0 {
		return found[0], ErrGraphBuildRunning
	}
	return found[0], nil
}

// Decision: keyed on the remote alone: the shem reports whatever it ran, and
// a later re-trigger wins the display anyway because this only writes the
// finish columns.
func FinishGraphBuild(gdb *gorm.DB, remote, buildErr string, now time.Time) error {
	res := gdb.Model(&db.GitHubRepo{}).
		Where("repo_remote = ?", remote).
		Updates(map[string]any{
			"graph_build_finished_at": now,
			"graph_build_error":       buildErr,
		})
	if res.Error != nil {
		return fmt.Errorf("recording the graph build result for %s: %w", remote, res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: %s", ErrNoRepo, remote)
	}
	return nil
}
