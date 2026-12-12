package server

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestWS_SilentClientDropped: a client that completes the WebSocket handshake
// and then stays silent must be closed by the server via the read deadline.
// Previously the read deadline was only armed from the pong handler, so the
// first ping (25 s) had to land first — and if that ping write stalled (no
// write deadline), the reader/writer goroutines lived forever (audit #36).
func TestWS_SilentClientDropped(t *testing.T) {
	// Shorten the liveness windows for the test.
	oldPong, oldPing := wsPongWait, wsPingPeriod
	wsPongWait, wsPingPeriod = 400*time.Millisecond, 100*time.Millisecond
	defer func() { wsPongWait, wsPingPeriod = oldPong, oldPing }()

	_, ts, cleanup := newTestServer(t)
	defer cleanup()

	resp, err := http.Post(ts.URL+"/join", "application/json", strings.NewReader(`{"name":"Silent"}`))
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	defer resp.Body.Close()
	var jr struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&jr); err != nil || jr.Token == "" {
		t.Fatalf("join response: %v", err)
	}

	conn := dialWS(t, ts, jr.Token)
	defer conn.Close()

	// Swallow server pings: the client never answers with a pong and never
	// sends a frame.
	conn.SetPingHandler(func(string) error { return nil })

	// The server must drop the connection shortly after wsPongWait. Drain
	// the CONNECTED/OBSERVATION burst first; the read that fails with a
	// non-timeout error is the server closing the socket. A client-side
	// timeout would mean the server never dropped the silent client.
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, _, err := conn.ReadMessage()
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Fatal("silent client was not dropped: only the client-side deadline fired")
		}
		return
	}
}
