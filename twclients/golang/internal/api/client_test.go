package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"twclient/internal/models"
)

// TestJoinParsesServerResponse: §14 requires the join
// handshake to be covered in every client — C# has JoinTests, the Go
// client had none. Pins the 201 contract (player_id/token/
// websocket_url) and that the client adopts the returned token for
// subsequent authenticated calls.
func TestJoinParsesServerResponse(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/join":
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p01","token":"abc123","websocket_url":"/ws"}`)
		case "/api/v1/state":
			gotAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	resp, err := c.Join(context.Background(), "Alice")
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	if resp.PlayerID != "p01" || resp.Token != "abc123" || resp.WebsocketURL != "/ws" {
		t.Errorf("Join parsed as %+v, want p01/abc123//ws", resp)
	}
	if c.PlayerName() != "Alice" {
		t.Errorf("PlayerName() = %q, want Alice (needed for re-join)", c.PlayerName())
	}

	if _, err := c.GetObservation(context.Background()); err != nil {
		t.Fatalf("GetObservation after Join: %v", err)
	}
	if gotAuth != "Bearer abc123" {
		t.Errorf("Authorization = %q, want the token returned by Join", gotAuth)
	}
}

// TestTrailingSlashInBaseURLIsNormalized (#323): "http://host:8080/" used
// to concatenate into "//api/v1/join", which the server's mux answers with
// a 301 that turns the POST into a bodyless GET — 405, exit 1. Python
// rstrips "/" and C# TrimEnds('/') in their constructors; the Go client
// must accept a viewer URL copy-pasted from the README. The handler only
// serves the documented paths, so a doubled slash fails the calls.
func TestTrailingSlashInBaseURLIsNormalized(t *testing.T) {
	var joinPath, statePath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/join":
			joinPath = r.URL.Path
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p01","token":"abc123","websocket_url":"/ws"}`)
		case "/api/v1/state":
			statePath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL+"/", "")
	if _, err := c.Join(context.Background(), "Alice"); err != nil {
		t.Fatalf("Join with a trailing-slash base URL: %v", err)
	}
	if _, err := c.GetObservation(context.Background()); err != nil {
		t.Fatalf("GetObservation with a trailing-slash base URL: %v", err)
	}
	if joinPath != "/api/v1/join" || statePath != "/api/v1/state" {
		t.Errorf("handler saw %q and %q, want the documented paths without a doubled slash",
			joinPath, statePath)
	}
}

// TestJoinRejectionCarriesServerBody: the game loop classifies fatal
// join rejections by matching server strings inside the error text
// (twclients/AGENTS §13.2), so the error must carry both the status
// code and the raw server body.
func TestJoinRejectionCarriesServerBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, `{"error":"game stopped — restart to play again"}`)
	}))
	defer srv.Close()

	_, err := New(srv.URL, "").Join(context.Background(), "Alice")
	if err == nil {
		t.Fatal("expected an error on 409")
	}
	if !strings.Contains(err.Error(), "join failed with status 409") {
		t.Errorf("error lacks the status: %v", err)
	}
	if !strings.Contains(err.Error(), "game stopped") {
		t.Errorf("error lacks the server body: %v", err)
	}
}

// TestJoinInvalidJSONFails: a 201 with a malformed body must surface as
// a decode error, not a silently empty JoinResponse (empty token would
// turn every later call into a confusing 401).
func TestJoinAcceptsOnlyDocumentedSuccessCodes(t *testing.T) {
	// api-spec §3 fixes the success set as 200/201. The client used to
	// require 201 exactly, so a 200 (e.g. rewritten by a proxy) failed the
	// handshake while Python accepted it.
	for _, tc := range []struct {
		status    int
		wantError bool
	}{
		{http.StatusOK, false},
		{http.StatusCreated, false},
		{http.StatusAccepted, true},
		{http.StatusNoContent, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			io.WriteString(w, `{"player_id":"p01","token":"abc123","websocket_url":"/ws"}`)
		}))

		_, err := New(srv.URL, "").Join(context.Background(), "Alice")
		gotError := err != nil
		if gotError != tc.wantError {
			t.Errorf("status %d: error=%v, want error=%v", tc.status, err, tc.wantError)
		}
		if tc.wantError && err != nil && !strings.Contains(err.Error(), fmt.Sprintf("join failed with status %d", tc.status)) {
			t.Errorf("status %d: error lacks the code: %v", tc.status, err)
		}
		srv.Close()
	}
}
func TestJoinInvalidJSONFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `not json`)
	}))
	defer srv.Close()

	_, err := New(srv.URL, "").Join(context.Background(), "Alice")
	if err == nil {
		t.Fatal("expected a decode error")
	}
	if !strings.Contains(err.Error(), "decoding join response") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestGetObservationUnauthorized pins the exact error string: the
// documented §13 re-join behaviour and operator guidance key on
// "unauthorized: check your token".
func TestGetObservationUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"invalid token"}`)
	}))
	defer srv.Close()

	_, err := New(srv.URL, "stale").GetObservation(context.Background())
	if err == nil {
		t.Fatal("expected an error on 401")
	}
	if err.Error() != "unauthorized: check your token" {
		t.Errorf("error = %q, want \"unauthorized: check your token\"", err.Error())
	}
}

// TestGetObservationServerErrorCarriesBody: non-401 failures must
// report status and body so the loop's game_over check can tell a dead
// token from a transient outage.
func TestGetObservationServerErrorCarriesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":"match not started"}`)
	}))
	defer srv.Close()

	_, err := New(srv.URL, "tok").GetObservation(context.Background())
	if err == nil {
		t.Fatal("expected an error on 503")
	}
	if !strings.Contains(err.Error(), "observation failed with status 503") ||
		!strings.Contains(err.Error(), "match not started") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestConnectWebSocketUsesJoinURLAndToken: the dial target must come
// from the join response's websocket_url (not a hardcoded /ws) with the
// join token as the query parameter — the server authenticates the
// upgrade by that token.
func TestConnectWebSocketUsesJoinURLAndToken(t *testing.T) {
	var gotPath, gotToken string
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/join":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p01","token":"tok-42","websocket_url":"/game-ws"}`)
		case "/game-ws":
			gotPath = r.URL.Path
			gotToken = r.URL.Query().Get("token")
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			conn.Close()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	if _, err := c.Join(context.Background(), "Alice"); err != nil {
		t.Fatalf("Join: %v", err)
	}
	conn, err := c.ConnectWebSocket(context.Background())
	if err != nil {
		t.Fatalf("ConnectWebSocket: %v", err)
	}
	conn.Close()

	if gotPath != "/game-ws" {
		t.Errorf("WebSocket path = %q, want the join-provided /game-ws", gotPath)
	}
	if gotToken != "tok-42" {
		t.Errorf("WebSocket token = %q, want tok-42", gotToken)
	}
}

// TestBuildActionMessage pins the pass convention: a nil decision from
// the strategy becomes an explicit pass action with no target, and a
// real action is carried through unchanged.
func TestBuildActionMessage(t *testing.T) {
	pass := BuildActionMessage(3, nil)
	if pass.Type != "ACTION" || pass.Turn != 3 || len(pass.Actions) != 1 {
		t.Fatalf("pass message = %+v, want ACTION turn 3 with one action", pass)
	}
	if pass.Actions[0].Type != "pass" || pass.Actions[0].Target != nil {
		t.Errorf("nil decision must build a targetless pass, got %+v", pass.Actions[0])
	}

	act := BuildActionMessage(7, &models.Action{Type: "attack", Target: &models.Point{X: 4, Y: 9}})
	if act.Turn != 7 || act.Actions[0].Type != "attack" ||
		act.Actions[0].Target == nil || act.Actions[0].Target.X != 4 || act.Actions[0].Target.Y != 9 {
		t.Errorf("action message lost the decision: %+v", act)
	}
}
