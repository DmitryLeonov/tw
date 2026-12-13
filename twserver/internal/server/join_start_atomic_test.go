package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"twserver/internal/game"
)

// /join used to answer "has the match started?" and register the player under
// two separate holds of s.mu, so a request that had already passed the check
// could still register while StartGame was counting humans, spawning bots and
// closing gameStarted. The match then began with a participant that appeared
// after the start decision — a player that never got the pre-start treatment
// (initial observation, slot accounting) and a roster the start never saw.
//
// The hole is forced deterministically here: the request body is delivered in
// two parts, so the handler sits inside the body read while the match starts.
// The started check and engine.Join now run under one s.mu hold (the body is
// decoded before the lock — s.mu is never held across network IO), so the
// late request is refused with 409 like any join after the start.
func TestJoin_BodyRacingStartIsRefused(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   5,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	ts := httptest.NewServer(testMux(srv))
	defer func() {
		srv.Shutdown()
		ts.Close()
	}()

	// One participant so the start is allowed on its own merits.
	joinPlayer(t, ts, "Anchor")

	release := make(chan struct{})
	status := make(chan int, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/join", &slowBody{
			head: strings.NewReader(`{"name":"Late`),
			gap:  release,
			tail: strings.NewReader(`comer"}`),
		})
		if err != nil {
			status <- -1
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- -1
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		status <- resp.StatusCode
	}()

	// Let the request reach the handler and park in the body read, then
	// start the match inside that window.
	time.Sleep(300 * time.Millisecond)
	startGame(t, ts)

	close(release)
	var code int
	select {
	case code = <-status:
	case <-time.After(5 * time.Second):
		t.Fatal("the join request never completed")
	}
	if code != http.StatusConflict {
		t.Errorf("join racing the start: expected 409, got %d", code)
	}

	if n := len(engine.Players()); n != 1 {
		t.Errorf("roster after the start: %d participants, want 1 — a join must not enter a started match", n)
	}
	if !srv.gameHasStarted() {
		t.Error("the match must have started")
	}
}

// slowBody delivers an incomplete JSON body, blocks until release is closed,
// then finishes it — which parks the server-side decoder exactly between the
// handler's input parsing and its registration.
type slowBody struct {
	head    io.Reader
	gap     <-chan struct{}
	tail    io.Reader
	pending bool
}

func (b *slowBody) Read(p []byte) (int, error) {
	if !b.pending {
		n, err := b.head.Read(p)
		if n == 0 && err == io.EOF {
			b.pending = true
			return b.Read(p)
		}
		return n, err
	}
	<-b.gap
	return b.tail.Read(p)
}
