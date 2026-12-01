package sse

import "sync"

type LogEntryEvent struct {
	SequenceNum uint
	EntryType   string
	FromRole    string
	ToRole      string
	Message     string
}

type Broker struct {
	mu          sync.RWMutex
	subscribers map[string][]chan LogEntryEvent
}

func NewBroker() *Broker {
	return &Broker{subscribers: make(map[string][]chan LogEntryEvent)}
}

func (b *Broker) Subscribe(ticketID string) (<-chan LogEntryEvent, func()) {
	ch := make(chan LogEntryEvent, 64)
	b.mu.Lock()
	b.subscribers[ticketID] = append(b.subscribers[ticketID], ch)
	b.mu.Unlock()
	cancel := func() {
		b.mu.Lock()
		subs := b.subscribers[ticketID]
		for i, c := range subs {
			if c == ch {
				b.subscribers[ticketID] = append(subs[:i], subs[i+1:]...)
				break
			}
		}
		b.mu.Unlock()
		close(ch)
	}
	return ch, cancel
}

// Decision: Publish sends an event to all subscribers for ticketID. Drops the event if a
// subscriber's buffer is full.
func (b *Broker) Publish(ticketID string, evt LogEntryEvent) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, ch := range b.subscribers[ticketID] {
		select {
		case ch <- evt:
		default:
		}
	}
}

// Decision: exposed so transports can be tested for the leak that matters: a
// handler returning without calling cancel keeps a channel in the map
// forever, and Publish walks every subscriber, so all future log traffic
// pays.
func (b *Broker) SubscriberCount(ticketID string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subscribers[ticketID])
}
