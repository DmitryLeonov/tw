package game

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestEventTurnFieldWireShape (audit #118): api-spec §11 documents that the
// "turn" field is omitted for turn 0 and that a missing "turn" means turn 0 —
// turn 0 is a real playable turn. The Event struct gets that shape from
// omitempty; this test pins the wire format so the documented contract cannot
// drift silently: dropping omitempty would start sending "turn": 0 in
// CONNECTED / GAME_OVER / STILL_ALIVE, which the spec says carry no turn.
func TestEventTurnFieldWireShape(t *testing.T) {
	cases := []struct {
		name    string
		event   Event
		wantKey bool
	}{
		{"turn 0 observation", Event{Type: "OBSERVATION", Turn: 0}, false},
		{"turn 5 observation", Event{Type: "OBSERVATION", Turn: 5}, true},
		{"turn 0 action accepted", Event{Type: "ACTION_ACCEPTED", Turn: 0}, false},
		{"connected carries no turn", Event{Type: "CONNECTED", Message: "connected to Territory Wars"}, false},
		{"still alive carries no turn", Event{Type: "STILL_ALIVE", Message: "server alive"}, false},
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.event)
		if err != nil {
			t.Fatalf("%s: marshal: %v", c.name, err)
		}
		body := string(raw)
		has := strings.Contains(body, `"turn"`)
		if has != c.wantKey {
			t.Errorf("%s: %s: has \"turn\" = %v, want %v", c.name, body, has, c.wantKey)
		}
		if c.wantKey && !strings.Contains(body, `"turn":5`) {
			t.Errorf("%s: %s: want \"turn\":5", c.name, body)
		}
	}
}

// TestEventMissingTurnDecodesAsZero: the other half of the same contract —
// a client reading an event without "turn" sees turn 0, so it must not treat
// the absent field as "no turn yet".
func TestEventMissingTurnDecodesAsZero(t *testing.T) {
	var ev Event
	if err := json.Unmarshal([]byte(`{"type":"OBSERVATION"}`), &ev); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if ev.Turn != 0 {
		t.Errorf("Turn = %d, want 0 for an event without the field", ev.Turn)
	}
}
