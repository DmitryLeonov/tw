package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// mockGameServer serves the endpoints run() touches before the game loop
// settles: join handshake, HTTP state (turn never advances), and a silent
// but healthy WebSocket. joinStatus lets tests force a join rejection.
func mockGameServer(t *testing.T, joinStatus int) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/join":
			if joinStatus != http.StatusCreated {
				w.WriteHeader(joinStatus)
				io.WriteString(w, `{"error":"match is full"}`)
				return
			}
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p1","token":"t1","websocket_url":"/ws"}`)
		case "/api/v1/state":
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"turn":0,"game_over":false,"player_id":"p1"}`)
		case "/ws":
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// writeConfig drops a minimal config file into the test's temp dir.
func writeConfig(t *testing.T, strategy string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"player_name":"TestBot","http_timeout":5,"log_level":"ERROR","strategy":"` + strategy + `"}`
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRunExitsZeroOnCancellation: Ctrl+C is the documented
// way to stop the client (signalContext), and Run reports it as
// context.Canceled. The old main logged it as "game loop error" and
// os.Exit(1)-ed, while the Python client prints "Interrupted by user"
// and exits 0 for the same scenario. run() must return 0.
func TestRunExitsZeroOnCancellation(t *testing.T) {
	srv := mockGameServer(t, http.StatusCreated)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel while the game loop is running — the Ctrl+C trajectory.
	time.AfterFunc(300*time.Millisecond, cancel)

	code := run(ctx, []string{"--config", writeConfig(t, "simple"), "--server", srv.URL})
	if code != 0 {
		t.Errorf("exit code = %d, want 0: cancellation is a graceful stop", code)
	}
}

// TestRunExitsZeroOnCancellationDuringJoin: pressing Ctrl+C before the
// loop starts is equally graceful — the join request fails with the
// context error, which must not be reported as a failure either.
func TestRunExitsZeroOnCancellationDuringJoin(t *testing.T) {
	srv := mockGameServer(t, http.StatusCreated)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled when run() starts

	code := run(ctx, []string{"--config", writeConfig(t, "simple"), "--server", srv.URL})
	if code != 0 {
		t.Errorf("exit code = %d, want 0: cancellation is a graceful stop", code)
	}
}

// TestRunExitsOneOnJoinFailure pins the other half: a real rejection by
// the server must still exit non-zero.
func TestRunExitsOneOnJoinFailure(t *testing.T) {
	srv := mockGameServer(t, http.StatusConflict)

	code := run(context.Background(), []string{"--config", writeConfig(t, "simple"), "--server", srv.URL})
	if code != 1 {
		t.Errorf("exit code = %d, want 1 for a join rejection", code)
	}
}

// TestRunExitsOneOnFatalRejoin: a re-join the server will never
// accept ("already registered", §13.2) is a real failure, not the graceful
// stop of §13.1.5/§13.4 — all three clients must report it with exit code 1.
// The mock drops the WebSocket right after the handshake, so the loop reaches
// the §13.2 recovery path: the state check fails with 401 and the re-join is
// rejected.
func TestRunExitsOneOnFatalRejoin(t *testing.T) {
	upgrader := websocket.Upgrader{}
	// Atomic: the handler runs on the server goroutines while the test reads
	// the counters after run() returns.
	var joins, wsDials atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/join":
			joins.Add(1)
			if joins.Load() == 1 {
				w.WriteHeader(http.StatusCreated)
				io.WriteString(w, `{"player_id":"p1","token":"t1","websocket_url":"/ws"}`)
				return
			}
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"player name \"TestBot\" already registered as p1"}`)
		case "/api/v1/state":
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":"unauthorized"}`)
		case "/ws":
			wsDials.Add(1)
			if wsDials.Load() == 1 {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				// Handshake accepted, then the socket dies without ever sending
				// an observation — the loop goes into recovery.
				_ = conn.Close()
				return
			}
			// Recovery dials are refused, so the client falls through to the
			// §13.2 state check and the re-join.
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"game already started — new players can join only before the start"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	done := make(chan int, 1)
	go func() {
		done <- run(context.Background(), []string{"--config", writeConfig(t, "simple"), "--server", srv.URL})
	}()
	select {
	case code := <-done:
		if code != 1 {
			t.Errorf("exit code = %d, want 1: a fatal re-join verdict is a failure, not a graceful stop", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run() did not stop after a fatal re-join verdict")
	}
	if got := joins.Load(); got != 2 {
		t.Errorf("join calls = %d, want 2 (initial join + one fatal re-join, no retries)", got)
	}
}

// TestRunExitsOneOnUnknownStrategy (parity): a configuration
// error exits 1 even though the join succeeded.
// TestRunExitsOneOnUnknownStrategy: an unknown strategy name is a
// configuration error — exit 1 — and it must be caught before the join:
// registration cannot be rolled back, so joining first would burn the
// player name and every later run would hit a fatal 409 "already
// registered" until the match is restarted (C# validates first too). The
// mock counts join calls; none may happen.
func TestRunExitsOneOnUnknownStrategy(t *testing.T) {
	var joins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/join":
			joins.Add(1)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"player_id":"p1","token":"t1","websocket_url":"/ws"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	code := run(context.Background(), []string{"--config", writeConfig(t, "bogus"), "--server", srv.URL})
	if code != 1 {
		t.Errorf("exit code = %d, want 1 for an unknown strategy", code)
	}
	if got := joins.Load(); got != 0 {
		t.Errorf("join calls = %d, want 0: strategy validation must precede registration", got)
	}
}

// TestRunExitsOneOnMalformedConfig: config.Load tolerates a missing file
// (defaults) but not broken JSON — that must be exit 1 as well.
func TestRunExitsOneOnMalformedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("{not json"), 0644); err != nil {
		t.Fatal(err)
	}
	if code := run(context.Background(), []string{"--config", path}); code != 1 {
		t.Errorf("exit code = %d, want 1 for a malformed config", code)
	}
}

// TestRunMissingConfigUsesDefaultsAndSaysSo: config.Load falls
// back to the defaults for an absent file (as the C# client does), but said
// nothing — an operator who typed --config wron.json silently got the
// default server, name and timeouts. The client must keep running and say
// which file it could not read.
func TestRunMissingConfigUsesDefaultsAndSaysSo(t *testing.T) {
	// Join answers 409 so run() returns quickly; the point is that it got
	// as far as the join, i.e. the missing file did not abort the startup.
	srv := mockGameServer(t, http.StatusConflict)
	missing := filepath.Join(t.TempDir(), "absent.json")

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := run(context.Background(), []string{"--config", missing, "--server", srv.URL})
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)

	if code != 1 {
		t.Errorf("exit code = %d, want 1 from the join rejection", code)
	}
	if !strings.Contains(string(out), "config file not found") {
		t.Errorf("missing config not reported, stdout=%q", string(out))
	}
	if !strings.Contains(string(out), "absent.json") {
		t.Errorf("warning does not name the file, stdout=%q", string(out))
	}
}

// TestRunTypeMismatchedConfigUsesDefaultsAndSaysSo: same startup contract as
// the missing file above. A syntactically valid file whose numeric key holds
// a string used to be a fatal "Error loading config" (exit 1) while the C#
// and Python clients started on the defaults with a warning — one scenario,
// two exit codes (§13.1.7). Such a key now keeps its default, the client gets
// as far as the join, and the substitution is logged.
func TestRunTypeMismatchedConfigUsesDefaultsAndSaysSo(t *testing.T) {
	var joins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/join" {
			joins.Add(1)
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"match is full"}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"http_timeout": "ten", "max_retries": "many"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	code := run(context.Background(), []string{"--config", path, "--server", srv.URL})
	os.Stdout = old
	w.Close()
	out, _ := io.ReadAll(r)

	if got := joins.Load(); got != 1 {
		t.Errorf("join calls = %d, want 1: an unusable config value must not abort the startup (stdout=%q)", got, string(out))
	}
	if code != 1 {
		t.Errorf("exit code = %d, want 1 from the join rejection, not from the config", code)
	}
	for _, want := range []string{"http_timeout", "max_retries", "not usable"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the substituted key %q is not reported, stdout=%q", want, string(out))
		}
	}
}

// TestRunWhitespaceCLIArgsFallBackToConfigThenDefaults pins §11.4 for the
// CLI layer: a whitespace-only flag counts as empty and must not reach the
// game. Python validates string keys after the merge and C# routes CLI
// values through IsNullOrWhiteSpace, so `--name "   "` starts those clients
// on the file/default name; a verbatim Go override registered a whitespace
// name, the server answered 409 "player name is required", and the same
// command line exited 1 in Go and 0 in the others (§13.1.7). Same for
// `--server "   "`: it used to build "   /api/v1/join" and die on the
// transport before any join was attempted.
func TestRunWhitespaceCLIArgsFallBackToConfigThenDefaults(t *testing.T) {
	var joined atomic.Value // join request body of the last request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/join" {
			body, _ := io.ReadAll(r.Body)
			joined.Store(string(body))
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"match is full"}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	// The config file supplies both the name and the server URL, so a
	// whitespace-only flag must fall back to the file value, not the default.
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"server":"`+srv.URL+`","player_name":"TestBot","http_timeout":5,"log_level":"ERROR","strategy":"simple"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	code := run(context.Background(), []string{
		"--config", path,
		"--server", "   ",
		"--name", "   ",
		"--log-level", "  ",
	})
	if code != 1 {
		t.Errorf("exit code = %d, want 1 from the join rejection", code)
	}
	body, ok := joined.Load().(string)
	if !ok {
		t.Fatal("the client never reached the join: a whitespace CLI value aborted the startup")
	}
	if !strings.Contains(body, `"name":"TestBot"`) {
		t.Errorf("join payload = %q, want the config name TestBot: a whitespace-only --name must count as empty", body)
	}
}

// TestSetupLoggerLevelParity (AGENTS §11): the shared log_level
// key must accept the same values in Go and Python — DEBUG, INFO, WARN,
// WARNING, ERROR. The old setupLogger knew only DEBUG/WARN/ERROR, so the
// Python value "WARNING" silently became INFO; unknown values now also say
// so in the log instead of failing silently. Levels are asserted through
// what actually reaches the log file (Go 1.22 slog has no Logger.Enabled).
func TestSetupLoggerLevelParity(t *testing.T) {
	tests := []struct {
		level       string // configured log_level
		wantVisible []string
		wantHidden  []string
		warnUnknown bool // log must contain the "unknown log_level" notice
	}{
		{level: "DEBUG", wantVisible: []string{"DEBUG", "INFO", "WARN", "ERROR"}},
		{level: "INFO", wantVisible: []string{"INFO", "WARN", "ERROR"}, wantHidden: []string{"DEBUG"}},
		{level: "WARN", wantVisible: []string{"WARN", "ERROR"}, wantHidden: []string{"DEBUG", "INFO"}},
		// WARNING is the Python name — old Go code fell through to INFO.
		{level: "WARNING", wantVisible: []string{"WARN", "ERROR"}, wantHidden: []string{"DEBUG", "INFO"}},
		{level: "ERROR", wantVisible: []string{"ERROR"}, wantHidden: []string{"DEBUG", "INFO", "WARN"}},
		// Unknown value: INFO behaviour plus an explicit warning in the log.
		{level: "TRACE", wantVisible: []string{"INFO", "WARN"}, wantHidden: []string{"DEBUG"}, warnUnknown: true},
	}
	for _, tc := range tests {
		t.Run(tc.level, func(t *testing.T) {
			logFile := filepath.Join(t.TempDir(), "bot.log")
			logger := setupLogger(tc.level, logFile)

			logger.Debug("d")
			logger.Info("i")
			logger.Warn("w")
			logger.Error("e")

			data, err := os.ReadFile(logFile)
			if err != nil {
				t.Fatalf("reading log file: %v", err)
			}
			text := string(data)
			for _, lvl := range tc.wantVisible {
				if !strings.Contains(text, "level="+lvl) {
					t.Errorf("log_level %q: %s record missing from the log file:\n%s", tc.level, lvl, text)
				}
			}
			for _, lvl := range tc.wantHidden {
				if strings.Contains(text, "level="+lvl) {
					t.Errorf("log_level %q: %s record must not reach the log file:\n%s", tc.level, lvl, text)
				}
			}
			if tc.warnUnknown && !strings.Contains(text, "unknown log_level") {
				t.Errorf("log_level %q: unknown value must warn in the log instead of silently using INFO:\n%s", tc.level, text)
			}
		})
	}
}

// TestSetupLoggerUnwritableLogPath (AGENTS §12.1): an unreachable log path
// must degrade to console-only — a warning on stderr and a working logger —
// not abort the client. Python and C# copy this wording and behaviour; the
// failure path had no pin anywhere.
func TestSetupLoggerUnwritableLogPath(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), 0644); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(blocked, "bot.log") // parent is a regular file

	// setupLogger warns through os.Stderr (fmt.Fprintf reads the variable
	// at call time), so a temp file captures the warnings.
	stderrFile, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = stderrFile
	logger := setupLogger("INFO", logFile)
	os.Stderr = oldStderr
	defer stderrFile.Close()

	if logger == nil {
		t.Fatal("setupLogger must return a working logger even without the file handler")
	}
	warning, err := os.ReadFile(stderrFile.Name())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cannot create log directory", "cannot open log file"} {
		if !strings.Contains(string(warning), want) {
			t.Errorf("stderr must contain %q, got %q", want, string(warning))
		}
	}
	// Stat under a regular file answers ENOTDIR, not ENOENT — any error
	// means there is no log file there.
	if _, err := os.Stat(logFile); err == nil {
		t.Error("no log file may be created under a non-directory parent")
	}
}
