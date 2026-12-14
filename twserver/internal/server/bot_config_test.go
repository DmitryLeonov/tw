package server

import (
	"os"
	"path/filepath"
	"testing"

	"twserver/internal/game"
)

func TestLoadConfig_DefaultValues(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	if cfg.Port != 8080 {
		t.Errorf("expected port 8080, got %d", cfg.Port)
	}
	if cfg.MaxPlayers != DefaultMaxPlayers {
		t.Errorf("expected max_players %d, got %d", DefaultMaxPlayers, cfg.MaxPlayers)
	}
	// max_turns defaults to the single game.DefaultMaxTurns constant — the
	// engine clamp, both bot_config paths and the MAX_TURNS env default read
	// the same value, so the test pins the constant, not a repeated literal.
	if game.DefaultMaxTurns != 200 {
		t.Errorf("game.DefaultMaxTurns is %d, expected 200", game.DefaultMaxTurns)
	}
	if cfg.MaxTurns != game.DefaultMaxTurns {
		t.Errorf("expected max_turns %d, got %d", game.DefaultMaxTurns, cfg.MaxTurns)
	}
	// results_dir has no "off" switch: omitting it keeps the
	// default, anchored to the config file's directory like any relative value.
	if cfg.ResultsDir != filepath.Join(tmp, DefaultResultsDir) {
		t.Errorf("expected results_dir %s, got %s", filepath.Join(tmp, DefaultResultsDir), cfg.ResultsDir)
	}
}

// TestLoadConfig_MaxPlayersClampToDefault: a missing or
// non-positive max_players resolves to the single default constant —
// the same value the env-only startup path in main.go uses.
func TestLoadConfig_MaxPlayersClampToDefault(t *testing.T) {
	for _, body := range []string{`{}`, `{"max_players": 0}`, `{"max_players": -5}`} {
		tmp := t.TempDir()
		path := filepath.Join(tmp, "config.json")
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", body, err)
		}
		if cfg.MaxPlayers != DefaultMaxPlayers {
			t.Errorf("config %s: max_players = %d, want %d", body, cfg.MaxPlayers, DefaultMaxPlayers)
		}
	}
	if DefaultConfig().MaxPlayers != DefaultMaxPlayers {
		t.Errorf("DefaultConfig max_players = %d, want %d", DefaultConfig().MaxPlayers, DefaultMaxPlayers)
	}
}

// TestLoadConfig_MarkThresholdClampToDefault: a missing or non-positive
// mark_threshold resolves to the engine's own default constant, not to a
// second copy of the number in the loader. Config.Mark clamps the grade to
// MarkThreshold, so a zero cap would switch scoring off for the whole match.
func TestLoadConfig_MarkThresholdClampToDefault(t *testing.T) {
	for _, body := range []string{`{}`, `{"mark_threshold": 0}`, `{"mark_threshold": -3}`} {
		tmp := t.TempDir()
		path := filepath.Join(tmp, "config.json")
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", body, err)
		}
		if cfg.MarkThreshold != game.DefaultMarkThreshold {
			t.Errorf("config %s: mark_threshold = %d, want %d", body, cfg.MarkThreshold, game.DefaultMarkThreshold)
		}
	}
	if DefaultConfig().MarkThreshold != game.DefaultMarkThreshold {
		t.Errorf("DefaultConfig mark_threshold = %d, want %d", DefaultConfig().MarkThreshold, game.DefaultMarkThreshold)
	}
	// An explicit cap stays untouched — the clamp only replaces values that
	// would disable scoring.
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{"mark_threshold": 2}`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.MarkThreshold != 2 {
		t.Errorf("mark_threshold = %d, want 2", cfg.MarkThreshold)
	}
}

func TestLoadConfig_OverrideValues(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	data := `{
		"port": 9090,
		"max_players": 10,
		"max_turns": 50,
		"bots_enabled": true
	}`
	if err := os.WriteFile(path, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	if cfg.Port != 9090 {
		t.Errorf("expected port 9090, got %d", cfg.Port)
	}
	if cfg.MaxPlayers != 10 {
		t.Errorf("expected max_players 10, got %d", cfg.MaxPlayers)
	}
	if cfg.MaxTurns != 50 {
		t.Errorf("expected max_turns 50, got %d", cfg.MaxTurns)
	}
	if !cfg.BotsEnabled {
		t.Errorf("expected bots_enabled true, got false")
	}
}

func TestLoadConfig_InvalidJSON(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{invalid json:::`), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadConfig(path)
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

// TestLoadConfig_BoardSizePassthrough pins the loader's share of the board
// size rules: `<= 0` gets the default 40, everything else loads unchanged —
// the upper bound is NewEngine's clamp (engine_test.go), not a startup
// rejection here.
func TestLoadConfig_BoardSizePassthrough(t *testing.T) {
	cases := []struct {
		name         string
		json         string
		wantW, wantH int
	}{
		{"boundary 100x100", `{"width": 100, "height": 100}`, 100, 100},
		{"width over the engine bound", `{"width": 101, "height": 40}`, 101, 40},
		{"height over the engine bound", `{"width": 40, "height": 101}`, 40, 101},
		{"non-positive gets the default", `{"width": -5, "height": 0}`, 40, 40},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tc.json), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("board size must load without rejection: %v", err)
			}
			if cfg.Width != tc.wantW || cfg.Height != tc.wantH {
				t.Errorf("dims = %dx%d, want %dx%d", cfg.Width, cfg.Height, tc.wantW, tc.wantH)
			}
		})
	}
}

func TestLoadConfig_FileNotFound(t *testing.T) {
	_, err := LoadConfig("/nonexistent/path/config.json")
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestLoadConfig_NegativeValues(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{"port": -1}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Port != 8080 {
		t.Errorf("expected port to default to 8080 for negative value, got %d", cfg.Port)
	}
}

func TestLoadConfig_ResultsDirRelative(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{"results_dir": "results"}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	expected := filepath.Join(tmp, "results")
	if cfg.ResultsDir != expected {
		t.Errorf("expected results_dir %s, got %s", expected, cfg.ResultsDir)
	}
}

func TestLoadConfig_ResultsDirAbsolute(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{"results_dir": "/tmp/my-results"}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ResultsDir != "/tmp/my-results" {
		t.Errorf("expected absolute path unchanged, got %s", cfg.ResultsDir)
	}
}

func TestLoadConfig_BotDecisionTimeoutDefault(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.BotDecisionTimeout != "5s" {
		t.Errorf("expected bot_decision_timeout default 5s, got %q", cfg.BotDecisionTimeout)
	}
}

func TestLoadConfig_BotDecisionTimeoutOverride(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{"bot_decision_timeout": "2s"}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.BotDecisionTimeout != "2s" {
		t.Errorf("expected 2s, got %q", cfg.BotDecisionTimeout)
	}
}

func TestLoadConfig_BotDecisionTimeoutInvalid(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{"bot_decision_timeout": "banana"}`), 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadConfig(path); err == nil {
		t.Fatal("expected error for invalid bot_decision_timeout")
	}
}

func TestLoadConfig_BotSeedDefaultAndOverride(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")

	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.BotSeed != nil {
		t.Errorf("expected bot_seed nil by default (built-in 42), got %d", *cfg.BotSeed)
	}

	if err := os.WriteFile(path, []byte(`{"bot_seed": 7}`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.BotSeed == nil || *cfg.BotSeed != 7 {
		t.Errorf("expected bot_seed 7, got %v", cfg.BotSeed)
	}
}

func TestLoadConfig_ViewerUpdateIntervalDefault(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.ViewerUpdateInterval != "5s" {
		t.Errorf("expected viewer_update_interval 5s, got %q", cfg.ViewerUpdateInterval)
	}
}

func TestLoadConfig_ViewerUpdateIntervalInvalid(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	for _, v := range []string{`{"viewer_update_interval": "banana"}`, `{"viewer_update_interval": "0s"}`} {
		if err := os.WriteFile(path, []byte(v), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Fatalf("expected error for %s", v)
		}
	}
}

func TestLoadConfig_TurnDelayOverride(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(path, []byte(`{"turn_delay": "2s"}`), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.TurnDelay != "2s" {
		t.Errorf("expected turn_delay 2s, got %s", cfg.TurnDelay)
	}
}

// TestLoadConfig_TurnDelayInvalid: "1" has no unit and is not a duration;
// the old code accepted it and main.go's parse fallback silently used the
// built-in 15s instead. Non-positive durations must fail too.
func TestLoadConfig_TurnDelayInvalid(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "config.json")
	for _, v := range []string{`{"turn_delay": "1"}`, `{"turn_delay": "banana"}`, `{"turn_delay": "0s"}`, `{"turn_delay": "-5s"}`} {
		if err := os.WriteFile(path, []byte(v), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Fatalf("expected error for %s", v)
		}
	}
}
