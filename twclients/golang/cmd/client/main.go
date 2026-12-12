package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"twclient/internal/api"
	"twclient/internal/config"
	"twclient/internal/game"
	"twclient/internal/models"
	"twclient/internal/strategy"
)

// multiWriter writes slog output to both stdout and a log file.
type multiWriter struct {
	mu   sync.Mutex
	out  io.Writer
	file io.Writer
}

func (w *multiWriter) Write(p []byte) (n int, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		if _, ferr := w.file.Write(p); ferr != nil {
			return 0, ferr
		}
	}
	return w.out.Write(p)
}

func main() {
	// Command-line flags override config file values.
	server := flag.String("server", "", "Game server URL (e.g. http://localhost:8080)")
	name := flag.String("name", "", "Player name")
	configPath := flag.String("config", "config.json", "Path to config JSON file")
	logLevel := flag.String("log-level", "", "Log level: DEBUG, INFO, WARN, ERROR")
	flag.Parse()

	// Load configuration from JSON file.
	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading config: %v\n", err)
		os.Exit(1)
	}

	// Apply command-line overrides.
	if *server != "" {
		cfg.Server = *server
	}
	if *name != "" {
		cfg.PlayerName = *name
	}
	if *logLevel != "" {
		cfg.LogLevel = strings.ToUpper(*logLevel)
	}

	// Set up logger.
	logFile := ""
	if cfg.LogsDir != "" {
		logFile = filepath.Join(cfg.LogsDir, cfg.PlayerName+".log")
	}
	logger := setupLogger(cfg.LogLevel, logFile)

	logger.Info("starting Territory Wars client",
		"server", cfg.Server,
		"player", cfg.PlayerName,
		"strategy", cfg.Strategy,
	)

	// Create context with signal handling for graceful shutdown.
	ctx, cancel := signalContext()
	defer cancel()

	// Join the game. The returned client is used for the whole process:
	// the game loop's re-join reads the player name from this very
	// instance (l.api.PlayerName()), and Join() records the name on the
	// client that performed it. The old code joined on a throwaway
	// joinClient and handed the loop a second, nameless client — every
	// re-join then POSTed an empty name and the server answered 409
	// "player name is required", so re-join never worked at all and the
	// client died after StopGame instead of re-registering (audit #101).
	httpTimeout := time.Duration(cfg.HTTPTimeout) * time.Second
	logger.Info("registering player", "name", cfg.PlayerName, "http_timeout", httpTimeout)
	client, joinResp, err := joinServer(ctx, cfg, logger)
	if err != nil {
		logger.Error("failed to join game", "error", err)
		os.Exit(1)
	}
	logger.Info("joined game", "player_id", joinResp.PlayerID, "websocket_url", joinResp.WebsocketURL)
	defer client.Close()

	// Create strategy. An unknown name is a configuration error — exit 1
	// like the Python/C# clients instead of silently downgrading to
	// simple, which would run an algorithm the student did not write
	// (audit #94).
	strat, err := createStrategy(cfg.Strategy, logger)
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		client.Close()
		os.Exit(1)
	}

	// Create and run game loop.
	loop := game.NewWithLogger(client, strat, logger, cfg.MaxRetries)

	logger.Info("entering game loop", "max_retries", cfg.MaxRetries)
	if err := loop.Run(ctx); err != nil {
		logger.Error("game loop error", "error", err)
		os.Exit(1)
	}

	logger.Info("client exiting successfully")
}

// joinServer registers the player and returns the single API client the
// whole process must use — the game loop re-joins through it and needs
// the player name Join stored on it (see the comment in main).
func joinServer(ctx context.Context, cfg *config.Config, logger *slog.Logger) (*api.Client, *models.JoinResponse, error) {
	client := api.NewWithLogger(cfg.Server, "", logger)
	client.SetTimeout(time.Duration(cfg.HTTPTimeout) * time.Second)
	joinResp, err := client.Join(ctx, cfg.PlayerName)
	if err != nil {
		return nil, nil, err
	}
	return client, joinResp, nil
}

// setupLogger creates a slog.Logger configured with the given log level
// and optional log file. Output is duplicated to both stdout and the file.
func setupLogger(level string, logFile string) *slog.Logger {
	var logLevel slog.Level
	switch strings.ToUpper(level) {
	case "DEBUG":
		logLevel = slog.LevelDebug
	case "WARN":
		logLevel = slog.LevelWarn
	case "ERROR":
		logLevel = slog.LevelError
	default:
		logLevel = slog.LevelInfo
	}

	mw := &multiWriter{out: os.Stdout}
	if logFile != "" {
		dir := filepath.Dir(logFile)
		if dir != "" && dir != "." {
			os.MkdirAll(dir, 0755)
		}
		f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: cannot open log file %s: %v\n", logFile, err)
		} else {
			mw.file = f
		}
	}

	return slog.New(slog.NewTextHandler(mw, &slog.HandlerOptions{
		Level: logLevel,
	}))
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
// (parity with Python's build_strategy, audit #94).
func createStrategy(strategyName string, logger *slog.Logger) (strategy.Strategy, error) {
	switch strings.ToLower(strategyName) {
	case "simple":
		return strategy.NewSimpleStrategy(logger), nil
	default:
		return nil, fmt.Errorf("unknown strategy %q (available: \"simple\")", strategyName)
	}
}
