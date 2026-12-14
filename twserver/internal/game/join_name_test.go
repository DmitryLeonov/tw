package game

import (
	"strings"
	"testing"
	"time"
)

// TestJoin_EngineEnforcesNameLimit: api-spec §3 caps a player
// name at 4096 bytes. The rule is enforced in the engine, not only in the
// REST handler, so paths that never pass through the HTTP body cap (built-in
// bot registration) are covered by the same check.
func TestJoin_EngineEnforcesNameLimit(t *testing.T) {
	engine := NewEngine(Config{
		MaxPlayers: 4, MaxTurns: 10, TurnDelay: 500 * time.Millisecond, Width: 20, Height: 20,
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

// TestJoin_RejectsControlCharacters: a name is written verbatim
// into the server log (registration, disconnect) and into the results files,
// so a newline inside it forges an extra log line and breaks the results
// table. The engine is the single registration choke point — REST joins and
// built-in bots both go through Join — so the rule lives there.
func TestJoin_RejectsControlCharacters(t *testing.T) {
	engine := NewEngine(Config{
		MaxPlayers: 8, MaxTurns: 10, TurnDelay: 500 * time.Millisecond, Width: 20, Height: 20,
	})

	for _, name := range []string{
		"Vasya\n2026-01-01 Results saved to /tmp/forged.txt",
		"Bob\rCarriage",
		"Bob\tTab",
		"Zero\x00Byte",
		"Vertical\x0bTab",
		"C1\u0085Control",
	} {
		if _, err := engine.Join(name); err == nil {
			t.Errorf("name %q accepted, want rejection", name)
		} else if !strings.Contains(err.Error(), "control characters") {
			t.Errorf("name %q error = %v, want a control-character error", name, err)
		}
	}

	// Ordinary names keep working: the rule is about control characters, not
	// about the alphabet.
	for _, name := range []string{"Alice", "Вася", "Bot-aggressive-1", "O'Brien #7", "日本語"} {
		if _, err := engine.Join(name); err != nil {
			t.Errorf("ordinary name %q rejected: %v", name, err)
		}
	}
}
