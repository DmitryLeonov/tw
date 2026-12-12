package main

import (
	"io"
	"log/slog"
	"testing"
)

// TestCreateStrategyUnknownName (audit #94): an unknown strategy name
// used to log a warning and silently fall back to "simple" — the client
// then played an algorithm the configuration never asked for, while the
// Python and C# clients exit with code 1.
func TestCreateStrategyUnknownName(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	strat, err := createStrategy("no-such-strategy", logger)
	if err == nil {
		t.Fatalf("unknown strategy accepted, returned %T", strat)
	}
	if strat != nil {
		t.Errorf("strategy must be nil on error, got %T", strat)
	}

	strat, err = createStrategy("simple", logger)
	if err != nil || strat == nil {
		t.Errorf("simple strategy rejected: %v", err)
	}
}
