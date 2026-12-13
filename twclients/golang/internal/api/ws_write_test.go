package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"twclient/internal/models"
)

// TestNoHTTPActionSubmitter guards audit #54: actions go to the server
// only over WebSocket — there is no POST /api/v1/action route on the
// server, so the client must not carry an HTTP action-submission method
// (dead code against a phantom endpoint).
func TestNoHTTPActionSubmitter(t *testing.T) {
	if _, found := reflect.TypeOf(&Client{}).MethodByName("SubmitAction"); found {
		t.Fatal("Client.SubmitAction targets a nonexistent server endpoint")
	}
}

// TestWebSocketWritesAreSerialized reproduces audit #52: action
// submissions run on the game-loop goroutine while the ping handler replies
// with pongs from the read pump goroutine. gorilla/websocket supports a
// single writer; without serialization the two write paths race on the
// connection's shared write state.
//
// Must run under -race (go test -race): the race detector reports the
// unsynchronized accesses on the pre-fix code.
func TestWebSocketWritesAreSerialized(t *testing.T) {
	const (
		numGoroutines = 4
		numActions    = 5000 // 20k actions total
	)

	var pongs, actionsReceived int64

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Control frames never reach ReadMessage: gorilla hands pongs to the
		// pong handler, so that is where they are counted.
		conn.SetPongHandler(func(string) error {
			atomic.AddInt64(&pongs, 1)
			return nil
		})

		// Read loop: count action frames.
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
				atomic.AddInt64(&actionsReceived, 1)
			}
		}()

		// Ping loop: forces the client's ping handler to write pongs
		// concurrently with the action submissions.
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
					return
				}
			case <-done:
				return
			}
		}
	}))
	defer server.Close()

	client := New(server.URL, "test-token")
	conn := mustDial(t, client)
	defer conn.Close()

	var wg sync.WaitGroup
	for i := 0; i < numGoroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < numActions; j++ {
				msg := models.ActionMessage{
					Type:    "ACTION",
					Turn:    id*numActions + j,
					Actions: []models.Action{{Type: "pass"}},
				}
				if err := conn.SubmitAction(msg); err != nil {
					t.Errorf("SubmitAction failed: %v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	// Give the server time to process the last frames.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if atomic.LoadInt64(&actionsReceived) == int64(numGoroutines*numActions) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := atomic.LoadInt64(&actionsReceived); got != int64(numGoroutines*numActions) {
		t.Errorf("server received %d actions, want %d", got, numGoroutines*numActions)
	}
	if got := atomic.LoadInt64(&pongs); got == 0 {
		t.Error("client sent no pongs — ping handler is not answering server pings")
	}
}

// TestSubmitActionReadsNoState guards the shape of the canonical scheme
// (twclients/AGENTS §6.1): the game loop receives state only through
// Events(), so nothing else may consume frames off the socket. A WSConnection
// with an unread event channel must still answer pings and keep working —
// that is what the read pump guarantees, and it is why the loop can submit
// actions while it is not reading.
func TestSubmitActionReadsNoState(t *testing.T) {
	upgrader := websocket.Upgrader{}
	frames := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Push data frames the client is not reading, then ping it.
		for i := 0; i < 3; i++ {
			if err := conn.WriteJSON(models.Event{Type: "STILL_ALIVE"}); err != nil {
				return
			}
		}
		if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
			return
		}
		mt, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		frames <- string(data) + string(rune(mt))
	}))
	defer server.Close()

	client := New(server.URL, "test-token")
	conn := mustDial(t, client)
	defer conn.Close()

	// No Events() reader here: the pump must buffer the frames and still
	// answer the ping, so the write below must not time out.
	if err := conn.SubmitAction(models.ActionMessage{Type: "ACTION", Turn: 1,
		Actions: []models.Action{{Type: "pass"}}}); err != nil {
		t.Fatalf("SubmitAction with an unread event channel: %v", err)
	}

	select {
	case got := <-frames:
		if got == "" {
			t.Fatal("server received an empty frame")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server never got the action — the ping handler blocked the writer")
	}
}

// mustDial connects the client and fails the test on error.
func mustDial(t *testing.T, client *Client) *WSConnection {
	t.Helper()
	conn, err := client.ConnectWebSocket(context.Background())
	if err != nil {
		t.Fatalf("ConnectWebSocket: %v", err)
	}
	return conn
}
