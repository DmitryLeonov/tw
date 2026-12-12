package game

import (
	"strings"
	"testing"
)

// TestJoin_EngineEnforcesNameLimit (audit #117): api-spec §3 caps a player
// name at 4096 bytes. The rule is enforced in the engine, not only in the
// REST handler, so paths that never pass through the HTTP body cap (built-in
// bot registration) are covered by the same check.
func TestJoin_EngineEnforcesNameLimit(t *testing.T) {
	engine := NewEngine(Config{
		MaxPlayers: 4, MaxTurns: 10, TurnDelay: 500, Width: 20, Height: 20,
	})
	if _, err := engine.Join(strings.Repeat("y", MaxNameBytes)); err != nil {
		t.Errorf("name at the limit rejected: %v", err)
	}
	_, err := engine.Join(strings.Repeat("y", MaxNameBytes+1))
	if err == nil {
		t.Fatal("name over the limit accepted by Join")
	}
	if !strings.Contains(err.Error(), "too long") {
		t.Errorf("engine error = %v, want a name-length error", err)
	}
}
