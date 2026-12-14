package game

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestEventTurnFieldWireShape: api-spec §11 documents that the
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

// wireKeys returns the sorted JSON keys of a marshalled value.
func wireKeys(t *testing.T, v any) []string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func equalKeys(got, want []string) bool {
	return reflect.DeepEqual(got, want)
}

// TestObservationJSON_WireKeys: the Observation payload of every OBSERVATION
// event is the client's only view of the match (api-spec §4). Integration
// tests decode WS events into these very Go structs, so renaming or dropping
// a json tag here would be invisible to them — the clients would break first.
// This test pins the documented key set directly: snake_case names, the
// *_targets lists omitted while empty (api-spec §4: the key is absent for an
// empty list), "owner" absent on neutral cells (api-spec §4: an empty string
// never appears in JSON), and Result.reason omitted when there is no
// rejection reason.
func TestObservationJSON_WireKeys(t *testing.T) {
	obs := Observation{
		MatchID:  "m1",
		PlayerID: "p01",
		Turn:     2,
		GameOver: false,
		Width:    3,
		Height:   3,
		Energy:   40,
		Score:    1,
		Cells: []Cell{
			{X: 0, Y: 0, Owner: "p01", Health: 3, Type: "base"},
			{X: 1, Y: 1, Health: 0, Type: "empty"},
		},
		Players:          []PublicPlayer{{ID: "p01", Name: "Alice", X: 0, Y: 0, Score: 1, Energy: 40, Territory: 1, Connected: true}},
		AvailableActions: []string{"pass", "expand"},
		ExpandTargets:    []Point{{X: 1, Y: 0}},
	}

	if got, want := wireKeys(t, obs), []string{
		"available_actions", "cells", "energy", "expand_targets", "game_over",
		"height", "match_id", "player_id", "players", "score", "turn", "width",
	}; !equalKeys(got, want) {
		t.Errorf("Observation keys = %v, want %v", got, want)
	}

	raw, err := json.Marshal(obs)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// The empty attack/fortify lists must be absent, not null or [].
	for _, banned := range []string{`"attack_targets"`, `"fortify_targets"`} {
		if strings.Contains(string(raw), banned) {
			t.Errorf("Observation JSON carries %s while the list is empty: %s", banned, raw)
		}
	}

	// Cell wire shape: owner present for an owned cell, absent for a neutral
	// one — never an empty string.
	if got, want := wireKeys(t, obs.Cells[0]), []string{
		"health", "owner", "type", "x", "y",
	}; !equalKeys(got, want) {
		t.Errorf("owned Cell keys = %v, want %v", got, want)
	}
	if got, want := wireKeys(t, obs.Cells[1]), []string{
		"health", "type", "x", "y",
	}; !equalKeys(got, want) {
		t.Errorf("neutral Cell keys = %v, want %v", got, want)
	}

	// PublicPlayer keys (api-spec §4 player list).
	if got, want := wireKeys(t, obs.Players[0]), []string{
		"connected", "eliminated", "energy", "name", "player_id", "score", "territory", "x", "y",
	}; !equalKeys(got, want) {
		t.Errorf("PublicPlayer keys = %v, want %v", got, want)
	}

	// Result: reason is omitted when the action was accepted without a
	// verdict text (api-spec §14), and carries the verdict otherwise.
	accepted := Result{Turn: 1, PlayerID: "p01", Action: Action{Type: "pass"}, Accepted: true}
	if got, want := wireKeys(t, accepted), []string{
		"accepted", "action", "player_id", "turn",
	}; !equalKeys(got, want) {
		t.Errorf("accepted Result keys = %v, want %v", got, want)
	}
	rejected := Result{Turn: 1, PlayerID: "p01", Action: Action{Type: "attack", Target: &Point{X: 1, Y: 1}}, Accepted: false, Reason: "not enough energy"}
	if got, want := wireKeys(t, rejected), []string{
		"accepted", "action", "player_id", "reason", "turn",
	}; !equalKeys(got, want) {
		t.Errorf("rejected Result keys = %v, want %v", got, want)
	}
	// A pass action carries no target (api-spec §13).
	if got, want := wireKeys(t, accepted.Action), []string{"type"}; !equalKeys(got, want) {
		t.Errorf("pass Action keys = %v, want %v", got, want)
	}
}
