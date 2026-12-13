package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"twserver/internal/game"
)

// channelClosed drains a game.Event channel and reports whether it is
// closed: a closed channel hands out its buffered events first and then
// open=false, so draining is the only way to tell "closed" from "currently
// empty but still open".
func channelClosed(ch chan game.Event, timeout time.Duration) bool {
	deadline := time.After(timeout)
	for {
		select {
		case _, open := <-ch:
			if !open {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// POST /api/v1/remove (audit #237): the operator drops a registered
// participant from the viewer page while the registration window is open.
// The endpoint is a console command — localhost only, like start/stop/pause/
// resume — and refuses a match that has already started: during a match a
// participant is kept on purpose so the reconnect contract survives.

// postRemove calls RemoveHTTP with the given body and remote address.
func postRemove(t *testing.T, srv *Server, body string, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/remove", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	srv.RemoveHTTP(rec, req)
	return rec
}

func decodeRemove(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("remove response is not JSON: %s", rec.Body.String())
	}
	return payload
}

// TestRemoveHTTP_RejectsNonLocalhostAndWrongMethod: the endpoint is a console
// command — a remote caller gets 403 and a GET gets 405, and neither may
// touch the registration.
func TestRemoveHTTP_RejectsNonLocalhostAndWrongMethod(t *testing.T) {
	srv := newLifecycleTestServer(t)

	p, err := srv.engine.Join("P1")
	if err != nil {
		t.Fatalf("join: %v", err)
	}

	rec := postRemove(t, srv, `{"player_id":"`+p.ID+`"}`, "203.0.113.7:52000")
	if rec.Code != http.StatusForbidden {
		t.Errorf("remove from a remote address: expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/remove", nil)
	getReq.RemoteAddr = "127.0.0.1:52000"
	rec = httptest.NewRecorder()
	srv.RemoveHTTP(rec, getReq)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /api/v1/remove: expected 405, got %d: %s", rec.Code, rec.Body.String())
	}

	if _, ok := srv.engine.Authenticate(p.Token); !ok {
		t.Error("a rejected remove must leave the registration untouched")
	}
}

// TestRemoveHTTP_RejectsMalformedBody: a broken JSON body or a missing
// player_id is a client error, not a silent no-op.
func TestRemoveHTTP_RejectsMalformedBody(t *testing.T) {
	srv := newLifecycleTestServer(t)

	if _, err := srv.engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	for _, body := range []string{"not json", "", `{}`, `{"player_id":"   "}`} {
		rec := postRemove(t, srv, body, "127.0.0.1:52000")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("remove with body %q: expected 400, got %d: %s", body, rec.Code, rec.Body.String())
		}
	}
}

// TestRemoveHTTP_UnknownPlayer: an id that is not registered gets 404 — the
// viewer list and the engine must agree, and a stale row on the page must
// not look like a success.
func TestRemoveHTTP_UnknownPlayer(t *testing.T) {
	srv := newLifecycleTestServer(t)

	if _, err := srv.engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	rec := postRemove(t, srv, `{"player_id":"p99"}`, "127.0.0.1:52000")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("remove unknown id: expected 404, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(srv.engine.Players()) != 1 {
		t.Error("a 404 remove must not touch the roster")
	}
}

// TestRemoveHTTP_RemovesConnectedClient: the full path for a live client —
// its WebSocket queue is closed, the registration (token, slot) is undone,
// the other participants stay, and the WS handler's deferred cleanup is
// fenced so the player is not removed twice.
func TestRemoveHTTP_RemovesConnectedClient(t *testing.T) {
	srv := newLifecycleTestServer(t)
	engine := srv.engine

	victim, err := engine.Join("Victim")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	other, err := engine.Join("Other")
	if err != nil {
		t.Fatalf("join: %v", err)
	}

	// Stand in for the WS handler: the client is registered and connected.
	outbound, gen := srv.rounds.Connect(victim.ID)
	engine.SetConnected(victim.ID, true)

	rec := postRemove(t, srv, `{"player_id":"`+victim.ID+`"}`, "127.0.0.1:52000")
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	payload := decodeRemove(t, rec)
	if payload["status"] != "player removed" || payload["player_id"] != victim.ID {
		t.Errorf("unexpected remove response: %v", payload)
	}
	if payload["disconnected"] != true {
		t.Errorf("remove of a connected client must report disconnected=true: %v", payload)
	}

	// The connection teardown: the outbound queue is closed (the writer
	// goroutine sends the close frame and drops the socket). It may still
	// hold the CONNECTED/OBSERVATION events Connect queued — a closed
	// channel drains first, then reports open=false.
	if !channelClosed(outbound, time.Second) {
		t.Error("outbound queue must be closed by the removal")
	}

	// The handler's deferred cleanup must find no entry and must not run a
	// second removal (the fence that keeps reconnects intact).
	if srv.rounds.DisconnectAndForget(victim.ID, gen) {
		t.Error("DisconnectAndForget after DropConnection must be fenced to false")
	}
	// Disconnect (the started-match cleanup path) still reports true per
	// audit #165 — the entry was server-deleted, not superseded — but the
	// handler's SetConnected(false) behind it is a no-op: the player is
	// gone from the engine, and the removal itself must not happen twice.
	if !srv.rounds.Disconnect(victim.ID, gen) {
		t.Error("Disconnect after a server-side drop stays true (audit #165)")
	}
	srv.engine.SetConnected(victim.ID, false)
	if _, ok := srv.engine.Players()[victim.ID]; ok {
		t.Error("the handler's stale SetConnected must not resurrect the removed player")
	}

	// The registration is undone: token rejected, slot freed, roster clean.
	if _, ok := engine.Authenticate(victim.Token); ok {
		t.Error("token of a removed player must be rejected")
	}
	players := engine.Players()
	if _, ok := players[victim.ID]; ok {
		t.Error("removed player must be gone from the engine")
	}
	if _, ok := players[other.ID]; !ok {
		t.Error("the other participant must stay registered")
	}

	// The client's own API access is dead: /state with its token is 401,
	// which is what makes a running client exit with code 1.
	stateReq := httptest.NewRequest(http.MethodGet, "/api/v1/state", nil)
	stateReq.Header.Set("Authorization", "Bearer "+victim.Token)
	rec = httptest.NewRecorder()
	srv.State(rec, stateReq)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("state with the removed token: expected 401, got %d", rec.Code)
	}

	// A second remove of the same id is 404, not a double removal.
	rec = postRemove(t, srv, `{"player_id":"`+victim.ID+`"}`, "127.0.0.1:52000")
	if rec.Code != http.StatusNotFound {
		t.Errorf("second remove of the same id: expected 404, got %d", rec.Code)
	}
}

// TestRemoveHTTP_JoinOnlyClient: a participant that registered through
// /join but never opened a WebSocket is still removable — the registration,
// not the socket, is what the endpoint undoes.
func TestRemoveHTTP_JoinOnlyClient(t *testing.T) {
	srv := newLifecycleTestServer(t)

	p, err := srv.engine.Join("NoSocket")
	if err != nil {
		t.Fatalf("join: %v", err)
	}

	rec := postRemove(t, srv, `{"player_id":"`+p.ID+`"}`, "127.0.0.1:52000")
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if payload := decodeRemove(t, rec); payload["disconnected"] != false {
		t.Errorf("remove of a socket-less client must report disconnected=false: %v", payload)
	}
	if len(srv.engine.Players()) != 0 {
		t.Error("registration must be undone")
	}
}

// TestRemoveHTTP_RefusesAfterStart: once the match has started the roster is
// frozen for the reconnect contract — the endpoint refuses, and neither the
// player nor its connection is touched.
func TestRemoveHTTP_RefusesAfterStart(t *testing.T) {
	srv := newLifecycleTestServer(t)
	engine := srv.engine

	p, err := engine.Join("P1")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	outbound, gen := srv.rounds.Connect(p.ID)

	if _, err := srv.StartGame(); err != nil {
		t.Fatalf("start: %v", err)
	}

	rec := postRemove(t, srv, `{"player_id":"`+p.ID+`"}`, "127.0.0.1:52000")
	if rec.Code != http.StatusConflict {
		t.Fatalf("remove after start: expected 409, got %d: %s", rec.Code, rec.Body.String())
	}

	// Nothing may have been torn down by the refused request.
	if _, ok := engine.Authenticate(p.Token); !ok {
		t.Error("a 409 remove must leave the token valid")
	}
	if _, ok := engine.Players()[p.ID]; !ok {
		t.Error("a 409 remove must leave the player registered")
	}
	select {
	case _, open := <-outbound:
		if !open {
			t.Error("a 409 remove must not close the connection")
		}
	default:
	}
	if !srv.rounds.DisconnectAndForget(p.ID, gen) {
		t.Error("the connection must still be owned by its generation after a 409")
	}
}

// TestRemoveHTTP_ReservesNameUntilStop (audit #238): the removal reserves
// the participant's name for the rest of the match — the dropped client's
// reconnect re-join under the same name gets the fatal 409 verdict the
// reference clients match (twclients/AGENTS §13.2) instead of registering
// a fresh player. The full restart behind stop lifts the reservation.
func TestRemoveHTTP_ReservesNameUntilStop(t *testing.T) {
	srv := newLifecycleTestServer(t)

	victim, err := srv.engine.Join("Clone")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	rec := postRemove(t, srv, `{"player_id":"`+victim.ID+`"}`, "127.0.0.1:52000")
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	joinAs := func(name string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/join",
			strings.NewReader(`{"name":"`+name+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Join(rec, req)
		return rec
	}

	rec = joinAs("Clone")
	if rec.Code != http.StatusConflict {
		t.Fatalf("re-join under a reserved name: expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "removed by the operator") {
		t.Errorf("the verdict must carry the fatal marker the reference clients match: %s", rec.Body.String())
	}
	// A different name is not affected — the reservation is per name.
	if rec = joinAs("Other"); rec.Code != http.StatusCreated {
		t.Errorf("an unreserved name must still register: got %d: %s", rec.Code, rec.Body.String())
	}

	// The full restart behind stop reopens registration for everyone.
	srv.StopGame()
	if rec = joinAs("Clone"); rec.Code != http.StatusCreated {
		t.Errorf("after stop the reservation must be lifted: got %d: %s", rec.Code, rec.Body.String())
	}
}
