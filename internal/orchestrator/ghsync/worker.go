package ghsync

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/leonp92/golem/internal/orchestrator/db"
)

// Decision: bounds distinct manual-trigger requests queued before a
// TriggerSync caller would block; each repo occupies one slot.
const notifyBuffer = 64

// Decision: the intervals differ by an order of magnitude on purpose: ingest
// polls a mostly idle external system and is cheap to delay, while the drain
// reacts to local events and must stay prompt, since a 15-minute drain would
// make backoff meaningless.
type Worker struct {
	syncer        *Syncer
	pollInterval  time.Duration
	drainInterval time.Duration

	// Decision: set after construction rather than as a fourth NewWorker
	// parameter, which would have touched every existing caller; zero
	// disables the watch.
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

// Decision: signalExited closes exited on the first call and is a no-op afterward. Both
// loops defer it so exited reflects "either loop has returned", regardless of
// whether that happened via Stop (w.stop) or via the caller's own ctx being
// cancelled — TriggerSync's guard needs to see both, not just the former (see
// TriggerSync).
func (w *Worker) signalExited() {
	w.exitOnce.Do(func() { close(w.exited) })
}

// Decision: slot returns the manual-trigger slot channel for a repo, creating it on
// first use. Buffered to 1 so at most one sync can be queued per repo: a
// second TriggerSync while one is already queued is a no-op (the queued pass
// will pick up the same work), which is exactly what lets TriggerSync report
// whether it actually queued anything.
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

// Decision: claims the repo's size-1 slot and only on success publishes to
// the shared notify channel; both are non-blocking, and if notify is
// saturated the claim is rolled back rather than left held, so a caller never
// blocks and a slot is never stranded. It reports false when a sync is
// already queued, the worker has stopped, or notify was full, in which case
// the request is dropped since the queued or next scheduled pass picks up the
// same work.
func (w *Worker) TriggerSync(repoID uint) bool {
	select {
	case <-w.stop:
		return false
	case <-w.exited:
		// Decision: checking both stop and exited closes the common cases (an
		// explicit Stop, or a cancelled ctx with Stop never called); without
		// it a trigger after exit would claim the slot, report success and
		// never be processed, stranding the repo for the life of the process.
		// Best effort: a concurrent close can still race.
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
		<-ch // Decision: release the claim: never leave a slot held with no notify sent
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

// Decision: a manual sync and a scheduled one are the same code and cannot
// overlap within this goroutine. A trigger reaches the loop only after
// TriggerSync claimed the repo's own slot, so coalescing happens before the
// loop sees it.
func (w *Worker) ingestLoop(ctx context.Context) {
	defer w.done.Done()
	defer w.signalExited()
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	w.ingestAll(ctx) // Decision: one pass at startup so a restart is not a 15-minute gap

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
			// Decision: recordRepoError already stored this; one repo never stops others.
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

// Decision: its own ticker: it costs GitHub API calls per open pull request
// and must not run at the drain rate (see config.PRMonitorIntervalDuration);
// a zero or negative interval disables it, for a deployment that does not
// want Golem touching its pull requests.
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
