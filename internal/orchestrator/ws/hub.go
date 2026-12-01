package ws

import (
	"encoding/json"
	"fmt"
	"sync"

	"github.com/gorilla/websocket"
)

type WSMessage struct {
	Type     string  `json:"type"`
	TicketID *string `json:"ticket_id,omitempty"`
	Repo     string  `json:"repo,omitempty"`
	InputID  *uint   `json:"input_id,omitempty"`
	Response string  `json:"response,omitempty"`
	JobID    *string `json:"job_id,omitempty"`
}

type connEntry struct {
	conn  *websocket.Conn
	mu    sync.Mutex
	repos []string
}

type Hub struct {
	mu    sync.RWMutex
	conns map[uint]*connEntry
}

func NewHub() *Hub { return &Hub{conns: make(map[uint]*connEntry)} }

func (h *Hub) Register(shemID uint, conn *websocket.Conn, repos ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.conns[shemID] = &connEntry{conn: conn, repos: repos}
}

func (h *Hub) Unregister(shemID uint) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.conns[shemID]; ok {
		_ = e.conn.Close()
		delete(h.conns, shemID)
	}
}

// Decision: closes and removes conn only if it is still the shem's registered
// connection: by the time a read loop exits the shem may have reconnected,
// and Unregister by ID would close the replacement.
func (h *Hub) UnregisterConn(shemID uint, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = conn.Close()
	if e, ok := h.conns[shemID]; ok && e.conn == conn {
		delete(h.conns, shemID)
	}
}

func (h *Hub) Push(shemID uint, msg WSMessage) error {
	h.mu.RLock()
	e, ok := h.conns[shemID]
	h.mu.RUnlock()
	if !ok {
		return fmt.Errorf("shem %d not connected", shemID)
	}
	data, _ := json.Marshal(msg)
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.conn.WriteMessage(websocket.TextMessage, data)
}

func (h *Hub) Broadcast(repoRemote string, msg WSMessage) {
	h.mu.RLock()
	entries := make([]*connEntry, 0)
	for _, e := range h.conns {
		for _, r := range e.repos {
			if r == repoRemote {
				entries = append(entries, e)
				break
			}
		}
	}
	h.mu.RUnlock()

	data, _ := json.Marshal(msg)
	for _, e := range entries {
		e.mu.Lock()
		e.conn.WriteMessage(websocket.TextMessage, data) //nolint:errcheck
		e.mu.Unlock()
	}
}
