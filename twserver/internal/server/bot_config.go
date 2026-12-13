package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// BotStrategy defines the available bot strategies.
type BotStrategy string

const (
	StrategyRandom     BotStrategy = "random"
	StrategyAggressive BotStrategy = "aggressive"
	StrategyDefensive  BotStrategy = "defensive"
	StrategyExpansion  BotStrategy = "expansion"
	StrategySimple     BotStrategy = "simple"
)

// GameConfig is the top-level server configuration.
type GameConfig struct {
	Port          int    `json:"port"`
	MaxPlayers    int    `json:"max_players"`
	MaxTurns      int    `json:"max_turns"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	TurnDelay     string `json:"turn_delay"`
	ResultsDir    string `json:"results_dir"`
	LogsDir       string `json:"logs_dir"`
	MarkRate      int    `json:"mark_rate"`
	MarkThreshold int    `json:"mark_threshold"`
	BotsEnabled   bool   `json:"bots_enabled"`
	// BotSeed is the base seed for bot RNGs (bot i gets BotSeed+i).
	// nil means the built-in default (42).
	BotSeed *int64 `json:"bot_seed"`
	// ViewerUpdateInterval is the viewer SSE state broadcast interval, e.g. "5s".
	ViewerUpdateInterval string `json:"viewer_update_interval"`
	// BotDecisionTimeout bounds one built-in bot strategy call, e.g. "5s".
	BotDecisionTimeout string `json:"bot_decision_timeout"`
}

// DefaultMaxPlayers is the single source of truth for the player-cap
// default. Both startup paths must agree on it: the config-file loader
// (missing/invalid max_players) and the env-only path in main.go used to
// disagree (20 vs 30).
const DefaultMaxPlayers = 30

// maxBoardDim is the upper bound for width/height accepted by LoadConfig.
// It keeps the largest single WS frame (the full OBSERVATION) inside the
// smallest client-side read limit — the Python websockets default of 1 MiB.
const maxBoardDim = 100

// DefaultResultsDir is the results directory used when the configuration does
// not name one. Results are never optional: every match, including a stopped
// one, has to leave a record.
const DefaultResultsDir = "results"

// DefaultConfig returns the built-in defaults. LoadConfig starts from
// these values; main.go uses it for the no-config startup path so that
// production always runs through NewWithConfig.
//
// ResultsDir always has a value: every match has to leave a results record
// Here it stays relative, so the no-config startup path writes
// it next to the process working directory — there is no config file to
// anchor it to.
func DefaultConfig() *GameConfig {
	return &GameConfig{
		Port:                 8080,
		MaxPlayers:           DefaultMaxPlayers,
		MaxTurns:             200,
		Width:                40,
		Height:               40,
		TurnDelay:            "15s",
		ResultsDir:           DefaultResultsDir,
		MarkRate:             10,
		MarkThreshold:        5,
		ViewerUpdateInterval: "5s",
		BotDecisionTimeout:   "5s",
	}
}

// LoadConfig reads and parses a JSON config file.
func LoadConfig(path string) (*GameConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg GameConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if cfg.Port <= 0 {
		cfg.Port = 8080
	}
	if cfg.MaxPlayers <= 0 {
		cfg.MaxPlayers = DefaultMaxPlayers
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = 200
	}
	if cfg.Width <= 0 {
		cfg.Width = 40
	}
	if cfg.Height <= 0 {
		cfg.Height = 40
	}
	// Upper bound on the board (AGENTS §10): the full OBSERVATION travels
	// over WS as one frame, and the smallest client-side read limit is the
	// Python websockets default max_size = 1 MiB (~133×133 cells). 100×100
	// keeps the largest snapshot (~0.6 MiB of cells) inside every client's
	// limit; a larger board is refused at startup rather than silently
	// breaking clients mid-match.
	if cfg.Width > maxBoardDim || cfg.Height > maxBoardDim {
		return nil, fmt.Errorf("width/height must not exceed %d (got %dx%d)",
			maxBoardDim, cfg.Width, cfg.Height)
	}
	if cfg.TurnDelay == "" {
		cfg.TurnDelay = "15s"
	}
	// Validate like the other duration settings: an unparsable value
	// such as "1" must fail at startup, not silently fall back to the
	// built-in 15s timeout in main.go (twserver §10).
	if d, err := time.ParseDuration(cfg.TurnDelay); err != nil {
		return nil, fmt.Errorf("invalid turn_delay %q: %w", cfg.TurnDelay, err)
	} else if d <= 0 {
		return nil, fmt.Errorf("invalid turn_delay %q: must be > 0", cfg.TurnDelay)
	}
	// results_dir is never empty: a config that omits it gets the default
	// Like any other value, a relative path — the default
	// included — is resolved against the config file's directory, so the
	// working directory the server happens to be started from cannot decide
	// where the match record lands.
	if cfg.ResultsDir == "" {
		cfg.ResultsDir = DefaultResultsDir
	}
	if !filepath.IsAbs(cfg.ResultsDir) {
		cfg.ResultsDir = filepath.Join(filepath.Dir(path), cfg.ResultsDir)
	}
	// Resolve logs_dir relative to the config file's directory.
	if cfg.LogsDir != "" && !filepath.IsAbs(cfg.LogsDir) {
		cfg.LogsDir = filepath.Join(filepath.Dir(path), cfg.LogsDir)
	}
	if cfg.MarkRate <= 0 {
		cfg.MarkRate = 10
	}
	if cfg.MarkThreshold <= 0 {
		cfg.MarkThreshold = 5
	}
	if cfg.BotDecisionTimeout == "" {
		cfg.BotDecisionTimeout = "5s"
	}
	if _, err := time.ParseDuration(cfg.BotDecisionTimeout); err != nil {
		return nil, fmt.Errorf("invalid bot_decision_timeout %q: %w", cfg.BotDecisionTimeout, err)
	}
	if cfg.ViewerUpdateInterval == "" {
		cfg.ViewerUpdateInterval = "5s"
	}
	if d, err := time.ParseDuration(cfg.ViewerUpdateInterval); err != nil {
		return nil, fmt.Errorf("invalid viewer_update_interval %q: %w", cfg.ViewerUpdateInterval, err)
	} else if d <= 0 {
		return nil, fmt.Errorf("invalid viewer_update_interval %q: must be > 0", cfg.ViewerUpdateInterval)
	}
	return &cfg, nil
}
