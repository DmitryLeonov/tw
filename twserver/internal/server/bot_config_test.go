package server

import (
	"os"
	"path/filepath"
	"testing"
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
	if cfg.MaxPlayers != 20 {
		t.Errorf("expected max_players 20, got %d", cfg.MaxPlayers)
	}
	if cfg.MaxTurns != 200 {
		t.Errorf("expected max_turns 200, got %d", cfg.MaxTurns)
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
// built-in 15s instead (audit #42). Non-positive durations must fail too.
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
