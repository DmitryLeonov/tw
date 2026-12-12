package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"twclient/internal/config"
)

// TestJoinServerClientCarriesPlayerName (audit #101): the client
// returned by joinServer is the one handed to the game loop, and the
// loop's re-join reads l.api.PlayerName(). The old main.go joined on a
// throwaway client and passed a second, nameless client to the loop —
// every re-join POSTed an empty name and the server answered 409
// "player name is required" (repro: the Go client always exits after
// StopGame). The mock join handler mirrors the real server
// (twserver engine.go): empty name → 409 with that exact body.
func TestJoinServerClientCarriesPlayerName(t *testing.T) {
	var gotName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/join" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, `{"error":"invalid JSON"}`, http.StatusBadRequest)
			return
		}
		gotName = payload.Name
		if payload.Name == "" {
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"player name is required"}`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"player_id":"p01","token":"fresh-token","websocket_url":"/ws"}`)
	}))
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Server = srv.URL
	cfg.PlayerName = "GoClient1"

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client, joinResp, err := joinServer(context.Background(), cfg, logger)
	if err != nil {
		t.Fatalf("joinServer: %v (join body name was %q)", err, gotName)
	}
	if gotName != "GoClient1" {
		t.Errorf("join POSTed name %q, want GoClient1", gotName)
	}
	if joinResp.Token != "fresh-token" {
		t.Errorf("JoinResponse.Token = %q, want fresh-token", joinResp.Token)
	}
	// The invariant the game loop depends on: the client it receives
	// knows the player name, so re-join after StopGame can re-register.
	if client.PlayerName() != "GoClient1" {
		t.Errorf("loop client PlayerName() = %q, want GoClient1 — re-join would POST an empty name", client.PlayerName())
	}
}
