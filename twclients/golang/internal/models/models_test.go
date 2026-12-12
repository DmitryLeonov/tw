package models

import (
	"encoding/json"
	"strings"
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

// TestObservationMatchesServerContract pins the Observation tags to the
// payload the server actually emits (twserver internal/game/types.go):
// snake_case keys and tolerance for the server-only convenience fields
// expand_targets/attack_targets/fortify_targets, which no client models
// (audit note X2 — clients deliberately ignore them). Closes audit G9:
// twclients/AGENTS §14 requires JSON deserialization coverage in every
// client, and the Go models had none.
func TestObservationMatchesServerContract(t *testing.T) {
	data := `{"match_id":"m1","player_id":"p01","turn":4,"game_over":false,` +
		`"width":40,"height":40,"energy":7,"score":12,` +
		`"cells":[{"x":1,"y":2,"owner":"p01","health":5,"type":"base"},` +
		`{"x":3,"y":4,"health":3,"type":"normal"}],` +
		`"players":[{"player_id":"p01","x":1,"y":2,"score":12,"connected":true,"eliminated":false}],` +
		`"available_actions":["expand","attack","fortify","pass"],` +
		`"expand_targets":[{"x":2,"y":2}],"attack_targets":[],"fortify_targets":[{"x":1,"y":2}]}`

	var obs Observation
	if err := json.Unmarshal([]byte(data), &obs); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if obs.MatchID != "m1" || obs.PlayerID != "p01" {
		t.Errorf("MatchID/PlayerID = %q/%q, want m1/p01", obs.MatchID, obs.PlayerID)
	}
	if obs.Turn != 4 || obs.GameOver || obs.Width != 40 || obs.Height != 40 {
		t.Errorf("Turn/GameOver/Width/Height = %d/%v/%d/%d, want 4/false/40/40",
			obs.Turn, obs.GameOver, obs.Width, obs.Height)
	}
	if obs.Energy != 7 || obs.Score != 12 {
		t.Errorf("Energy/Score = %d/%d, want 7/12", obs.Energy, obs.Score)
	}
	if len(obs.Cells) != 2 || len(obs.Players) != 1 {
		t.Fatalf("len(Cells)/len(Players) = %d/%d, want 2/1", len(obs.Cells), len(obs.Players))
	}
	if obs.Cells[0].Owner != "p01" || obs.Cells[0].Type != "base" || obs.Cells[0].Health != 5 {
		t.Errorf("Cells[0] = %+v, want owned base with health 5", obs.Cells[0])
	}
	if obs.Cells[1].Owner != "" {
		t.Errorf("neutral cell Owner = %q, want empty", obs.Cells[1].Owner)
	}
	p := obs.Players[0]
	if p.PlayerID != "p01" || p.X != 1 || p.Y != 2 || p.Score != 12 || !p.Connected || p.Eliminated {
		t.Errorf("Players[0] = %+v, want p01@(1,2) score 12 connected not eliminated", p)
	}
	if len(obs.AvailableActions) != 4 {
		t.Errorf("AvailableActions = %v, want 4 entries", obs.AvailableActions)
	}
}

// TestObservationMarshalSnakeCaseKeys pins the outgoing key names: the
// server and the other two clients speak snake_case — a tag silently
// renamed to camelCase would break any consumer of the marshalled model.
func TestObservationMarshalSnakeCaseKeys(t *testing.T) {
	obs := Observation{
		MatchID: "m1", PlayerID: "p01", Turn: 1, GameOver: true,
		Width: 2, Height: 2, Energy: 3, Score: 4,
		Cells:            []Cell{{X: 0, Y: 0, Health: 3, Type: "normal"}},
		Players:          []PublicPlayer{{PlayerID: "p01"}},
		AvailableActions: []string{"pass"},
	}
	data, err := json.Marshal(obs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal back: %v", err)
	}
	want := []string{"match_id", "player_id", "turn", "game_over", "width",
		"height", "energy", "score", "cells", "players", "available_actions"}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Errorf("key %q missing in %s", k, data)
		}
	}
	if len(m) != len(want) {
		t.Errorf("unexpected extra keys in %s", data)
	}
}

// TestCellOwnerOmitEmpty mirrors the server contract (api-spec §4:
// "owner" is absent for neutral cells) on the client model.
func TestCellOwnerOmitEmpty(t *testing.T) {
	neutral, err := json.Marshal(Cell{X: 0, Y: 0, Health: 3, Type: "normal"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(neutral), `"owner"`) {
		t.Errorf("neutral cell carries owner key: %s", neutral)
	}
	owned, err := json.Marshal(Cell{X: 1, Y: 1, Owner: "p01", Health: 5, Type: "base"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(owned), `"owner":"p01"`) {
		t.Errorf("owned cell missing owner: %s", owned)
	}
}

// TestActionTargetOmitEmpty pins the wire shape of both action forms:
// pass must serialize as {"type":"pass"} with no "target" key (the
// server rejects unknown fields as malformed), targeted actions must
// carry snake_case x/y.
func TestActionTargetOmitEmpty(t *testing.T) {
	pass, err := json.Marshal(Action{Type: "pass"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(pass) != `{"type":"pass"}` {
		t.Errorf("pass action marshalled as %s, want {\"type\":\"pass\"}", pass)
	}
	targeted, err := json.Marshal(Action{Type: "expand", Target: &Point{X: 5, Y: 10}})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(targeted) != `{"type":"expand","target":{"x":5,"y":10}}` {
		t.Errorf("targeted action marshalled as %s", targeted)
	}

	var back Action
	if err := json.Unmarshal([]byte(`{"type":"attack","target":{"x":3,"y":7}}`), &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Target == nil || back.Target.X != 3 || back.Target.Y != 7 {
		t.Errorf("Target = %+v, want (3,7)", back.Target)
	}
	var noTarget Action
	if err := json.Unmarshal([]byte(`{"type":"pass"}`), &noTarget); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if noTarget.Target != nil {
		t.Errorf("Target = %+v, want nil", noTarget.Target)
	}
}

// TestActionMessageWireShape pins the exact payload the server parses
// from the WebSocket ACTION frame.
func TestActionMessageWireShape(t *testing.T) {
	msg := ActionMessage{
		Type: "ACTION",
		Turn: 5,
		Actions: []Action{
			{Type: "expand", Target: &Point{X: 10, Y: 20}},
			{Type: "pass"},
		},
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"type":"ACTION","turn":5,"actions":[{"type":"expand","target":{"x":10,"y":20}},{"type":"pass"}]}`
	if string(data) != want {
		t.Errorf("ActionMessage = %s, want %s", data, want)
	}

	var back ActionMessage
	if err := json.Unmarshal([]byte(want), &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.Type != "ACTION" || back.Turn != 5 || len(back.Actions) != 2 {
		t.Errorf("round-trip mismatch: %+v", back)
	}
}

// TestJoinResponseRoundTrip pins the POST /api/v1/join 201 body fields
// (api-spec §3).
func TestJoinResponseRoundTrip(t *testing.T) {
	var j JoinResponse
	if err := json.Unmarshal([]byte(`{"player_id":"p01","token":"abcdef123456","websocket_url":"/ws"}`), &j); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if j.PlayerID != "p01" || j.Token != "abcdef123456" || j.WebsocketURL != "/ws" {
		t.Errorf("JoinResponse = %+v, want p01/abcdef123456//ws", j)
	}
	data, err := json.Marshal(j)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{`"player_id":"p01"`, `"token":"abcdef123456"`, `"websocket_url":"/ws"`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("round-trip lost %s: %s", key, data)
		}
	}
}

// TestEventOmitEmpty pins the event container: optional fields must be
// absent, not null/zero, matching the server's omitempty tags
// (api-spec §11).
func TestEventOmitEmpty(t *testing.T) {
	data, err := json.Marshal(Event{Type: "CONNECTED"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(data) != `{"type":"CONNECTED"}` {
		t.Errorf("Event = %s, want {\"type\":\"CONNECTED\"}", data)
	}

	var e Event
	if err := json.Unmarshal([]byte(`{"type":"ERROR","turn":2,"message":"target is outside the map"}`), &e); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if e.Type != "ERROR" || e.Turn != 2 || e.Message != "target is outside the map" {
		t.Errorf("Event = %+v", e)
	}
}

// TestResultReasonOmitEmpty pins the Result wire shape both ways: an
// accepted result must not carry an empty "reason" (server uses
// omitempty), a rejected one must.
func TestResultReasonOmitEmpty(t *testing.T) {
	accepted, err := json.Marshal(Result{Turn: 1, PlayerID: "p01", Action: Action{Type: "pass"}, Accepted: true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(accepted), `"reason"`) {
		t.Errorf("accepted result carries reason key: %s", accepted)
	}
	rejected, err := json.Marshal(Result{Turn: 1, PlayerID: "p01", Action: Action{Type: "attack", Target: &Point{X: 1, Y: 1}}, Accepted: false, Reason: "not enough energy"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(rejected), `"reason":"not enough energy"`) {
		t.Errorf("rejected result missing reason: %s", rejected)
	}
}
