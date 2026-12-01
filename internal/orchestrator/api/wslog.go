package api

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// Decision: bounds a single write so one wedged reader cannot hold the
	// handler goroutine and its broker subscription open indefinitely.
	wsWriteWait = 10 * time.Second
	// Decision: a laptop that sleeps or a network that drops leaves an
	// established socket that never errors on its own; without a pong
	// deadline the subscription survives until restart.
	wsPongWait = 60 * time.Second
	// Decision: wsPingPeriod must be meaningfully less than wsPongWait so a single
	// dropped ping does not by itself close a healthy connection.
	wsPingPeriod = (wsPongWait * 9) / 10
)

// Decision: deliberately NOT the permissive package-level upgrader: that is
// right for /api/ws, which authenticates with a bearer API key no browser
// attaches on its own. This endpoint authenticates with the operator's
// SESSION COOKIE and the same-origin policy does not apply to WebSockets, so
// a permissive upgrader would let any page the operator visits stream a
// ticket's whole activity log (cross-site WebSocket hijacking); the Origin
// check is the defence.
var wsLogUpgrader = websocket.Upgrader{CheckOrigin: sameOriginWS}

// Decision: a missing Origin is refused: browsers always send one on a
// WebSocket handshake, so absence means the caller is not the browser the
// cookie was issued to; non-browser clients have the API-key endpoint.
func sameOriginWS(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// Decision: replaces the SSE endpoint: browsers cap HTTP/1.1 at six
// connections per origin, the activity log held one open per ticket tab, so
// six tabs consumed the pool and every later request, including page
// navigation, queued forever. Chromium pools WebSockets separately (255 per
// host). HTTP/2 would also fix it, but only over TLS, which the local stack
// does not run.
func (h *Handlers) wsLog(w http.ResponseWriter, r *http.Request) {
	id, err := parseIDFromPath(r)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}

	// Decision: subscribe BEFORE upgrading: Upgrade hijacks the connection so
	// later failures cannot be reported as an HTTP status, and no entry
	// published between the handshake and the loop start is missed.
	ch, cancel := h.Broker.Subscribe(id)
	defer cancel()

	conn, err := wsLogUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close() //nolint:errcheck

	// Decision: a reader is required: gorilla processes close and pong frames
	// only inside ReadMessage, so without it a closed tab would go unnoticed
	// and leak the subscription.
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		conn.SetReadLimit(512)
		_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
		conn.SetPongHandler(func(string) error {
			return conn.SetReadDeadline(time.Now().Add(wsPongWait))
		})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	ping := time.NewTicker(wsPingPeriod)
	defer ping.Stop()

	for {
		select {
		case evt, open := <-ch:
			if !open {
				return
			}
			var payload string
			if h.LogEntryHTML != nil {
				payload = h.LogEntryHTML(evt)
			} else {
				data, _ := json.Marshal(evt)
				payload = string(data)
			}
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteMessage(websocket.TextMessage, []byte(payload)); err != nil {
				return
			}
		case <-ping.C:
			_ = conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
			if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		case <-closed:
			return
		case <-r.Context().Done():
			return
		}
	}
}
