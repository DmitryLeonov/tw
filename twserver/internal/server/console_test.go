package server

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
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

// syncBuf is a log.Writer() target safe to read from the test goroutine
// while server goroutines keep logging (the wording tests capture the log
// stream while the game-over handler and the console loop write to it).
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitForLog polls the captured stream until substr shows up.
func waitForLog(b *syncBuf, substr string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(b.String(), substr) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return strings.Contains(b.String(), substr)
}

// captureLog redirects the standard logger into a syncBuf for the duration
// of the test.
func captureLog(t *testing.T) *syncBuf {
	t.Helper()
	b := &syncBuf{}
	oldOut := log.Writer()
	log.SetOutput(b)
	t.Cleanup(func() { log.SetOutput(oldOut) })
	return b
}

// TestConsole_EnterAfterGameOverStopsServer: the console loop is the sole
// owner of stdin (twserver/AGENTS §15.5). Enter (an empty line) once the game
// is over must stop the game — StopGame, the server process keeps running
// and waits for the next match. Previously gameOverHandler ran a second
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

// TestConsole_GameOverWording: the game-over messages promised
// "Press Enter to stop the server" and logged "Server stopped. Waiting for
// start." although the server process keeps running — Enter runs StopGame
// and switches the server into the waiting-for-the-next-match state
// (registration reopens, clients re-join per twclients/AGENTS §13.4).
// The wording must describe exactly that.
func TestConsole_GameOverWording(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	// NewWithConfig installs the game-over prompt handler (New() does not).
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

	// The prompt and the Enter branch go through log.Printf — capture the
	// log stream for the whole match.
	logs := captureLog(t)

	keys := startConsoleWithFakeStdin(t, srv)
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to report a fresh start, got started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, engine.IsGameOver, 5*time.Second) {
		t.Fatal("game did not reach game over")
	}
	if !waitForLog(logs, "Game over.", 5*time.Second) {
		t.Fatal("game over prompt was never logged")
	}

	prompt := logs.String()
	if !strings.Contains(prompt, "Press Enter to stop the game") {
		t.Errorf("game over prompt must say Enter stops the GAME, got:\n%s", prompt)
	}
	if strings.Contains(prompt, "stop the server") {
		t.Errorf("game over prompt still promises to stop the server:\n%s", prompt)
	}

	if _, err := keys.Write([]byte("\n")); err != nil {
		t.Fatalf("write enter: %v", err)
	}
	if !waitEngineState(engine, func() bool { return !engine.IsGameOver() }, 5*time.Second) {
		t.Fatal("Enter after game over did not stop the game")
	}
	if !waitForLog(logs, "Game stopped. Waiting for start.", 5*time.Second) {
		t.Fatal("Enter branch never logged the waiting-for-start line")
	}
	out := logs.String()
	if !strings.Contains(out, "Stopping game...") {
		t.Errorf("Enter branch missing \"Stopping game...\" in:\n%s", out)
	}
	if strings.Contains(out, "Server stopped") {
		t.Errorf("Enter branch logs \"Server stopped\" although the process keeps running:\n%s", out)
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

	// The auto-stop branch must describe the game stop, not a
	// server shutdown — the process keeps running in the waiting state.
	logs := captureLog(t)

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
	waitForLog(logs, "Game stopped. Waiting for start.", 5*time.Second)
	out := logs.String()
	for _, want := range []string{"Console stdin is closed — stopping the game", "Game stopped. Waiting for start."} {
		if !strings.Contains(out, want) {
			t.Errorf("closed-stdin game over missing %q in:\n%s", want, out)
		}
	}
	for _, bad := range []string{"stopping the server", "Server stopped"} {
		if strings.Contains(out, bad) {
			t.Errorf("closed-stdin game over still says %q although the process keeps running:\n%s", bad, out)
		}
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

// TestConsole_ResultsPrintsRoundManagerTable: the console
// "results" command must reuse the RoundManager table (Territory/Score/Mark
// columns and the shared file naming), not a second private implementation.
// The fixture deliberately uses New() (config == nil): the old duplicate
// dereferenced s.config.ResultsDir and panicked on this path.
//
// Since the printed table is what the command owes the operator
// during a match — the record file belongs to the finished match — so the
// columns are checked in stdout, and the shared file naming is checked after
// the stop.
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
	// The match has to enter the game loop, otherwise its stop is not a
	// record-worthy teardown (SaveResultsOnStop skips a match that never
	// started).
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, func() bool { return engine.Turn() >= 1 }, 5*time.Second) {
		t.Fatal("turns did not advance")
	}

	// The results table is printed with fmt to the os.Stdout global. Bracket
	// the console lifetime so no goroutine reads the global while it is being
	// replaced: the fake-stdin cleanup registered below ends the loop first
	// (cleanups run LIFO), then the stream is restored.
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	out := &syncBuf{}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 4096)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		os.Stdout = old
		w.Close()
		<-copied
		r.Close()
	})

	keys := startConsoleWithFakeStdin(t, srv)
	if _, err := keys.Write([]byte("results\n")); err != nil {
		t.Fatalf("write results: %v", err)
	}

	// The second table of the RoundManager implementation — a private
	// duplicate printed neither of the two tables.
	if !waitForLog(out, "=== Results by Name ===", 5*time.Second) {
		t.Fatal("results command did not print the RoundManager results table")
	}
	text := out.String()
	// The RoundManager table columns — the console duplicate printed neither.
	for _, want := range []string{"Territory", "Mark"} {
		if !strings.Contains(text, want) {
			t.Errorf("results output missing column %q:\n%s", want, text)
		}
	}

	// Stopping the match writes the record with the same columns and the
	// shared file naming (text record plus HTML snapshot).
	srv.StopGame()
	var content []byte
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		entries, err := os.ReadDir(resultsDir)
		if err == nil {
			for _, e := range entries {
				// Text record only: each save also writes a paired HTML
				// snapshot which sorts first by name.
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
		t.Fatal("stopping the match did not save a results file")
	}
	for _, want := range []string{"Territory", "Mark"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("results file missing column %q:\n%s", want, content)
		}
	}
}

// TestConsole_ResultsKeepsSingleRecordPerMatch: the console "results" command
// used to call PrintResults directly
// outside the shared save contract — every keypress minted a new record file
// for the same match, and a press racing the game over/stop save could
// collide inside uniqueResultsPair (stat-then-truncate). The command must go
// through recordResults: one record per match, whatever save path claims it
// first. A record also describes a finished match, so presses made while the
// match is running must leave the results directory alone.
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
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, func() bool { return engine.Turn() >= 1 }, 5*time.Second) {
		t.Fatal("turns did not advance")
	}

	keys := startConsoleWithFakeStdin(t, srv)
	if _, err := keys.Write([]byte("results\nresults\nresults\n")); err != nil {
		t.Fatalf("write results: %v", err)
	}

	// The presses print the current table but write nothing: the match is
	// still running, and three presses must not mint three
	// files.
	time.Sleep(500 * time.Millisecond)
	if files := listResultsTexts(t, resultsDir); len(files) != 0 {
		t.Errorf("3 mid-match results presses left %d record files, want 0: %v", len(files), files)
	}

	// Stopping the match produces its single record, and a later
	// press must not add another one.
	srv.StopGame()
	time.Sleep(300 * time.Millisecond)
	if files := listResultsTexts(t, resultsDir); len(files) != 1 {
		t.Fatalf("stop after console results left %d record files, want 1: %v", len(files), files)
	}
	if _, err := keys.Write([]byte("results\n")); err != nil {
		t.Fatalf("write results: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if files := listResultsTexts(t, resultsDir); len(files) != 1 {
		t.Errorf("results press after the match was recorded left %d record files, want 1: %v", len(files), files)
	}
}

// TestConsole_QuitRunsShutdownHook: quit used to be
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

// TestConsole_CommandsListedBeforeEveryPrompt: the command
// list must be re-printed before every input wait, not only once in the
// startup banner — in the Windows Terminal server tab the game logs scroll
// the banner away long before the operator types the next command.
func TestConsole_CommandsListedBeforeEveryPrompt(t *testing.T) {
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

	// The console UI text goes through fmt to the os.Stdout global —
	// capture it while the console goroutine writes. The swap and the
	// restore bracket the console lifetime (the fake-stdin cleanup ends
	// the loop before this pipe is closed), so no goroutine reads
	// os.Stdout concurrently with the swap.
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	out := &syncBuf{}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 4096)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		os.Stdout = old
		w.Close()
		<-copied
		r.Close()
	})

	keys := startConsoleWithFakeStdin(t, srv)

	const cmdLine = "Commands: start, stop, pause, resume, results, quit"
	// Two empty lines: with no game running they are no-ops, the loop just
	// re-prompts — so the list must appear once per prompt (startup + 2).
	for i := 0; i < 2; i++ {
		if _, err := keys.Write([]byte("\n")); err != nil {
			t.Fatalf("write enter: %v", err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for strings.Count(out.String(), cmdLine) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := strings.Count(out.String(), cmdLine); got < 3 {
		t.Errorf("command list must precede every prompt: got %d occurrences, want >= 3, output:\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), "=== Territory Wars Console ===") {
		t.Errorf("startup banner missing:\n%s", out.String())
	}
}

// TestHeadlessShutdown_SignalsRunQuitSequence: with stdin closed the console
// "quit" can never be typed, so SIGINT/SIGTERM must run the same shutdown
// sequence (twserver/AGENTS §5.5, §15.9) — otherwise a headless server (the
// way run.sh starts it) has no graceful stop at all. While stdin is still
// open the signals must be dropped: the server survives harness
// process-group kills. Driven through the channel seam instead of real
// process signals.
func TestHeadlessShutdown_SignalsRunQuitSequence(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   100,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())

	oldExit := consoleExit
	var codes []int
	consoleExit = func(code int) { codes = append(codes, code) }
	t.Cleanup(func() { consoleExit = oldExit })

	hookRan := false
	srv.SetShutdownHook(func() { hookRan = true })

	ch := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		srv.watchShutdownSignals(ch)
		close(done)
	}()

	// Interactive phase: stdin alive — the signal is received and dropped.
	ch <- syscall.SIGTERM
	select {
	case <-done:
		t.Fatal("watcher ran the shutdown sequence while stdin was open")
	case <-time.After(200 * time.Millisecond):
	}
	if len(codes) != 0 {
		t.Fatalf("exit called during the interactive phase: %v", codes)
	}

	// Headless phase: the console saw EOF — the next signal runs quit.
	srv.markStdinClosed()
	ch <- syscall.SIGINT
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("no shutdown sequence after SIGINT with stdin closed")
	}
	if len(codes) != 1 || codes[0] != 0 {
		t.Errorf("consoleExit calls: %v, want exactly [0]", codes)
	}
	if !hookRan {
		t.Error("the process-owner shutdown hook did not run")
	}
}

// TestConsole_ResultsAfterFailedSavePrintsTableOnce: when the record write
// fails (here: a results dir that cannot be created), a console `results`
// press must
// still print the table exactly once. PrintResults puts the table on stdout
// BEFORE any file IO, so the failed save must not make ShowResults print a
// second copy after it — the operator used to see the identical table
// back-to-back.
func TestConsole_ResultsAfterFailedSavePrintsTableOnce(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   1,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	// A results dir whose parent is a regular file: MkdirAll fails with
	// ENOTDIR for every user, including the root that test containers run
	// as (a chmod-based read-only dir would not stop root).
	blockedParent := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blockedParent, nil, 0o644); err != nil {
		t.Fatalf("create blocker file: %v", err)
	}
	srv.rounds.SetResultsDir(filepath.Join(blockedParent, "results"))
	defer srv.Shutdown()

	logs := captureLog(t)
	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	// The match ends on its own; the game-over save hits the read-only dir.
	// The log line proves that save attempt completed and released the
	// resultsSaved claim, so the console press below is deterministic.
	if !waitEngineState(engine, func() bool { return engine.IsGameOver() }, 5*time.Second) {
		t.Fatal("match did not finish")
	}
	if !waitForLog(logs, "failed to create results dir", 5*time.Second) {
		t.Fatal("game-over save never hit the blocked results dir")
	}

	// Capture stdout only now: the game-over path already had its table.
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	out := &syncBuf{}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 4096)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				out.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		os.Stdout = old
		w.Close()
		<-copied
		r.Close()
	})

	keys := startConsoleWithFakeStdin(t, srv)
	if _, err := keys.Write([]byte("results\n")); err != nil {
		t.Fatalf("write results: %v", err)
	}
	if !waitForLog(out, "=== Results by Name ===", 5*time.Second) {
		t.Fatalf("results press printed no table:\n%s", out.String())
	}
	// Give a would-be second print a window to arrive.
	time.Sleep(300 * time.Millisecond)
	text := out.String()
	if n := strings.Count(text, "=== Results by Name ==="); n != 1 {
		t.Errorf("results press printed the table %d times, want exactly 1:\n%s", n, text)
	}
}
