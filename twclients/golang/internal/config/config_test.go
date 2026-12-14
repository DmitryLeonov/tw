package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadMissingFileReturnsDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server != "http://127.0.0.1:8080" || cfg.PlayerName != "StudentBot" {
		t.Errorf("unexpected defaults: %+v", cfg)
	}
	if cfg.HTTPTimeout != 10 {
		t.Errorf("expected http_timeout default 10 seconds, got %d", cfg.HTTPTimeout)
	}
	if cfg.MaxRetries != 10 {
		t.Errorf("expected max_retries default 10, got %d", cfg.MaxRetries)
	}
}

func TestLoadParsesHTTPTimeoutAsSeconds(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"http_timeout": 5, "max_retries": 3}`), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HTTPTimeout != 5 {
		t.Errorf("expected http_timeout 5, got %d", cfg.HTTPTimeout)
	}
	if cfg.MaxRetries != 3 {
		t.Errorf("expected max_retries 3, got %d", cfg.MaxRetries)
	}
}

func TestLoadReplacesNonPositiveValuesWithDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"http_timeout": 0, "max_retries": -1}`), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.HTTPTimeout != 10 {
		t.Errorf("expected http_timeout default 10, got %d", cfg.HTTPTimeout)
	}
	if cfg.MaxRetries != 10 {
		t.Errorf("expected max_retries default 10, got %d", cfg.MaxRetries)
	}
	if len(cfg.Warnings) != 2 {
		t.Fatalf("a silent substitution is what this test exists to prevent, got %d warnings: %v", len(cfg.Warnings), cfg.Warnings)
	}
	for _, key := range []string{"http_timeout", "max_retries"} {
		if !containsSubstring(cfg.Warnings, key) {
			t.Errorf("no warning names the key %q: %v", key, cfg.Warnings)
		}
	}
}

// TestLoadTypeMismatchedNumberFallsBackToDefault: a syntactically valid file
// whose numeric key holds a string used to fail the whole load — Go printed
// "Error loading config" and exited 1 while the C# (ParsePositiveInt) and
// Python (_positive_number) clients started on the defaults with a warning,
// i.e. one scenario with two exit codes (§13.1.7). Keys are decoded one by
// one now: the bad key keeps its default and reports itself through
// Config.Warnings, which cmd/client logs.
func TestLoadTypeMismatchedNumberFallsBackToDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"http_timeout": "ten", "max_retries": "many", "player_name": "Bot1"}`), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("a wrong value type must not fail the load: %v", err)
	}
	if cfg.HTTPTimeout != 10 || cfg.MaxRetries != 10 {
		t.Errorf("expected the defaults for the unusable numbers, got http_timeout=%d max_retries=%d",
			cfg.HTTPTimeout, cfg.MaxRetries)
	}
	if cfg.PlayerName != "Bot1" {
		t.Errorf("a usable key next to a broken one must still be read, got player_name=%q", cfg.PlayerName)
	}
	if len(cfg.Warnings) != 2 {
		t.Fatalf("expected one warning per unusable key, got %d: %v", len(cfg.Warnings), cfg.Warnings)
	}
	for _, key := range []string{"http_timeout", "max_retries"} {
		if !containsSubstring(cfg.Warnings, key) {
			t.Errorf("no warning names the key %q: %v", key, cfg.Warnings)
		}
	}
}

// TestLoadFractionalNumberFallsBackToDefault: the numeric keys are decoded
// into int, and encoding/json rejects every float form for an int target —
// 2.5 and 10.0 alike — so the key keeps its default, the same verdict the
// C# client reaches through int.TryParse. Truncating 2.5 to 2 or reading
// 10.0 as 10 here would give one client a different number than the
// others read from the same file (§11.4).
func TestLoadFractionalNumberFallsBackToDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"http_timeout": 2.5, "max_retries": 10.0}`), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("a fractional value must not fail the load: %v", err)
	}
	if cfg.HTTPTimeout != 10 || cfg.MaxRetries != 10 {
		t.Errorf("expected the defaults for the float-form numbers, got http_timeout=%d max_retries=%d",
			cfg.HTTPTimeout, cfg.MaxRetries)
	}
	if len(cfg.Warnings) != 2 {
		t.Errorf("expected one warning per unusable key, got %d: %v", len(cfg.Warnings), cfg.Warnings)
	}
}

// TestLoadTypeMismatchedStringKeepsDefault covers the non-numeric keys: the
// fallback is per key, not per file, and a clean file stays warning-free.
func TestLoadTypeMismatchedStringKeepsDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"server": 5, "strategy": true, "log_level": "DEBUG"}`), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("a wrong value type must not fail the load: %v", err)
	}
	if cfg.Server != "http://127.0.0.1:8080" {
		t.Errorf("expected the default server for an unusable value, got %q", cfg.Server)
	}
	if cfg.Strategy != "simple" {
		t.Errorf("expected the default strategy for an unusable value, got %q", cfg.Strategy)
	}
	if cfg.LogLevel != "DEBUG" {
		t.Errorf("expected log_level DEBUG, got %q", cfg.LogLevel)
	}
	if len(cfg.Warnings) != 2 {
		t.Errorf("expected one warning per unusable key, got %d: %v", len(cfg.Warnings), cfg.Warnings)
	}
}

// TestLoadWhitespaceStringValuesFallBackToDefaults: C# matches empty string
// keys through IsNullOrWhiteSpace; comparing against a strict "" here let
// "strategy": "   " exit 1 (unknown strategy) and "player_name": "   "
// register a whitespace name while C# started on the defaults — the same
// file, three different behaviours (§11.4).
func TestLoadWhitespaceStringValuesFallBackToDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"server": "  ", "player_name": "\t", "strategy": "   ", "logs_dir": " "}`), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Server != "http://127.0.0.1:8080" {
		t.Errorf("whitespace-only server must fall back, got %q", cfg.Server)
	}
	if cfg.PlayerName != "StudentBot" {
		t.Errorf("whitespace-only player_name must fall back, got %q", cfg.PlayerName)
	}
	if cfg.Strategy != "simple" {
		t.Errorf("whitespace-only strategy must fall back, got %q", cfg.Strategy)
	}
	if cfg.LogsDir != "" {
		t.Errorf("whitespace-only logs_dir must mean console-only, got %q", cfg.LogsDir)
	}
}

// TestLoadUsableFileHasNoWarnings: the warnings must not become noise — a
// file that is read completely reports nothing.
func TestLoadUsableFileHasNoWarnings(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"server": "http://127.0.0.1:9000", "player_name": "Bot2", "http_timeout": 4,
		"log_level": "WARN", "logs_dir": "logs", "strategy": "simple", "max_retries": 3, "unknown_key": 1}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("a usable file (unknown keys included) must produce no warnings, got %v", cfg.Warnings)
	}
	if cfg.Server != "http://127.0.0.1:9000" || cfg.HTTPTimeout != 4 || cfg.MaxRetries != 3 {
		t.Errorf("usable values must survive the per-key decode: %+v", cfg)
	}
}

// TestLoadStillRejectsUnparsableFile: the tolerant path covers key values
// only. §11.4 keeps broken JSON and a non-object document as a start-up
// error (exit 1 in Go and C#), so a student whose file is truncated learns
// about it instead of silently playing on defaults.
func TestLoadStillRejectsUnparsableFile(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"truncated":   `{not json`,
		"not object":  `[1, 2, 3]`,
		"bare string": `"simple"`,
	} {
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("writing config: %v", err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("%s: expected an error for %q", name, body)
		}
	}
}

// TestConfigKeysMatchStructTags: the per-key decode keeps its own key →
// field table, so it can drift from the struct tags and silently stop reading
// a key. Every tagged field must have exactly one entry in the table.
func TestConfigKeysMatchStructTags(t *testing.T) {
	targets := configKeyTargets(&Config{})
	tagged := map[string]bool{}
	fieldTypes := reflect.TypeOf(Config{})
	for i := 0; i < fieldTypes.NumField(); i++ {
		field := fieldTypes.Field(i)
		name := strings.Split(field.Tag.Get("json"), ",")[0]
		if name == "" || name == "-" {
			continue
		}
		tagged[name] = true
		if _, ok := targets[name]; !ok {
			t.Errorf("json key %q (field %s) is not read by Load", name, field.Name)
		}
	}
	for key := range targets {
		if !tagged[key] {
			t.Errorf("the key table has %q, which no Config field declares", key)
		}
	}
}

func containsSubstring(lines []string, needle string) bool {
	for _, line := range lines {
		if strings.Contains(line, needle) {
			return true
		}
	}
	return false
}
