package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestJoin_NameLengthValidation (audit #117): api-spec §3 declares "name —
// not more than 4096 bytes", but nothing enforced it. An oversized name
// only failed indirectly — the 4096-byte MaxBytesReader truncated the body,
// the JSON decode failed, and the client got the misleading plain-text 400
// "invalid JSON". Now the transport-limit case is reported as a name-length
// problem, and engine.Join enforces the limit for every path.
func TestJoin_NameLengthValidation(t *testing.T) {
	ts, cleanup := newFullHandlerServer(t)
	defer cleanup()

	join := func(name string) (int, string) {
		body := `{"name":"` + name + `"}`
		resp, err := http.Post(ts.URL+"/api/v1/join", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			out.Error = ""
		}
		return resp.StatusCode, out.Error
	}

	// Within the limit: joins normally.
	if code, errMsg := join(strings.Repeat("n", 3800)); code != http.StatusCreated {
		t.Errorf("in-limit name: got %d (%s), want 201", code, errMsg)
	}

	// Over the limit: 400 with a name-specific JSON message — previously
	// the plain-text "invalid JSON" (which does not decode as JSON, so
	// errMsg came back empty).
	code, errMsg := join(strings.Repeat("x", 5000))
	if code != http.StatusBadRequest {
		t.Fatalf("oversized name: got %d, want 400", code)
	}
	if !strings.Contains(errMsg, "name") {
		t.Errorf("oversized name error = %q, want a name-specific message", errMsg)
	}
}

// TestJoin_RejectsControlCharacters (audit #119): names are printed verbatim
// into the server log (registration, disconnect) and into the results files,
// so a name carrying a newline forges an extra log line — "Vasya" followed by
// a fabricated "Results saved to ..." record — and corrupts the results
// table. The engine rejects such names, and the REST layer reports it as a
// name problem instead of registering the participant.
func TestJoin_RejectsControlCharacters(t *testing.T) {
	ts, cleanup := newFullHandlerServer(t)
	defer cleanup()

	sink, restoreLog := captureSaveLog()
	defer restoreLog()

	resp, err := http.Post(ts.URL+"/api/v1/join", "application/json",
		strings.NewReader(`{"name":"Vasya\n2026-01-01 00:00:00 Results saved to /tmp/forged.txt"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("join response is not JSON: %v", err)
	}
	if resp.StatusCode == http.StatusCreated {
		t.Fatal("name with a control character was registered")
	}
	if !strings.Contains(out.Error, "control characters") {
		t.Errorf("error = %q, want a control-character message", out.Error)
	}

	// The injected text must not reach the log: neither as a registration
	// line nor as a line that looks like a results record.
	if logged := sink.text(); strings.Contains(logged, "forged.txt") || strings.Contains(logged, "registered") {
		t.Errorf("rejected join still produced a log line about the name: %q", logged)
	}
}

// TestJoin_RegistrationLogged (audit #119): twserver/AGENTS §12 requires
// logging participant registration. The server logged disconnects but never a
// join, so the log could not show who took part in a match and when they
// arrived.
func TestJoin_RegistrationLogged(t *testing.T) {
	ts, cleanup := newFullHandlerServer(t)
	defer cleanup()

	sink, restoreLog := captureSaveLog()
	defer restoreLog()

	resp, err := http.Post(ts.URL+"/api/v1/join", "application/json",
		strings.NewReader(`{"name":"Alice"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("join Alice: expected 201, got %d", resp.StatusCode)
	}
	var out struct {
		PlayerID string `json:"player_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("join decode: %v", err)
	}

	logged := sink.text()
	if !strings.Contains(logged, "registered") {
		t.Errorf("join produced no registration log line, got: %q", logged)
	}
	if !strings.Contains(logged, out.PlayerID) || !strings.Contains(logged, "Alice") {
		t.Errorf("registration log does not identify the participant %s / Alice, got: %q", out.PlayerID, logged)
	}
}
