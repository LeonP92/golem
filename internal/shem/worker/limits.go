package worker

import (
	"log"
	"sync"
	"time"
)

const maxLocalHold = 8 * time.Hour

type limitBreaker struct {
	mu    sync.Mutex
	now   func() time.Time
	until map[string]time.Time
}

func newLimitBreaker() *limitBreaker {
	return &limitBreaker{now: time.Now, until: map[string]time.Time{}}
}

func (b *limitBreaker) trip(backend string, t time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !t.After(b.now()) || !t.After(b.until[backend]) {
		return
	}
	b.until[backend] = t
	log.Printf("worker: backend %q limited until %s; not claiming new work", backend, t.Format(time.RFC3339))
}

func (b *limitBreaker) limited(backend string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.until[backend].After(b.now())
}
