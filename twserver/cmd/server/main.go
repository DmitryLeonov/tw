package main

import (
	"context"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"twserver/internal/game"
	"twserver/internal/server"
)

func main() {
	// Command-line flags.
	configPath := flag.String("config", "", "Path to JSON config file (optional)")
	flag.Parse()

	// The listen port is resolved from the config value plus PORT once, the
	// same way for both startup paths: see resolvePort.
	// The player-cap and match-length defaults come from named constants so
	// the env-only and config-file paths cannot diverge.
	players := intEnv("MAX_PLAYERS", server.DefaultMaxPlayers)
	maxTurns := intEnv("MAX_TURNS", game.DefaultMaxTurns)
	// SSE broadcast gap; widened from the config below so the HTTP write
	// timeout can stay above it (see newHTTPServer).
	viewerInterval := 5 * time.Second

	var engine *game.Engine
	var srv *server.Server
	var logFile *os.File
	var cfg *server.GameConfig

	if *configPath != "" {
		// Load JSON config.
		loaded, err := server.LoadConfig(*configPath)
		if err != nil {
			log.Fatalf("Failed to load config: %v", err)
		}
		cfg = loaded
		log.Printf("Loaded config from %s", *configPath)
		log.Printf("MarkRate=%d MarkThreshold=%d", cfg.MarkRate, cfg.MarkThreshold)

		// Duplicate the log into stdout and the log file configured below
		// (io.MultiWriter — the hand-rolled dual writer it replaces added a
		// mutex the logger already provides).
		writers := []io.Writer{os.Stdout}
		if cfg.LogsDir != "" {
			if err := os.MkdirAll(cfg.LogsDir, 0755); err != nil {
				log.Fatalf("Failed to create logs dir %s: %v", cfg.LogsDir, err)
			}
			logPath := filepath.Join(cfg.LogsDir, "server.log")
			f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
			if err != nil {
				log.Fatalf("Failed to open log file %s: %v", logPath, err)
			}
			logFile = f
			writers = append(writers, f)
			log.Printf("Logging to %s", logPath)
		}
		// LoadConfig guarantees a results directory (DefaultResultsDir when
		// the config omits results_dir), so the record location never depends
		// on the working directory the launcher started the server from.
		if err := os.MkdirAll(cfg.ResultsDir, 0755); err != nil {
			log.Fatalf("Failed to create results dir %s: %v", cfg.ResultsDir, err)
		}
		log.SetOutput(io.MultiWriter(writers...))

		// Override with env vars if set. PORT is handled once below for both
		// startup paths.
		if mp := env("MAX_PLAYERS", ""); mp != "" {
			cfg.MaxPlayers = intEnv("MAX_PLAYERS", cfg.MaxPlayers)
		}
		if mt := env("MAX_TURNS", ""); mt != "" {
			cfg.MaxTurns = intEnv("MAX_TURNS", cfg.MaxTurns)
		}
		turnDelay := resolveTurnDelay(cfg.TurnDelay)
		if d, err := time.ParseDuration(cfg.ViewerUpdateInterval); err == nil && d > 0 {
			viewerInterval = d
		}

		engine = game.NewEngine(game.Config{
			MaxPlayers:    cfg.MaxPlayers,
			MaxTurns:      cfg.MaxTurns,
			TurnDelay:     turnDelay,
			Width:         cfg.Width,
			Height:        cfg.Height,
			MarkRate:      cfg.MarkRate,
			MarkThreshold: cfg.MarkThreshold,
		})

		srv = server.NewWithConfig(engine, cfg)
	} else {
		// No config file: built-in defaults (bots disabled). Production
		// always runs through NewWithConfig so behavior cannot diverge
		// between configured and unconfigured startups.
		cfg = server.DefaultConfig()
		cfg.MaxPlayers = players
		cfg.MaxTurns = maxTurns
		turnDelay := resolveTurnDelay(cfg.TurnDelay)
		cfg.TurnDelay = turnDelay.String()
		engine = game.NewEngine(game.Config{
			MaxPlayers:    cfg.MaxPlayers,
			MaxTurns:      cfg.MaxTurns,
			TurnDelay:     turnDelay,
			Width:         cfg.Width,
			Height:        cfg.Height,
			MarkRate:      cfg.MarkRate,
			MarkThreshold: cfg.MarkThreshold,
		})
		srv = server.NewWithConfig(engine, cfg)
	}

	// One port resolution for both startup paths: PORT overrides the
	// configured port, an unset or invalid PORT keeps it.
	port := resolvePort(cfg.Port)

	// Routing table (API + viewer + JSON 404 for unknown /api/v1/* paths)
	// is owned by the server package so it is testable.
	handler := srv.Handler()

	addr := ":" + strconv.Itoa(port)
	log.Printf("Territory Wars server listening on %s", addr)
	log.Printf("WebSocket: ws://localhost:%d/ws?token=PLAYER_TOKEN", port)
	if viewer := srv.GetViewer(); viewer != nil {
		log.Printf("Viewer: http://localhost:%d/viewer", port)
	}

	httpServer := newHTTPServer(addr, withCORS(handler), viewerInterval)

	// Console "quit" runs this hook between the game shutdown and os.Exit:
	// drain in-flight HTTP/SSE for a bounded window, force-close whatever is
	// still open afterwards (long-lived SSE streams outlive the window),
	// then close the log file so the process leaves a complete server.log
	// instead of cutting responses mid-write.
	srv.SetShutdownHook(func() {
		ctx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		defer cancel()
		if err := httpServer.Shutdown(ctx); err != nil {
			log.Printf("HTTP drain incomplete: %v — closing remaining connections", err)
			if cerr := httpServer.Close(); cerr != nil {
				log.Printf("HTTP close: %v", cerr)
			}
		}
		if logFile != nil {
			if err := logFile.Close(); err != nil {
				log.Printf("Failed to close log file: %v", err)
			}
		}
	})

	// SIGINT/SIGTERM never kill the process while the console is interactive:
	// the server must survive harness process-group kills. Once the console
	// has seen stdin EOF — a headless start: nohup, stdin from /dev/null —
	// "quit" can never be typed, and the watcher runs the same shutdown
	// sequence on those two signals instead, so the process keeps a graceful
	// stop path (twserver/AGENTS §5.5, §15.9).
	go srv.WatchHeadlessShutdown()

	// Interactive console.
	go srv.Console()

	// http.ErrServerClosed is not a failure: it is what the console-quit
	// shutdown hook produces when it drains the server. In that case the
	// console goroutine performs the final os.Exit(0) right after the hook,
	// so main must park instead of returning — returning here would exit
	// the process while the hook is still draining.
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("HTTP server failed: %v", err)
	}
	select {}
}

// HTTP protection timeouts (root AGENTS §8: network operations must have
// timeouts). Without them a slow or dead client pins a connection
// goroutine forever (Slowloris-style header stalls, half-sent bodies,
// idle keep-alive sockets). They are vars so tests can shrink the windows.
//
// Hijacked WebSocket connections are outside these timeouts: after the
// upgrade the WS handler arms its own read/write deadlines.
//
// WriteTimeout bounds one request, not one flush: net/http arms the write
// deadline once when the request starts and does not re-arm it on every
// flush. That used to cut the viewer SSE stream when the window expired
// (60 s by default) — the page flashed "Disconnected" once a minute for the
// EventSource retry window. ServeEvents keeps such streams alive by
// re-arming a bounded per-write deadline through its own
// http.NewResponseController (viewerWriteWait/armWriteDeadline in
// viewer.go); releasing the deadline entirely — the first fix — parked the
// handler forever on a peer that stopped reading. The floor here stays well
// above the viewer_update_interval broadcast gap for every other response.
var (
	httpReadHeaderTimeout = 10 * time.Second
	httpReadTimeout       = 30 * time.Second
	httpIdleTimeout       = 120 * time.Second
	httpWriteTimeoutFloor = 60 * time.Second
)

// httpShutdownTimeout bounds the console-quit drain of in-flight HTTP
// requests; streams still open when it expires are force-closed.
const httpShutdownTimeout = 5 * time.Second

func httpWriteTimeout(viewerInterval time.Duration) time.Duration {
	if w := viewerInterval + 30*time.Second; w > httpWriteTimeoutFloor {
		return w
	}
	return httpWriteTimeoutFloor
}

func newHTTPServer(addr string, handler http.Handler, viewerInterval time.Duration) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout(viewerInterval),
		IdleTimeout:       httpIdleTimeout,
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// defaultTurnDelaySeconds is the turn period used when neither
// TURN_DELAY_SECONDS nor a usable turn_delay from config.json is available.
const defaultTurnDelaySeconds = 15

// resolveTurnDelay returns the turn period for this startup:
// TURN_DELAY_SECONDS (whole seconds) wins over turn_delay from config.json;
// an unset variable keeps the configured value, a non-positive or unparsable
// one falls back to defaultTurnDelaySeconds — the same soft validation the
// other numeric parameters get (twserver/AGENTS §10).
//
// The variable used to be called TURN_TIMEOUT_SECONDS. It was renamed together
// with the pacing fix: a turn is now exactly turn_delay long, so
// the value is the turn period, not a wait ceiling. The old name is not read
// any more — a script still setting it gets the configured turn_delay, which
// is why the name is pinned by TestResolveTurnDelay.
func resolveTurnDelay(cfgTurnDelay string) time.Duration {
	if v := os.Getenv("TURN_DELAY_SECONDS"); v != "" {
		return time.Duration(intEnv("TURN_DELAY_SECONDS", defaultTurnDelaySeconds)) * time.Second
	}
	if d, err := time.ParseDuration(cfgTurnDelay); err == nil {
		return d
	}
	return defaultTurnDelaySeconds * time.Second
}

func intEnv(key string, fallback int) int {
	v, err := strconv.Atoi(os.Getenv(key))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

// resolvePort returns the listen port for this startup: PORT (read as a
// number) wins over the configured port; an unset, unparsable or
// non-positive PORT keeps the configured one — the same soft rule the other
// numeric parameters get (twserver/AGENTS §10).
//
// PORT used to be read twice: as a string for the config-less startup, which
// accepted PORT=abc into the address ":abc" and PORT=0 into a randomly chosen
// port, and as a number only when a config file was given. The
// name is pinned by TestResolvePort.
func resolvePort(cfgPort int) int {
	if p := intEnv("PORT", 0); p > 0 {
		return p
	}
	return cfgPort
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
