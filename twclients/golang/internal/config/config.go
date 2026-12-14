package config

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Config holds the client configuration loaded from a JSON file or
// overridden via command-line flags.
type Config struct {
	Server      string `json:"server"`
	PlayerName  string `json:"player_name"`
	HTTPTimeout int    `json:"http_timeout"` // seconds
	LogLevel    string `json:"log_level"`
	LogsDir     string `json:"logs_dir"`
	Strategy    string `json:"strategy"`
	MaxRetries  int    `json:"max_retries"`

	// Warnings describes config keys that were read but could not be used
	// (a number written as a string, a float in an int field). It is not a
	// configuration option and never comes from the file: Load fills it so
	// the caller can report the problems once the logger exists — before
	// that only stderr exists and the log file would miss them.
	Warnings []string `json:"-"`
}

// DefaultConfig returns a Config with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Server:      "http://127.0.0.1:8080",
		PlayerName:  "StudentBot",
		HTTPTimeout: 10,
		LogLevel:    "INFO",
		Strategy:    "simple",
		MaxRetries:  10,
	}
}

// Load reads a JSON config file from the given path and merges it over
// the defaults. Flags passed at the command line take precedence.
//
// A missing file is not an error (the defaults apply); syntactically broken
// JSON or a top-level value that is not an object is. A key whose value has
// the wrong type is not fatal: the key keeps its default and the problem is
// reported through Config.Warnings, the same fallback C#'s ParsePositiveInt
// and Python's _positive_number apply — one client exiting on a typo like
// "http_timeout": "10" while the others start on defaults would be three
// different exit codes for one scenario (§13.1.7).
func Load(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("reading config file %q: %w", path, err)
	}

	// Decode key by key instead of unmarshalling the whole document into the
	// struct: one bad value then fails the entire file.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parsing config file %q: %w", path, err)
	}

	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys) // warnings in file order, not map order

	for _, key := range keys {
		dest, known := configKeyTargets(cfg)[key]
		if !known {
			continue // unknown keys stay ignored (json.Unmarshal behaviour)
		}
		if err := json.Unmarshal(raw[key], dest); err != nil {
			cfg.Warnings = append(cfg.Warnings,
				fmt.Sprintf("config key %q is not usable (%v) — using the default", key, err))
		}
	}

	// Apply defaults for empty fields. Whitespace-only counts as empty:
	// C# matches through IsNullOrWhiteSpace, and a bare "strategy": "   "
	// used to exit 1 (unknown strategy) and "player_name": "   " registered
	// a whitespace name while C# started on the defaults. The value itself
	// is kept as written — only the emptiness test is trimmed, same as C#.
	if strings.TrimSpace(cfg.Server) == "" {
		cfg.Server = DefaultConfig().Server
	}
	if strings.TrimSpace(cfg.PlayerName) == "" {
		cfg.PlayerName = DefaultConfig().PlayerName
	}
	// A decoded number that is not positive is as unusable as a wrong type:
	// keep the default and report it, so a silent substitution does not leave
	// the student guessing which timeout the client actually runs.
	if cfg.HTTPTimeout <= 0 {
		cfg.Warnings = append(cfg.Warnings,
			fmt.Sprintf("config key %q is not positive (%d) — using the default", "http_timeout", cfg.HTTPTimeout))
		cfg.HTTPTimeout = DefaultConfig().HTTPTimeout
	}
	if strings.TrimSpace(cfg.LogLevel) == "" {
		cfg.LogLevel = DefaultConfig().LogLevel
	}
	if strings.TrimSpace(cfg.Strategy) == "" {
		cfg.Strategy = DefaultConfig().Strategy
	}
	// logs_dir has no default (empty means console-only), so a
	// whitespace-only value collapses to "" instead of a directory made
	// of spaces — the same reading C# applies through IsNullOrWhiteSpace
	// in ClientConfig.LogFilePath.
	if strings.TrimSpace(cfg.LogsDir) == "" {
		cfg.LogsDir = ""
	}
	if cfg.MaxRetries <= 0 {
		cfg.Warnings = append(cfg.Warnings,
			fmt.Sprintf("config key %q is not positive (%d) — using the default", "max_retries", cfg.MaxRetries))
		cfg.MaxRetries = DefaultConfig().MaxRetries
	}

	return cfg, nil
}

// configKeyTargets maps every JSON key of the config file onto the field of
// cfg that receives it, so the per-key decode above uses the same key names
// as the struct tags and cannot drift from them.
func configKeyTargets(cfg *Config) map[string]any {
	return map[string]any{
		"server":       &cfg.Server,
		"player_name":  &cfg.PlayerName,
		"http_timeout": &cfg.HTTPTimeout,
		"log_level":    &cfg.LogLevel,
		"logs_dir":     &cfg.LogsDir,
		"strategy":     &cfg.Strategy,
		"max_retries":  &cfg.MaxRetries,
	}
}
