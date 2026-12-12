package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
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
// submissions run on the main goroutine while the ping handler replies
// with pongs from the read goroutine. gorilla/websocket supports a
// single writer; without serialization the two write paths race on the
// connection's shared write state.
//
// Must run under -race (go test -race): the race detector reports the
// unsynchronized accesses on the pre-fix code (or gorilla's
// "concurrent write" panic fires).
func TestWebSocketWritesAreSerialized(t *testing.T) {
	serverDone := make(chan struct{})

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		// Ping the client continuously so its read goroutine writes
		// pongs while the test writes actions from the main goroutine.
		stop := make(chan struct{})
		go func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := conn.WriteControl(websocket.PingMessage,
					[]byte("hb"), time.Now().Add(time.Second)); err != nil {
					return
				}
				time.Sleep(100 * time.Microsecond)
			}
		}()

		// Drain client frames until the client disconnects.
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				close(stop)
				close(serverDone)
				return
			}
		}
	}))
	defer srv.Close()

	client := New(srv.URL, "token")
	conn, err := client.ConnectWebSocket(context.Background())
	if err != nil {
		t.Fatalf("ConnectWebSocket: %v", err)
	}

	// Read goroutine, mirroring the game loop: it drives the ping
	// handler (pong writes) while the main goroutine submits actions.
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	msg := models.ActionMessage{
		Type:    "ACTION",
		Turn:    1,
		Actions: []models.Action{{Type: "expand"}},
	}
	for i := 0; i < 20000; i++ {
		if err := client.SubmitActionWebSocket(conn, msg); err != nil {
			t.Fatalf("SubmitActionWebSocket at %d: %v", i, err)
		}
	}

	conn.Close()
	select {
	case <-serverDone:
	case <-time.After(10 * time.Second):
		t.Fatal("mock server did not observe the client disconnect")
	}
	<-readerDone
}
