package ghsync_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/leonp92/golem/internal/github"
	"github.com/leonp92/golem/internal/orchestrator/db"
	"github.com/leonp92/golem/internal/orchestrator/ghsync"
	"gorm.io/gorm"
)

func TestWorkerIngestsOnItsTicker(t *testing.T) {
	gdb, _ := db.Open(":memory:")
	newRepo(t, gdb)
	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, Title: "t", State: "open",
		UpdatedAt: time.Now(), Labels: []string{"golem"}})

	w := ghsync.NewWorker(ghsync.NewSyncer(gdb, f), 10*time.Millisecond, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)
	defer w.Stop()

	waitFor(t, time.Second, func() bool {
		var n int64
		gdb.Model(&db.Ticket{}).Count(&n)
		return n == 1
	}, "ticket created by the ingest ticker")
}

func TestWorkerDrainsOnItsOwnTicker(t *testing.T) {
	gdb, _ := db.Open(":memory:")
	seedLinkedTicket(t, gdb, "plan")
	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, State: "open", Labels: []string{"golem"}})
	if err := ghsync.Enqueue(gdb, db.GitHubOutbox{
		TicketID: "t1", Kind: ghsync.KindComment, Payload: `{"body":"hi"}`,
		IdempotencyKey: ghsync.CommentKey("t1", "spec"),
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	w := ghsync.NewWorker(ghsync.NewSyncer(gdb, f), time.Hour, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)
	defer w.Stop()

	waitFor(t, time.Second, func() bool {
		return len(f.CommentsFor(7)) == 1
	}, "comment posted by the drain ticker")
}

func TestTriggerSyncRunsIngestImmediately(t *testing.T) {
	gdb, _ := db.Open(":memory:")
	repo := newRepo(t, gdb)
	f := github.NewFake()
	f.AddIssue(github.Issue{Number: 7, Title: "t", State: "open",
		UpdatedAt: time.Now(), Labels: []string{"golem"}})

	w := ghsync.NewWorker(ghsync.NewSyncer(gdb, f), time.Hour, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)
	defer w.Stop()

	if !w.TriggerSync(repo.ID) {
		t.Fatal("TriggerSync returned false on an idle worker")
	}
	waitFor(t, time.Second, func() bool {
		var n int64
		gdb.Model(&db.Ticket{}).Count(&n)
		return n == 1
	}, "ticket created by the manual trigger")
}

func TestTriggerSyncCoalesces(t *testing.T) {
	gdb, _ := db.Open(":memory:")
	repo := newRepo(t, gdb)
	w := ghsync.NewWorker(ghsync.NewSyncer(gdb, github.NewFake()), time.Hour, time.Hour)

	// Decision: Without Start, nothing consumes the channel: the first send buffers and
	// the second must be dropped rather than block.
	if !w.TriggerSync(repo.ID) {
		t.Error("first TriggerSync = false, want true")
	}
	if w.TriggerSync(repo.ID) {
		t.Error("second TriggerSync = true, want false — a sync is already queued")
	}
}

// Decision: whichever path consumes a trigger releases the repo's slot
// afterwards, so a later TriggerSync can queue again; asserted across
// success, an IngestRepo error and a nonexistent repo ID. It does not catch
// releaseSlot reordered before ingestOne;
// TestTriggerSyncHoldsSlotWhileIngestInFlight pins that ordering.
func TestTriggerSyncReleasesSlotAfterCompletion(t *testing.T) {
	tests := []struct {
		name      string
		seed      func(t *testing.T, gdb *gorm.DB, f *github.Fake) uint
		wantError bool
	}{
		{
			name: "successful ingest",
			seed: func(t *testing.T, gdb *gorm.DB, f *github.Fake) uint {
				repo := newRepo(t, gdb)
				f.AddIssue(github.Issue{Number: 7, Title: "t", State: "open",
					UpdatedAt: time.Now(), Labels: []string{"golem"}})
				return repo.ID
			},
		},
		{
			name: "IngestRepo returns an error",
			seed: func(t *testing.T, gdb *gorm.DB, f *github.Fake) uint {
				repo := newRepo(t, gdb)
				f.SetFailNext(errors.New("boom"))
				return repo.ID
			},
			wantError: true,
		},
		{
			name: "unknown repo ID (ingestOne's early-return path)",
			seed: func(t *testing.T, gdb *gorm.DB, f *github.Fake) uint {
				return 999999
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gdb, _ := db.Open(":memory:")
			f := github.NewFake()

			w := ghsync.NewWorker(ghsync.NewSyncer(gdb, f), time.Hour, time.Hour)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w.Start(ctx)
			defer w.Stop()

			// Decision: ingestLoop runs one unconditional ingestAll at
			// startup before its select loop; synchronize on a probe
			// trigger's full round trip before seeding, otherwise that
			// startup pass could consume an armed FailNext and the test would
			// test nothing.
			const probeRepoID = 999998
			if !w.TriggerSync(probeRepoID) {
				t.Fatal("probe TriggerSync returned false")
			}
			waitFor(t, time.Second, func() bool {
				return w.TriggerSync(probeRepoID)
			}, "probe's slot released — ingestLoop's select loop is now running, past its startup pass")

			repoID := tt.seed(t, gdb, f)

			if !w.TriggerSync(repoID) {
				t.Fatal("first TriggerSync = false, want true")
			}
			if tt.wantError {
				// Decision: Checked before the release-verification poll below. That
				// poll itself queues one more (by-then-successful, since
				// FailNext is consumed on first use) pass, which would
				// otherwise race this read by clearing LastError back to ""
				// again before we ever got to look at it.
				waitFor(t, time.Second, func() bool {
					var repo db.GitHubRepo
					if err := gdb.First(&repo, repoID).Error; err != nil {
						return false
					}
					return repo.LastError != ""
				}, "IngestRepo's armed failure was recorded on the repo — proves the error path actually ran rather than silently succeeding")
			}
			// Decision: While the first trigger is queued or being processed, a second
			// TriggerSync for the same repo must fail (the slot is still
			// held). It must eventually succeed once ingestLoop's consumer
			// releases the slot — that transition is the release itself.
			waitFor(t, time.Second, func() bool {
				return w.TriggerSync(repoID)
			}, "slot released after ingestOne completed so a second TriggerSync can queue")
		})
	}
}

type blockingIngestClient struct {
	*github.Fake
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingIngestClient(f *github.Fake) *blockingIngestClient {
	return &blockingIngestClient{Fake: f, started: make(chan struct{}), release: make(chan struct{})}
}

func (c *blockingIngestClient) ListIssuesSince(ctx context.Context, owner, repo, label string, since time.Time, etag string) (github.IssuePage, error) {
	c.once.Do(func() { close(c.started) })
	<-c.release
	return c.Fake.ListIssuesSince(ctx, owner, repo, label, since, etag)
}

// Decision: the release test only observes release eventually, so a
// regression moving releaseSlot before ingestOne (reintroducing overlapping
// ingests and interleaved cursor writes) would still pass; this uses a client
// whose ListIssuesSince blocks on demand to assert the slot is still HELD
// while an ingest is in flight.
func TestTriggerSyncHoldsSlotWhileIngestInFlight(t *testing.T) {
	gdb, _ := db.Open(":memory:")
	blocking := newBlockingIngestClient(github.NewFake())
	w := ghsync.NewWorker(ghsync.NewSyncer(gdb, blocking), time.Hour, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.Start(ctx)
	defer w.Stop()

	// Decision: Synchronize past the worker's one-time startup ingest pass using an
	// unrelated repo ID as a probe (see the identical technique, and the
	// fuller explanation, in TestTriggerSyncReleasesSlotAfterCompletion). The
	// DB has no repos at all yet, so this pass never touches the blocking
	// client.
	const probeRepoID = 999997
	if !w.TriggerSync(probeRepoID) {
		t.Fatal("probe TriggerSync returned false")
	}
	waitFor(t, time.Second, func() bool {
		return w.TriggerSync(probeRepoID)
	}, "probe's slot released — confirms ingestLoop is past its startup pass")

	// Decision: Only now create the real repo: no further automatic ingestAll pass can
	// run before the (1-hour) ticker fires, so from here on the only way
	// IngestRepo can be called for it is through our manual trigger below.
	repo := newRepo(t, gdb)
	blocking.AddIssue(github.Issue{Number: 7, Title: "t", State: "open",
		UpdatedAt: time.Now(), Labels: []string{"golem"}})

	if !w.TriggerSync(repo.ID) {
		t.Fatal("TriggerSync on the real repo returned false")
	}
	select {
	case <-blocking.started:
	case <-time.After(time.Second):
		t.Fatal("ingest never started — IngestRepo (ListIssuesSince) was not called")
	}

	// Decision: The ingest is now blocked inside ListIssuesSince, with ingestOne not
	// yet returned. If releaseSlot ran before ingestOne (the regression this
	// test exists to catch), the slot would already be free here and this
	// would wrongly report true.
	if w.TriggerSync(repo.ID) {
		t.Error("TriggerSync returned true while the repo's ingest is still in flight — releaseSlot ran too early (before ingestOne returned)")
	}

	close(blocking.release)

	waitFor(t, time.Second, func() bool {
		return w.TriggerSync(repo.ID)
	}, "slot released once the blocked ingest completed")
}

// Decision: without the fix (an unguarded notify send after a slot claim) a
// 65th distinct repo's TriggerSync blocks forever once notify's buffer is
// full; a watchdog goroutine bounds the wait so a regression fails fast
// instead of hanging.
func TestTriggerSyncOnSaturatedNotifyDoesNotBlock(t *testing.T) {
	gdb, _ := db.Open(":memory:")
	w := ghsync.NewWorker(ghsync.NewSyncer(gdb, github.NewFake()), time.Hour, time.Hour)
	// Decision: No Start(): nothing ever drains notify, so its buffer fills and stays
	// full — the exact condition that exposed the hang.
	for i := uint(1); i <= 64; i++ {
		if !w.TriggerSync(i) {
			t.Fatalf("TriggerSync(%d) = false, want true (buffer not yet full)", i)
		}
	}

	result := make(chan bool, 1)
	go func() {
		result <- w.TriggerSync(65)
	}()
	select {
	case got := <-result:
		if got {
			t.Error("TriggerSync(65) = true, want false — nothing has ever claimed repo 65's slot and nothing drains notify, so a non-blocking send had no room to succeed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("TriggerSync(65) blocked for 2s on a saturated notify channel — the CRITICAL 1 regression is back")
	}
}

// Decision: the stop guard checked only w.stop, but both loops also exit on
// ctx.Done(); a cancelled ctx with no Stop would let TriggerSync keep
// claiming slots and enqueueing to a notify nobody drains, stranding every
// repo. The test deliberately does not call TriggerSync in a loop while
// waiting: each success enqueues onto notify and select picks
// pseudo-randomly, so polling itself can delay the exit and cause a false
// failure; it cancels, waits quietly, then makes one check.
func TestTriggerSyncReturnsFalseAfterContextCancellation(t *testing.T) {
	gdb, _ := db.Open(":memory:")
	w := ghsync.NewWorker(ghsync.NewSyncer(gdb, github.NewFake()), time.Hour, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	cancel()

	time.Sleep(200 * time.Millisecond)

	if w.TriggerSync(999995) {
		t.Error("TriggerSync succeeded on a fresh repo ID well after ctx cancellation — the exited-guard is not catching context cancellation")
	}

	w.Stop()
}

// Decision: Stop must be safe to call before Start and more than once,
// including concurrently, returning rather than deadlocking.
func TestStopIsIdempotent(t *testing.T) {
	t.Run("stop before start returns immediately", func(t *testing.T) {
		gdb, _ := db.Open(":memory:")
		w := ghsync.NewWorker(ghsync.NewSyncer(gdb, github.NewFake()), time.Hour, time.Hour)

		done := make(chan struct{})
		go func() {
			w.Stop()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("Stop before Start did not return — done.Wait() blocked with nothing ever added")
		}
	})

	t.Run("concurrent Stop calls both return", func(t *testing.T) {
		gdb, _ := db.Open(":memory:")
		w := ghsync.NewWorker(ghsync.NewSyncer(gdb, github.NewFake()), time.Hour, time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		w.Start(ctx)

		var wg sync.WaitGroup
		wg.Add(3)
		for i := 0; i < 3; i++ {
			go func() {
				defer wg.Done()
				w.Stop()
			}()
		}
		stopped := make(chan struct{})
		go func() {
			wg.Wait()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("concurrent Stop calls did not all return")
		}
	})
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
