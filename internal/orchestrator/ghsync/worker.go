package ghsync

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

const notifyBuffer = 64

type Worker struct {
	syncer        *Syncer
	pollInterval  time.Duration
	drainInterval time.Duration

	PRMonitorInterval time.Duration

	mu       sync.Mutex
	triggers map[uint]chan struct{}
	notify   chan uint

	stop     chan struct{}
	stopOnce sync.Once
	exited   chan struct{}
	exitOnce sync.Once
	done     sync.WaitGroup
}

func NewWorker(s *Syncer, pollInterval, drainInterval time.Duration) *Worker {
	return &Worker{
		syncer:        s,
		pollInterval:  pollInterval,
		drainInterval: drainInterval,
		triggers:      map[uint]chan struct{}{},
		notify:        make(chan uint, notifyBuffer),
		stop:          make(chan struct{}),
		exited:        make(chan struct{}),

		PRMonitorInterval: 2 * time.Minute,
	}
}

func (w *Worker) signalExited() {
	w.exitOnce.Do(func() { close(w.exited) })
}

func (w *Worker) slot(repoID uint) chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	ch, ok := w.triggers[repoID]
	if !ok {
		ch = make(chan struct{}, 1)
		w.triggers[repoID] = ch
	}
	return ch
}

func (w *Worker) releaseSlot(repoID uint) {
	ch := w.slot(repoID)
	select {
	case <-ch:
	default:
	}
}

func (w *Worker) TriggerSync(repoID uint) bool {
	select {
	case <-w.stop:
		return false
	case <-w.exited:
		return false
	default:
	}

	ch := w.slot(repoID)
	select {
	case ch <- struct{}{}:
	default:
		return false
	}
	select {
	case w.notify <- repoID:
		return true
	default:
		<-ch
		return false
	}
}

func (w *Worker) Start(ctx context.Context) {
	w.done.Add(3)
	go w.ingestLoop(ctx)
	go w.drainLoop(ctx)
	go w.prMonitorLoop(ctx)
}

func (w *Worker) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
	w.done.Wait()
}

func (w *Worker) ingestLoop(ctx context.Context) {
	defer w.done.Done()
	defer w.signalExited()
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	w.ingestAll(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stop:
			return
		case <-ticker.C:
			w.ingestAll(ctx)
		case repoID := <-w.notify:
			w.ingestOne(ctx, repoID)
			w.releaseSlot(repoID)
		}
	}
}

func (w *Worker) ingestAll(ctx context.Context) {
	var repos []db.GitHubRepo
	if err := w.syncer.DB.Where("enabled = ?", true).Find(&repos).Error; err != nil {
		log.Printf("ghsync: list enabled repos: %v", err)
		return
	}
	for i := range repos {
		if err := w.syncer.IngestRepo(ctx, &repos[i]); err != nil {
			log.Printf("ghsync: ingest %s: %v", repos[i].RepoRemote, err)
		}
	}
}

func (w *Worker) ingestOne(ctx context.Context, repoID uint) {
	var repo db.GitHubRepo
	if err := w.syncer.DB.First(&repo, repoID).Error; err != nil {
		log.Printf("ghsync: manual sync load repo %d: %v", repoID, err)
		return
	}
	if !repo.Enabled {
		return
	}
	if err := w.syncer.IngestRepo(ctx, &repo); err != nil {
		log.Printf("ghsync: manual sync %s: %v", repo.RepoRemote, err)
	}
}

func (w *Worker) prMonitorLoop(ctx context.Context) {
	defer w.done.Done()
	defer w.signalExited()
	interval := w.PRMonitorInterval
	if interval <= 0 {
		<-w.stop
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stop:
			return
		case <-ticker.C:
			w.syncer.MonitorPullRequests(ctx)
		}
	}
}

func (w *Worker) drainLoop(ctx context.Context) {
	defer w.done.Done()
	defer w.signalExited()
	ticker := time.NewTicker(w.drainInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.stop:
			return
		case <-ticker.C:
			if err := w.syncer.Drain(ctx); err != nil {
				log.Printf("ghsync: drain: %v", err)
			}
		}
	}
}
