package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// mockGameServer serves the endpoints run() touches before the game loop
// settles: join handshake, HTTP state (turn never advances), and a silent
// but healthy WebSocket. joinStatus lets tests force a join rejection.
func mockGameServer(t *testing.T, joinStatus int) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/join":
			if joinStatus != http.StatusCreated {
				w.WriteHeader(joinStatus)
				io.WriteString(w, `{"error":"match is full"}`)
				return
			}
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p1","token":"t1","websocket_url":"/ws"}`)
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeConfig drops a minimal config file into the test's temp dir.
func writeConfig(t *testing.T, strategy string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"player_name":"TestBot","http_timeout":5,"log_level":"ERROR","strategy":"` + strategy + `"}`
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRunExitsZeroOnCancellation (audit #129): Ctrl+C is the documented
// way to stop the client (signalContext), and Run reports it as
// context.Canceled. The old main logged it as "game loop error" and
// os.Exit(1)-ed, while the Python client prints "Interrupted by user"
// and exits 0 for the same scenario. run() must return 0.
func TestRunExitsZeroOnCancellation(t *testing.T) {
	srv := mockGameServer(t, http.StatusCreated)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel while the game loop is running — the Ctrl+C trajectory.
	time.AfterFunc(300*time.Millisecond, cancel)

	code := run(ctx, []string{"--config", writeConfig(t, "simple"), "--server", srv.URL})
	if code != 0 {
		t.Errorf("exit code = %d, want 0: cancellation is a graceful stop", code)
	}
}

// TestRunExitsZeroOnCancellationDuringJoin: pressing Ctrl+C before the
// loop starts is equally graceful — the join request fails with the
// context error, which must not be reported as a failure either.
func TestRunExitsZeroOnCancellationDuringJoin(t *testing.T) {
	srv := mockGameServer(t, http.StatusCreated)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled when run() starts

	code := run(ctx, []string{"--config", writeConfig(t, "simple"), "--server", srv.URL})
	if code != 0 {
		t.Errorf("exit code = %d, want 0: cancellation is a graceful stop", code)
	}
}

// TestRunExitsOneOnJoinFailure pins the other half: a real rejection by
// the server must still exit non-zero.
func TestRunExitsOneOnJoinFailure(t *testing.T) {
	srv := mockGameServer(t, http.StatusConflict)

	code := run(context.Background(), []string{"--config", writeConfig(t, "simple"), "--server", srv.URL})
	if code != 1 {
		t.Errorf("exit code = %d, want 1 for a join rejection", code)
	}
}

// TestRunExitsOneOnUnknownStrategy (audit #94 parity): a configuration
// error exits 1 even though the join succeeded.
func TestRunExitsOneOnUnknownStrategy(t *testing.T) {
	srv := mockGameServer(t, http.StatusCreated)

	code := run(context.Background(), []string{"--config", writeConfig(t, "bogus"), "--server", srv.URL})
	if code != 1 {
		t.Errorf("exit code = %d, want 1 for an unknown strategy", code)
	}
}

// TestRunExitsOneOnMalformedConfig: config.Load tolerates a missing file
// (defaults) but not broken JSON — that must be exit 1 as well.
func TestRunExitsOneOnMalformedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{not json"), 0644); err != nil {
		t.Fatal(err)
	}
	if code := run(context.Background(), []string{"--config", path}); code != 1 {
		t.Errorf("exit code = %d, want 1 for a malformed config", code)
	}
}
