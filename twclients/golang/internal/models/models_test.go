package models

import (
	"encoding/json"
	"testing"
)

// TestResultJSONMatchesServerContract pins the Go client's Result model
// to the shape the server actually emits (twserver types.go: nested
// "action" object + "turn"). The old model used a flat "action_type"
// tag that matched no server field, so the action was never populated
// (audit #55).
func TestResultJSONMatchesServerContract(t *testing.T) {
	data := `{"turn":3,"player_id":"p01","action":{"type":"attack","target":{"x":5,"y":6}},"accepted":false,"reason":"not enough energy"}`

	var r Result
	if err := json.Unmarshal([]byte(data), &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if r.Turn != 3 {
		t.Errorf("Turn = %d, want 3", r.Turn)
	}
	if r.PlayerID != "p01" {
		t.Errorf("PlayerID = %q, want p01", r.PlayerID)
	}
	if r.Action.Type != "attack" {
		t.Errorf("Action.Type = %q, want attack", r.Action.Type)
	}
	if r.Action.Target == nil || r.Action.Target.X != 5 || r.Action.Target.Y != 6 {
		t.Errorf("Action.Target = %+v, want (5,6)", r.Action.Target)
	}
	if r.Accepted {
		t.Error("Accepted = true, want false")
	}
	if r.Reason != "not enough energy" {
		t.Errorf("Reason = %q, want \"not enough energy\"", r.Reason)
	}
}

// TestEventResultsDeserialization checks the container the server sends
// in TURN_RESOLVED/GAME_OVER events.
func TestEventResultsDeserialization(t *testing.T) {
	data := `{"type":"TURN_RESOLVED","turn":3,"results":[{"turn":3,"player_id":"p01","action":{"type":"pass"},"accepted":true}]}`

	var e Event
	if err := json.Unmarshal([]byte(data), &e); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(e.Results) != 1 {
		t.Fatalf("len(Results) = %d, want 1", len(e.Results))
	}
	if e.Results[0].Action.Type != "pass" {
		t.Errorf("Results[0].Action.Type = %q, want pass", e.Results[0].Action.Type)
	}
	if !e.Results[0].Accepted {
		t.Error("Results[0].Accepted = false, want true")
	}
}
