package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"twclient/internal/api"
	"twclient/internal/config"
	"twclient/internal/game"
	"twclient/internal/models"
	"twclient/internal/strategy"
)

func main() {
	// Signal handling stays in main; run() only sees the context, which
	// keeps its exit-code decisions unit-testable.
	ctx, cancel := signalContext()
	defer cancel()
	os.Exit(run(ctx, os.Args[1:]))
}

// run executes the client and returns the process exit code. The exit code
// is a return value instead of a direct os.Exit so tests can pin its
// semantics: SIGINT/SIGTERM (Ctrl+C) cancels the context and
// is the intended way to stop the client, so it must exit 0 like the
// Python client ("Interrupted by user"), not 1 like a real failure.
func run(ctx context.Context, args []string) int {
	// Command-line flags override config file values.
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	server := fs.String("server", "", "Game server URL (e.g. http://localhost:8080)")
	name := fs.String("name", "", "Player name")
	configPath := fs.String("config", "config.json", "Path to config JSON file")
	logLevel := fs.String("log-level", "", "Log level: DEBUG, INFO, WARN, WARNING, ERROR")
	if err := fs.Parse(args); err != nil {
		return 1
	}

	// Load configuration from JSON file. A missing file is not an error —
	// the defaults apply (§11.4, same as the C# optional: true source). The
	// notice is logged once the logger exists so it reaches the log file
	// too: a mistyped --config path used to change the settings silently
	configMissing := false
	if _, statErr := os.Stat(*configPath); os.IsNotExist(statErr) {
		configMissing = true
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading config: %v\n", err)
		return 1
	}

	// Apply command-line overrides. Emptiness is judged trimmed, and a
	// whitespace-only flag is treated as "flag not given": Python validates
	// string keys after the merge (_string_value) and C# routes CLI values
	// through WithFallback/IsNullOrWhiteSpace, so `--name "   "` starts those
	// clients on the file/default name while a verbatim Go override reached
	// the server and answered 409 "player name is required" — exit 1 where
	// the others exit 0 (§11.4, §13.1.7). The value itself is kept as
	// written, like config.Load's trimmed emptiness test.
	setIfPresent := func(dst *string, v string) {
		if strings.TrimSpace(v) != "" {
			*dst = v
		}
	}
	setIfPresent(&cfg.Server, *server)
	setIfPresent(&cfg.PlayerName, *name)
	setIfPresent(&cfg.LogLevel, strings.ToUpper(*logLevel))

	// Set up logger.
	logFile := ""
	if cfg.LogsDir != "" {
		logFile = filepath.Join(cfg.LogsDir, cfg.PlayerName+".log")
	}
	logger := setupLogger(cfg.LogLevel, logFile)

	if configMissing {
		logger.Warn("config file not found — using defaults", "path", *configPath)
	}

	// A key whose value had the wrong type kept its default inside config.Load;
	// the notice waits for the logger so it reaches the log file too, exactly
	// like the missing-file notice above.
	for _, warning := range cfg.Warnings {
		logger.Warn(warning)
	}

	logger.Info("starting Territory Wars client",
		"server", cfg.Server,
		"player", cfg.PlayerName,
		"strategy", cfg.Strategy,
	)

	// Create strategy before joining. An unknown name is a configuration
	// error — exit 1 like the Python/C# clients instead of silently
	// downgrading to simple, which would run an algorithm the student did
	// not write. Validating before the join matters: registration cannot
	// be rolled back, so joining first would burn the player name and the
	// next run would hit a fatal 409 "already registered" until the match
	// is restarted (C# validates first too).
	strat, err := createStrategy(cfg.Strategy, logger)
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		return 1
	}

	// Join the game. The returned client is used for the whole process:
	// the game loop's re-join reads the player name from this very
	// instance (l.api.PlayerName()), and Join() records the name on the
	// client that performed it. The old code joined on a throwaway
	// joinClient and handed the loop a second, nameless client — every
	// re-join then POSTed an empty name and the server answered 409
	// "player name is required", so re-join never worked at all and the
	// client died after StopGame instead of re-registering.
	httpTimeout := time.Duration(cfg.HTTPTimeout) * time.Second
	logger.Info("registering player", "name", cfg.PlayerName, "http_timeout", httpTimeout)
	client, joinResp, err := joinServer(ctx, cfg, logger)
	if err != nil {
		// Ctrl+C during registration is still a graceful stop, not a
		// failure.
		if errors.Is(err, context.Canceled) {
			logger.Info("interrupted before the game loop started")
			return 0
		}
		logger.Error("failed to join game", "error", err)
		return 1
	}
	logger.Info("joined game", "player_id", joinResp.PlayerID, "websocket_url", joinResp.WebsocketURL)
	defer client.Close()

	// Create and run game loop.
	loop := game.NewWithLogger(client, strat, logger, cfg.MaxRetries)

	logger.Info("entering game loop", "max_retries", cfg.MaxRetries)
	if err := loop.Run(ctx); err != nil {
		// SIGINT/SIGTERM cancels the context and Run reports ctx.Err().
		// That is the intended way to stop the client: exit 0, like the
		// Python client on KeyboardInterrupt, not 1 as if the game loop
		// had failed.
		if errors.Is(err, context.Canceled) {
			logger.Info("interrupted by user")
			return 0
		}
		logger.Error("game loop error", "error", err)
		return 1
	}

	logger.Info("client exiting successfully")
	return 0
}

// joinServer registers the player and returns the single API client the
// whole process must use — the game loop re-joins through it and needs
// the player name Join stored on it (see the comment in main).
func joinServer(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*api.Client, *models.JoinResponse, error) {
	client := api.NewWithLogger(cfg.Server, "", logger)
	client.SetTimeout(time.Duration(cfg.HTTPTimeout) * time.Second)
	joinResp, err := client.Join(ctx, cfg.PlayerName)
	if err != nil {
		// main's "defer client.Close()" is not installed yet — release the
		// transport's idle connections here instead of leaving them to GC.
		client.Close()
		return nil, nil, err
	}
	return client, joinResp, nil
}

// setupLogger creates a slog.Logger configured with the given log level
// and optional log file. Output is duplicated to both stdout and the file.
// Accepted values (AGENTS §11 — the shared log_level key must mean the
// same thing in Go and Python): DEBUG, INFO, WARN, WARNING
// ERROR. WARNING is Python's name for the warn level; an unknown value
// falls back to INFO and says so in the log instead of failing silently.
func setupLogger(level string, logFile string) *slog.Logger {
	var logLevel slog.Level
	known := true
	switch strings.ToUpper(level) {
	case "DEBUG":
		logLevel = slog.LevelDebug
	case "INFO":
		logLevel = slog.LevelInfo
	case "WARN", "WARNING":
		logLevel = slog.LevelWarn
	case "ERROR":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
		known = false
	}

	// io.MultiWriter instead of a hand-rolled dual writer: the mutex it
	// carried is one the standard logger already provides.
	writers := []io.Writer{os.Stdout}
	if logFile != "" {
		dir := filepath.Dir(logFile)
		if dir != "" && dir != "." {
			// Checked: silently skipping the directory made the log file
			// failure look like a permissions problem.
			if err := os.MkdirAll(dir, 0755); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: cannot create log directory %s: %v\n", dir, err)
			}
		}
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: cannot open log file %s: %v\n", logFile, err)
		} else {
			writers = append(writers, f)
		}
	}

	logger := slog.New(slog.NewTextHandler(io.MultiWriter(writers...), &slog.HandlerOptions{
		Level: logLevel,
	}))
	if !known {
		logger.Warn("unknown log_level — using INFO",
			"log_level", level,
			"accepted", "DEBUG, INFO, WARN, WARNING, ERROR")
	}
	return logger
}

// signalContext creates a context that is cancelled when SIGINT or SIGTERM
// is received, enabling graceful shutdown.
func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		select {
		case sig := <-sigChan:
			fmt.Printf("\nReceived signal %v, shutting down gracefully...\n", sig)
			cancel()
		case <-ctx.Done():
		}
	}()

	return ctx, cancel
}

// createStrategy instantiates a strategy based on the config. An unknown
// strategy name is an error, not something to silently fall back from:
// the client must not play a strategy the configuration did not ask for
// (parity with Python's build_strategy).
func createStrategy(strategyName string, logger *slog.Logger) (strategy.Strategy, error) {
	switch strings.ToLower(strategyName) {
	case "simple":
		return strategy.NewSimpleStrategy(logger), nil
	default:
		return nil, fmt.Errorf("unknown strategy %q (available: \"simple\")", strategyName)
	}
}
