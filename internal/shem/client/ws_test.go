package client_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	ws "github.com/leonp92/golem/internal/orchestrator/ws"
	"github.com/leonp92/golem/internal/shem/client"
)

func TestWSClient_Connect(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		_, _, _ = conn.ReadMessage()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	wc := &client.WSClient{}
	err := wc.Connect(wsURL, "test-key", "test-shem")
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
}

func TestWSClient_SendPing(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	pingsReceived := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		for i := 0; i < 2; i++ {
			_, data, err := conn.ReadMessage()
			if err != nil {
				break
			}
			var msg map[string]string
			if json.Unmarshal(data, &msg) == nil && msg["type"] == "ping" {
				pingsReceived++
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	wc := &client.WSClient{}
	err := wc.Connect(wsURL, "test-key", "test-shem")
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	err = wc.SendPing()
	if err != nil {
		t.Fatalf("SendPing failed: %v", err)
	}

	err = wc.SendPing()
	if err != nil {
		t.Fatalf("SendPing failed: %v", err)
	}
}

func TestWSClient_Listen(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	const wantTicketID = "some-uuid-42"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade failed: %v", err)
			return
		}
		defer conn.Close()

		tid := wantTicketID
		msg := ws.WSMessage{
			Type:     "ticket_claimed",
			TicketID: &tid,
		}
		data, _ := json.Marshal(msg)
		conn.WriteMessage(websocket.TextMessage, data) //nolint:errcheck

		time.Sleep(100 * time.Millisecond)
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	wc := &client.WSClient{}
	err := wc.Connect(wsURL, "test-key", "test-shem")
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}

	// Decision: The callback runs on Listen's goroutine and the assertions on the
	// test's, so the message travels over a channel rather than a counter
	// read after a sleep — that pairing is a data race, and it was one.
	// Sending the message rather than a bare signal also moves the
	// assertions onto the test's goroutine, where a failure is attributed
	// to this test and cannot land after it has returned.
	received := make(chan ws.WSMessage, 8)
	listenErr := make(chan error, 1)
	go func() {
		listenErr <- wc.Listen(func(msg ws.WSMessage) { received <- msg })
	}()

	select {
	case msg := <-received:
		if msg.Type != "ticket_claimed" {
			t.Errorf("expected ticket_claimed, got %s", msg.Type)
		}
		if msg.TicketID == nil || *msg.TicketID != wantTicketID {
			t.Errorf("expected ticket_id %q, got %v", wantTicketID, msg.TicketID)
		}
	case err := <-listenErr:
		t.Fatalf("Listen returned before delivering a message: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timeout: expected to receive at least one message")
	}

	select {
	case err := <-listenErr:
		if err == nil {
			t.Error("expected Listen to return an error on disconnect")
		}
	case <-time.After(2 * time.Second):
		t.Error("timeout: Listen did not return after the server closed")
	}
}
