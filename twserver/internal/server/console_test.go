package server

import (
	"os"
	"strings"
	"testing"
	"time"

	"twserver/internal/game"
)

// startConsoleWithFakeStdin starts the interactive console with os.Stdin
// replaced by the read end of a pipe and returns the write end, which the
// test uses as a "keyboard". Cleanup closes the pipe (EOF ends the console
// loop) and restores os.Stdin. Tests in this package run sequentially, so
// swapping the global is safe.
func startConsoleWithFakeStdin(t *testing.T, srv *Server) *os.File {
	t.Helper()
	old := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdin = r
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Console()
	}()
	t.Cleanup(func() {
		w.Close()
		<-done
		os.Stdin = old
	})
	return w
}

// waitEngineState polls cond until the deadline.
func waitEngineState(e *game.Engine, cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

// TestConsole_EnterAfterGameOverStopsServer: the console loop is the sole
// owner of stdin (twserver/AGENTS §15.5). Enter (an empty line) once the game
// is over must stop the server. Previously gameOverHandler ran a second
// bufio.Scanner on os.Stdin, so the Enter press was consumed by the console
// loop and the server stayed stuck in the game-over state.
func TestConsole_EnterAfterGameOverStopsServer(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	defer srv.Shutdown()

	// The engine never advances turns with no registered players, so the
	// match needs at least one participant (it passes by timeout).
	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	keys := startConsoleWithFakeStdin(t, srv)

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to report a fresh start, got started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, engine.IsGameOver, 5*time.Second) {
		t.Fatal("game did not reach game over")
	}

	// Enter — the console must translate it into a full stop.
	if _, err := keys.Write([]byte("\n")); err != nil {
		t.Fatalf("write enter: %v", err)
	}
	if !waitEngineState(engine, func() bool { return !engine.IsGameOver() }, 5*time.Second) {
		t.Fatal("Enter after game over did not stop the game (engine still reports game over)")
	}
	if srv.engine.Status().Turn != 0 {
		t.Errorf("expected turn counter reset by StopGame, got turn %d", srv.engine.Status().Turn)
	}
}

// TestConsole_StdinClosedStopsGameOnGameOver: with stdin at EOF (headless run,
// redirected /dev/null) nobody can press Enter, so the game-over handler must
// stop the match itself instead of waiting forever (twserver/AGENTS §15.5).
func TestConsole_StdinClosedStopsGameOnGameOver(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	cfg := &GameConfig{
		MaxPlayers: 2,
		MaxTurns:   1,
		Width:      10,
		Height:     10,
		TurnDelay:  "50ms",
		ResultsDir: t.TempDir(),
	}
	srv := NewWithConfig(engine, cfg)
	defer srv.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	keys := startConsoleWithFakeStdin(t, srv)
	keys.Close() // stdin EOF — the console loop gives up on stdin

	deadline := time.Now().Add(5 * time.Second)
	for !srv.stdinIsClosed() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !srv.stdinIsClosed() {
		t.Fatal("console did not mark stdin closed after EOF")
	}

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to report a fresh start, got started=%v err=%v", started, err)
	}

	// Players are cleared and the turn counter reset only by StopGame, so
	// this pair of conditions can only hold once the game-over handler has
	// stopped the match on its own.
	stopSeen := waitEngineState(engine, func() bool {
		st := engine.Status()
		return st.Players == 0 && st.Turn == 0
	}, 5*time.Second)
	if !stopSeen {
		st := engine.Status()
		t.Fatalf("game over with closed stdin did not stop the match (turn=%d players=%d gameOver=%v)",
			st.Turn, st.Players, st.GameOver)
	}
}

// TestConsole_EnterBeforeGameOverIsNoOp: an empty line while the match is
// still running must not stop it — Enter means "stop" only in the game-over
// state (twserver/AGENTS §15.5).
func TestConsole_EnterBeforeGameOverIsNoOp(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1000,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	defer srv.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	keys := startConsoleWithFakeStdin(t, srv)

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to report a fresh start, got started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, func() bool { return engine.Status().Turn > 0 }, 5*time.Second) {
		t.Fatal("turns did not advance")
	}

	if _, err := keys.Write([]byte("\n")); err != nil {
		t.Fatalf("write enter: %v", err)
	}

	time.Sleep(200 * time.Millisecond)
	if engine.IsGameOver() {
		t.Fatal("empty line must not stop a running game")
	}
	if engine.Status().Turn == 0 {
		t.Fatal("event loop stopped after an empty line")
	}
}

// TestConsole_ResultsPrintsRoundManagerTable (audit #83): the console
// "results" command must reuse the RoundManager table (Territory/Score/Mark
// columns and the shared file naming), not a second private implementation.
// The fixture deliberately uses New() (config == nil): the old duplicate
// dereferenced s.config.ResultsDir and panicked on this path.
func TestConsole_ResultsPrintsRoundManagerTable(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1000,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	resultsDir := t.TempDir()
	srv.rounds.SetResultsDir(resultsDir)
	defer srv.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	keys := startConsoleWithFakeStdin(t, srv)
	if _, err := keys.Write([]byte("results\n")); err != nil {
		t.Fatalf("write results: %v", err)
	}

	var content []byte
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(resultsDir)
		if err == nil {
			for _, e := range entries {
				// Text record only: each save also writes a paired HTML
				// snapshot (audit #112) which sorts first by name.
				if !strings.HasSuffix(e.Name(), ".txt") {
					continue
				}
				if b, err := os.ReadFile(resultsDir + "/" + e.Name()); err == nil && len(b) > 0 {
					content = b
					break
				}
			}
		}
		if content != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if content == nil {
		t.Fatal("results command did not save a results file")
	}
	text := string(content)
	// The RoundManager table columns — the console duplicate printed neither.
	for _, want := range []string{"Territory", "Mark"} {
		if !strings.Contains(text, want) {
			t.Errorf("results file missing column %q:\n%s", want, text)
		}
	}
}

// TestConsole_ResultsKeepsSingleRecordPerMatch (audit #151): the console
// "results" command used to call PrintResults directly, outside the shared
// save contract — every keypress minted a new record file for the same
// match, and a press racing the game over/stop save could collide inside
// uniqueResultsPath (stat-then-truncate). The command must go through
// recordResults: one record per match, whatever save path claims it first.
func TestConsole_ResultsKeepsSingleRecordPerMatch(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1000,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	resultsDir := t.TempDir()
	srv.rounds.SetResultsDir(resultsDir)
	defer srv.Shutdown()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	keys := startConsoleWithFakeStdin(t, srv)
	if _, err := keys.Write([]byte("results\nresults\nresults\n")); err != nil {
		t.Fatalf("write results: %v", err)
	}

	// Wait for the first record, then give the other two presses time to
	// mint extra files (the old code wrote one per keypress).
	deadline := time.Now().Add(5 * time.Second)
	for len(listResultsTexts(t, resultsDir)) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if files := listResultsTexts(t, resultsDir); len(files) == 0 {
		t.Fatal("results command did not save a results file")
	}
	time.Sleep(500 * time.Millisecond)
	if files := listResultsTexts(t, resultsDir); len(files) != 1 {
		t.Errorf("3 results presses left %d record files, want 1: %v", len(files), files)
	}

	// Stopping the match must not add a second record either — the flag is
	// match-scoped (audit #111).
	srv.StopGame()
	time.Sleep(300 * time.Millisecond)
	if files := listResultsTexts(t, resultsDir); len(files) != 1 {
		t.Errorf("stop after console results left %d record files, want 1: %v", len(files), files)
	}
}

// TestConsole_QuitRunsShutdownHook (audit #154): quit used to be
// s.Shutdown() followed by os.Exit(0) — in-flight HTTP/SSE responses were
// cut mid-write and the log file was never closed. The process owner
// (cmd/server) registers a shutdown hook that must run after the game
// teardown and before the exit.
func TestConsole_QuitRunsShutdownHook(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2, MaxTurns: 10, TurnDelay: 50 * time.Millisecond, Width: 10, Height: 10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())

	hookRan := make(chan struct{})
	srv.SetShutdownHook(func() {
		// Ordering: the game teardown must already be done when the hook
		// drains HTTP — the shutdown context is cancelled at hook time.
		srv.mu.Lock()
		cancelled := srv.shutdownCtx.Err() != nil
		srv.mu.Unlock()
		if !cancelled {
			t.Error("shutdown hook ran before Server.Shutdown cancelled the shutdown context")
		}
		close(hookRan)
	})

	oldExit := consoleExit
	exitCalled := make(chan int, 1)
	consoleExit = func(code int) { exitCalled <- code }
	defer func() { consoleExit = oldExit }()

	keys := startConsoleWithFakeStdin(t, srv)
	if _, err := keys.Write([]byte("quit\n")); err != nil {
		t.Fatalf("write quit: %v", err)
	}
	select {
	case <-hookRan:
	case <-time.After(5 * time.Second):
		t.Fatal("quit did not run the registered shutdown hook (audit #154)")
	}
	// The exit function is read by the console goroutine after the hook —
	// wait for that read before the deferred restore, otherwise the restore
	// races the read (and a real os.Exit could slip in).
	select {
	case code := <-exitCalled:
		if code != 0 {
			t.Errorf("quit exit code = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("quit did not call the exit function after the hook")
	}
}
