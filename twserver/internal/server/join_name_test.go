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
