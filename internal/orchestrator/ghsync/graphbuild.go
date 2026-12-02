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
