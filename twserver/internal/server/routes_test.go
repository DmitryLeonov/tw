package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"twserver/internal/game"
)

// newFullHandlerServer mounts the production routing table (Server.Handler)
// on an httptest server — unlike newTestServer's trimmed mux, it includes
// the viewer catch-all, so route-precedence bugs are visible (audit #43).
func newFullHandlerServer(t *testing.T) (*httptest.Server, func()) {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  500 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	ts := httptest.NewServer(srv.Handler())
	return ts, func() {
		srv.Shutdown()
		ts.Close()
	}
}

// TestHandler_UnknownAPIPathReturnsJSON404: with the viewer mounted at "/",
// the old main.go mux let unknown API paths fall through to the viewer and
// answer 200 with HTML — a broken contract for external clients. The
// routing table must answer the JSON error envelope with 404 instead.
func TestHandler_UnknownAPIPathReturnsJSON404(t *testing.T) {
	ts, cleanup := newFullHandlerServer(t)
	defer cleanup()

	for _, method := range []string{http.MethodGet, http.MethodPost} {
		req, err := http.NewRequest(method, ts.URL+"/api/v1/typo", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s /api/v1/typo: status = %d, want 404 (body: %.80s)", method, resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s /api/v1/typo: content-type = %q, want application/json", method, ct)
		}
		var payload map[string]string
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("%s /api/v1/typo: body is not JSON: %s", method, body)
		}
		if payload["error"] == "" {
			t.Errorf("%s /api/v1/typo: missing error field in %s", method, body)
		}
	}
}

// TestHandler_RegisteredRoutesKeepPrecedence: the "/api/v1/" subtree
// pattern must not swallow the exact API endpoints, the viewer endpoints
// under "/api/v1/viewer/", or the viewer page itself.
func TestHandler_RegisteredRoutesKeepPrecedence(t *testing.T) {
	ts, cleanup := newFullHandlerServer(t)
	defer cleanup()

	checks := []struct {
		path string
		want int
	}{
		{"/health", http.StatusOK},
		// 401 (not 404) proves the request reached the State handler:
		// the "/api/v1/" subtree pattern must not swallow exact routes.
		{"/api/v1/state", http.StatusUnauthorized},
		{"/api/v1/leaderboard", http.StatusOK},
		{"/viewer", http.StatusOK},
		{"/api/v1/viewer/state", http.StatusOK},
	}
	for _, c := range checks {
		resp, err := http.Get(ts.URL + c.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("GET %s: status = %d, want %d (body: %.80s)", c.path, resp.StatusCode, c.want, body)
		}
	}

	// The viewer page must still be HTML, the API endpoints JSON.
	resp, err := http.Get(ts.URL + "/viewer")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("GET /viewer: content-type = %q, want HTML", ct)
	}
	if len(body) == 0 {
		t.Error("GET /viewer: empty body")
	}
}

// TestHandler_LeaderboardRejectsNonGET (audit #85): the read-only API
// endpoints answer GET only. Results already returned 405 for other
// methods; Leaderboard accepted everything (POST → 200), diverging from
// api-spec §5 and from its sibling handler.
func TestHandler_LeaderboardRejectsNonGET(t *testing.T) {
	ts, cleanup := newFullHandlerServer(t)
	defer cleanup()

	for _, path := range []string{"/api/v1/leaderboard", "/api/v1/results"} {
		resp, err := http.Post(ts.URL+path, "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: status = %d, want 405 (body: %.80s)", path, resp.StatusCode, body)
		}
	}
}
