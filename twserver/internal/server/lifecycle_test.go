package server

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"twserver/internal/game"
)

// newLifecycleTestServer builds a minimal Server (no config, no bots) with a
// fast turn clock for lifecycle concurrency tests.
func newLifecycleTestServer(t *testing.T) *Server {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 3,
		MaxTurns:   200,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	// The concurrency tests below run matches to completion; keep their
	// results files out of the package directory.
	srv.rounds.SetResultsDir(t.TempDir())
	t.Cleanup(srv.Shutdown)
	return srv
}

// TestStartGame_ConcurrentSingleStarter: racing StartGame calls must close
// gameStarted exactly once (double close panics) and exactly one caller may
// observe the not-yet-started state.
func TestStartGame_ConcurrentSingleStarter(t *testing.T) {
	srv := newLifecycleTestServer(t)

	// An empty roster is refused, so the race needs a participant for the
	// winner to have something to start.
	if _, err := srv.engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	var wg sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if fresh, _ := srv.StartGame(); fresh {
				mu.Lock()
				started++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if started != 1 {
		t.Errorf("expected exactly 1 of 8 concurrent StartGame calls to report the start, got %d", started)
	}
}

// TestServer_ConcurrentStartStopStorm: concurrent StartGame/StopGame from
// multiple goroutines (HTTP + console + game-over handler entry points) must
// not panic and must leave exactly one live event loop: a clean stop followed
// by a start still advances turns.
func TestServer_ConcurrentStartStopStorm(t *testing.T) {
	srv := newLifecycleTestServer(t)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			srv.StartGame()
		}()
		go func() {
			defer wg.Done()
			srv.StopGame()
		}()
	}
	wg.Wait()

	// Deterministic tail: after the storm the server must still behave —
	// stop cleanly, register a player, start again and see turns advance.
	// The join comes before the start: StopGame tore the match down and
	// reopened registration, and StartGame refuses an empty roster. (Inside
	// the storm most starts are refused for the same reason — what matters
	// there is that no call panics and exactly one loop survives.)
	srv.StopGame()
	player, err := srv.engine.Join("P1")
	if err != nil {
		t.Fatalf("join after storm: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to succeed after StopGame, got started=%v err=%v", started, err)
	}
	srv.rounds.Connect(player.ID)

	turn0 := srv.engine.Turn()
	deadline := time.Now().Add(3 * time.Second)
	for srv.engine.Turn() == turn0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if srv.engine.Turn() == turn0 {
		t.Fatal("event loop did not advance turns after concurrent start/stop storm")
	}
}

// TestServer_StopGameConcurrentWithGameOverHandler mirrors the production
// race between the game-over handler goroutine and a console/API stop: both
// call StopGame concurrently. Neither may panic and the loop must restart.
func TestServer_StopGameConcurrentWithGameOverHandler(t *testing.T) {
	srv := newLifecycleTestServer(t)
	if _, err := srv.engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	srv.StartGame()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.StopGame()
		}()
	}
	wg.Wait()

	// The last StopGame must have left a running loop: Ready closes after
	// the restart once the game is started again. StopGame cleared the
	// roster, so the start needs a participant.
	if _, err := srv.engine.Join("P1"); err != nil {
		t.Fatalf("join after stop: %v", err)
	}
	srv.StartGame()
	select {
	case <-srv.rounds.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("round manager did not become ready after concurrent StopGame calls")
	}
}

// TestBotManager_ConcurrentShutdownResetContext: bot lifecycle calls racing
// with each other must be free of data races on ctx/cancel (the bot
// goroutines must not read bm.ctx unlocked).
func TestBotManager_ConcurrentShutdownResetContext(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 3,
		MaxTurns:   200,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	gameStarted := make(chan struct{})
	close(gameStarted)
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	defer rm.Shutdown()

	agents, err := BuildBotList(&GameConfig{BotsEnabled: true, MaxPlayers: 3})
	if err != nil {
		t.Fatalf("build bot list: %v", err)
	}
	bm := NewBotManager(engine, rm, agents)
	if err := bm.StartBotsOnDemand(2); err != nil {
		t.Fatalf("start bots: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bm.Count()
			bm.BotIDs()
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		bm.Shutdown()
	}()
	go func() {
		defer wg.Done()
		bm.ResetContext()
	}()
	wg.Wait()
}

// TestStartGame_FinishedMatchRefused: a match that ended naturally (max
// turns) stays game over until it is stopped. StartGame must not reopen it:
// previously it called ResetStopped, so Join accepted new clients into a
// dead match where every action was rejected with "game is over".
func TestStartGame_FinishedMatchRefused(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 3,
		MaxTurns:   1,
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
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected fresh start, got started=%v err=%v", started, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for !engine.IsGameOver() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !engine.IsGameOver() {
		t.Fatal("game did not reach game over")
	}

	// Re-start must be refused and must not reopen the finished match.
	if started, err := srv.StartGame(); started || err == nil {
		t.Fatalf("expected StartGame to refuse a finished match, got started=%v err=%v", started, err)
	}
	if !engine.IsGameOver() {
		t.Fatal("refused StartGame must leave the match game over")
	}
	if _, err := engine.Join("P2"); err == nil {
		t.Error("Join into a finished match must stay rejected")
	}

	// The HTTP surface reports the refusal as 409.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/start", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	srv.Start(rec, req)
	if rec.Code != http.StatusConflict {
		t.Errorf("expected 409 from /api/v1/start on a finished match, got %d: %s", rec.Code, rec.Body.String())
	}

	// Stop first, then a new match starts normally. StopGame cleared the
	// roster, so the new match needs a participant of its own; the join
	// that follows the restart proves registration is open again.
	srv.StopGame()
	if _, err := engine.Join("P2"); err != nil {
		t.Fatalf("join after stop: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("expected StartGame to succeed after StopGame, got started=%v err=%v", started, err)
	}
	if engine.IsGameOver() {
		t.Error("match restarted after StopGame must not be game over")
	}
	if _, err := engine.Join("P3"); err != nil {
		t.Errorf("Join after restart must be accepted: %v", err)
	}
}

// TestPause_DoesNotLeakIntoNextMatch: pause is match-scoped.
// StopGame tears the match down, so the paused flag must not survive into
// the next one — pause → stop → start has to produce a running match, not
// one frozen until an explicit resume.
func TestPause_DoesNotLeakIntoNextMatch(t *testing.T) {
	srv := newLifecycleTestServer(t)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatal(err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}

	// Let a couple of turns resolve, then pause and confirm the freeze.
	deadline := time.Now().Add(2 * time.Second)
	for engine.Turn() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if engine.Turn() == 0 {
		t.Fatal("turns did not advance before pause")
	}
	srv.Pause()
	time.Sleep(50 * time.Millisecond)
	frozen := engine.Turn()
	time.Sleep(400 * time.Millisecond)
	if engine.Turn() != frozen {
		t.Fatalf("turn advanced during pause: %d -> %d", frozen, engine.Turn())
	}

	srv.StopGame()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("restart: started=%v err=%v", started, err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for engine.Turn() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if engine.Turn() == 0 {
		t.Fatal("new match after pause→stop→start started paused: turn stayed 0")
	}
}

// TestPause_InRegistrationWindowDoesNotFreezeMatch: the other
// half of the match scoping — on the way IN. A `pause` pressed while the
// server waits for the start sets the flag with no match to freeze, and the
// event loop then entered the next match already paused: StartGame answered
// "started", the console said "Game started.", and turn 0 never resolved.
// The match hung until a Resume the operator had no reason to send. Both
// registration windows are covered: before the first start and after a
// StopGame.
func TestPause_InRegistrationWindowDoesNotFreezeMatch(t *testing.T) {
	srv := newLifecycleTestServer(t)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatal(err)
	}
	srv.Pause()

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for engine.Turn() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if engine.Turn() == 0 {
		t.Fatal("first match started paused: pause from the registration window froze turn 0")
	}

	srv.StopGame()
	srv.Pause()

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("restart: started=%v err=%v", started, err)
	}
	before := engine.Turn()
	deadline = time.Now().Add(3 * time.Second)
	for engine.Turn() == before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if engine.Turn() == before {
		t.Fatal("match after stop started paused: pause pressed while waiting for start survived into it")
	}
}

// TestNoDeadLifecycleAPIs: the only lifecycle entry points are
// StartGame/StopGame/Pause/Resume/Shutdown. ResetGameStarted existed on both
// Server and RoundManager with zero callers — StopGame performs the channel
// swap through resetGameStartedLocked — and was removed as dead code. This
// guard pins that the surface does not grow back.
func TestNoDeadLifecycleAPIs(t *testing.T) {
	for _, c := range []struct {
		what string
		typ  reflect.Type
	}{
		{"Server", reflect.TypeOf(&Server{})},
		{"RoundManager", reflect.TypeOf(&RoundManager{})},
	} {
		if _, ok := c.typ.MethodByName("ResetGameStarted"); ok {
			t.Errorf("%s.ResetGameStarted is dead code and must not exist", c.what)
		}
	}
}

// --- Results record for stopped matches ---

// newResultsTestServer builds a server whose results files land in a fresh
// temp dir the test can inspect.
func newResultsTestServer(t *testing.T, maxTurns int) (*Server, string) {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   maxTurns,
		TurnDelay:  50 * time.Millisecond,
		Width:      10,
		Height:     10,
	})
	srv := New(engine)
	resultsDir := t.TempDir()
	srv.rounds.SetResultsDir(resultsDir)
	t.Cleanup(srv.Shutdown)
	return srv, resultsDir
}

// saveCounter is a goroutine-safe log sink: the run() goroutine writes the
// "Results saved to ..." line, the test reads the count. Saves are counted
// through the log because it is written exactly once per results record,
// independently of file naming.
type saveCounter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *saveCounter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *saveCounter) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Count(c.buf.String(), "Results saved to")
}

// text returns everything the logger wrote so far — for tests that assert on
// log lines rather than on the save count.
func (c *saveCounter) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// captureSaveLog routes the package logger into a counter until stop is called.
func captureSaveLog() (*saveCounter, func()) {
	c := &saveCounter{}
	old := log.Writer()
	log.SetOutput(c)
	return c, func() { log.SetOutput(old) }
}

func waitForSaves(c *saveCounter, want int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if c.count() >= want {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return c.count() >= want
}

// listResultsTexts lists the text results records in dir. The HTML snapshot
// written next to each record is filtered out: these tests
// assert one save = one match record, and the snapshot pairing is covered
// by TestSaveResultsWritesTextAndSnapshot.
func listResultsTexts(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read results dir: %v", err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "results.") && strings.HasSuffix(e.Name(), ".txt") {
			names = append(names, e.Name())
		}
	}
	return names
}

// TestStopGameDuringMatchSavesResults: any stop of a running match has to
// leave the same results record as a match that finished on its own. Before
// the fix StopGame reset the engine without ever calling PrintResults, so a
// match ended through the console/API stop produced no file at all.
func TestStopGameDuringMatchSavesResults(t *testing.T) {
	srv, resultsDir := newResultsTestServer(t, 1000)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, func() bool { return engine.Turn() >= 2 }, 5*time.Second) {
		t.Fatal("turns did not advance")
	}
	// Freeze the match and confirm the counter is stable, so the recorded
	// turn count is checkable exactly (same pattern as 's test).
	srv.Pause()
	time.Sleep(60 * time.Millisecond)
	turns := engine.Turn()
	time.Sleep(300 * time.Millisecond)
	if engine.Turn() != turns {
		t.Fatalf("pause did not freeze the match: turn %d -> %d", turns, engine.Turn())
	}

	saves, stopCapture := captureSaveLog()
	srv.StopGame()
	stopCapture()

	if n := saves.count(); n != 1 {
		t.Errorf("expected exactly 1 results save for a stopped match, got %d", n)
	}
	files := listResultsTexts(t, resultsDir)
	if len(files) != 1 {
		t.Fatalf("stopped match left %d results files, want 1", len(files))
	}
	content, err := os.ReadFile(filepath.Join(resultsDir, files[0]))
	if err != nil {
		t.Fatalf("read results file: %v", err)
	}
	text := string(content)
	if !strings.Contains(text, "P1") {
		t.Errorf("results file must contain the match players:\n%s", text)
	}
	want := fmt.Sprintf("Turns played: %d of %d", turns, 1000)
	if !strings.Contains(text, want) {
		t.Errorf("results file must record the resolved turns (%q):\n%s", want, text)
	}
	if !strings.Contains(text, "Game over: no") {
		t.Errorf("a match stopped before its end must not look finished:\n%s", text)
	}
}

// TestStopGameBeforeStartWritesNoResults: stopping during registration is not
// the end of a game — no turns were played, so no record may be written.
func TestStopGameBeforeStartWritesNoResults(t *testing.T) {
	srv, resultsDir := newResultsTestServer(t, 1000)

	if _, err := srv.engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	saves, stopCapture := captureSaveLog()
	srv.StopGame()
	stopCapture()

	if n := saves.count(); n != 0 {
		t.Errorf("stopping before the match started saved %d results files, want 0", n)
	}
	if files := listResultsTexts(t, resultsDir); len(files) != 0 {
		t.Errorf("unexpected results files: %v", files)
	}
}

// TestStopGameAfterNaturalGameOverSavesOnce: the game-over path already saved
// the match, so StopGame must not write a second record — but the next match
// must get its own one (Restart clears the saved marker).
func TestStopGameAfterNaturalGameOverSavesOnce(t *testing.T) {
	srv, _ := newResultsTestServer(t, 1)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}

	saves, stopCapture := captureSaveLog()
	defer stopCapture()

	if !waitEngineState(engine, engine.IsGameOver, 5*time.Second) {
		t.Fatal("game did not reach game over")
	}
	if !waitForSaves(saves, 1, 5*time.Second) {
		t.Fatal("natural game over did not save results")
	}

	srv.StopGame()
	if n := saves.count(); n != 1 {
		t.Errorf("StopGame after a natural game over wrote a duplicate record (saves=%d)", n)
	}
}

// TestConsecutiveStoppedMatchesEachSave: the "already saved" marker is
// match-scoped — Restart clears it, so every stopped match leaves its own
// record even when the previous one was saved by the stop itself.
func TestConsecutiveStoppedMatchesEachSave(t *testing.T) {
	srv, _ := newResultsTestServer(t, 1000)
	engine := srv.engine

	saves, stopCapture := captureSaveLog()
	defer stopCapture()

	for round := 1; round <= 2; round++ {
		if _, err := engine.Join("P1"); err != nil {
			t.Fatalf("round %d join: %v", round, err)
		}
		if started, err := srv.StartGame(); !started || err != nil {
			t.Fatalf("round %d start: started=%v err=%v", round, started, err)
		}
		if !waitEngineState(engine, func() bool { return engine.Turn() >= 1 }, 5*time.Second) {
			t.Fatalf("round %d: turns did not advance", round)
		}
		srv.StopGame()
		if n := saves.count(); n != round {
			t.Errorf("after round %d expected %d results saves, got %d", round, round, n)
		}
	}
}

// TestShutdownDuringMatchSavesResults: console quit ends the process, so it
// must persist the running match's results before exiting — and stay
// idempotent when Shutdown runs again during cleanup.
func TestShutdownDuringMatchSavesResults(t *testing.T) {
	srv, resultsDir := newResultsTestServer(t, 1000)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, func() bool { return engine.Turn() >= 1 }, 5*time.Second) {
		t.Fatal("turns did not advance")
	}

	saves, stopCapture := captureSaveLog()
	srv.Shutdown()
	srv.Shutdown() // must not double-save
	stopCapture()

	if n := saves.count(); n != 1 {
		t.Errorf("quitting during a running match saved %d results files, want 1", n)
	}
	files := listResultsTexts(t, resultsDir)
	if len(files) != 1 {
		t.Fatalf("stopped match left %d results files, want 1", len(files))
	}
}

// TestStopGameWritesResultsIntoConfigDir: the results directory
// is a configuration value anchored to the config file, and it cannot be
// turned off — a config without results_dir still writes the record of a
// stopped match into <config dir>/results instead of into whatever working
// directory the server was launched from.
func TestStopGameWritesResultsIntoConfigDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"max_players": 2, "max_turns": 5000, "width": 10, "height": 10,` +
		` "turn_delay": "50ms", "bots_enabled": false}`
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	engine := game.NewEngine(game.Config{
		MaxPlayers: cfg.MaxPlayers,
		MaxTurns:   cfg.MaxTurns,
		TurnDelay:  50 * time.Millisecond,
		Width:      cfg.Width,
		Height:     cfg.Height,
	})
	srv := NewWithConfig(engine, cfg)
	t.Cleanup(srv.Shutdown)

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, func() bool { return engine.Turn() >= 1 }, 5*time.Second) {
		t.Fatal("turns did not advance")
	}
	srv.StopGame()

	files := listResultsTexts(t, filepath.Join(dir, DefaultResultsDir))
	if len(files) != 1 {
		t.Fatalf("expected one results file in %s/%s, got %v", dir, DefaultResultsDir, files)
	}
}

// TestShutdownSerializedUnderServerLock: Shutdown is a
// lifecycle entry like StartGame/StopGame and must hold s.mu for its whole
// sequence. The old body released s.mu after reading s.shutdownCancel, so a
// console `quit` racing with POST /api/v1/stop could read the OLD cancel and
// then call rounds.Shutdown() after StopGame's rounds.Restart() — a live HTTP
// server with a dead event loop, and a later StartGame would wait the full
// Ready() timeout and still report success. The window is microseconds wide
// and cannot be reproduced deterministically, so the rule is pinned at the
// source level (same approach as the client ProjectHygieneTests): Shutdown
// must lock s.mu and release it only via defer.
func TestShutdownSerializedUnderServerLock(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("reading server.go: %v", err)
	}
	text := string(src)
	const fn = "func (s *Server) Shutdown()"
	start := strings.Index(text, fn)
	if start < 0 {
		t.Fatal("Shutdown not found in server.go")
	}
	end := strings.Index(text[start+len(fn):], "\nfunc ")
	if end < 0 {
		t.Fatal("unterminated Shutdown body in server.go")
	}
	body := text[start : start+len(fn)+end]

	if !strings.Contains(body, "s.mu.Lock()") {
		t.Fatal("Shutdown does not take s.mu at all")
	}
	rest := strings.ReplaceAll(body, "defer s.mu.Unlock()", "")
	if strings.Contains(rest, "s.mu.Unlock()") {
		t.Error("Shutdown releases s.mu before its lifecycle sequence ends — StopGame can interleave between reading shutdownCancel and rounds.Shutdown (audit #149)")
	}
}

// TestServer_ShutdownRacesStopGame: console quit (Shutdown) racing with
// POST /api/v1/stop (StopGame) must never leave the mixed state where the
// event loop is dead while the current shutdown context is still live — the
// same StopGame/Shutdown interleaving this test guards. After both calls complete exactly one of them was
// last: either StopGame restarted the loop (it must then reach the main
// loop), or Shutdown serialized last and cancelled the current shutdown
// context.
func TestServer_ShutdownRacesStopGame(t *testing.T) {
	for i := 0; i < 12; i++ {
		srv := newLifecycleTestServer(t)
		// StartGame refuses an empty roster, so the match being raced has
		// a participant.
		if _, err := srv.engine.Join("P1"); err != nil {
			t.Fatalf("iteration %d: join: %v", i, err)
		}
		srv.StartGame()

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			srv.StopGame()
		}()
		go func() {
			defer wg.Done()
			srv.Shutdown()
		}()
		wg.Wait()

		srv.mu.Lock()
		ctxCancelled := srv.shutdownCtx.Err() != nil
		srv.mu.Unlock()
		if ctxCancelled {
			// Shutdown was the last lifecycle entry — the loop being down
			// is correct, the process is on its way out.
			continue
		}

		// StopGame was last: the restarted loop must come up. StartGame
		// itself waits for Ready (bounded), so a dead loop shows up as
		// ready staying open afterwards. StopGame also cleared the roster,
		// so the start gets a participant of its own.
		if _, err := srv.engine.Join("P1"); err != nil {
			t.Fatalf("iteration %d: join after the race: %v", i, err)
		}
		if started, err := srv.StartGame(); !started || err != nil {
			t.Fatalf("iteration %d: StartGame after the race: started=%v err=%v", i, started, err)
		}
		select {
		case <-srv.rounds.Ready():
		default:
			t.Fatalf("iteration %d: event loop is dead while the shutdown context is live — Shutdown was not serialized with StopGame (audit #149)", i)
		}
	}
}

// TestShutdownDuringRegistrationClosesWSConnections: run()
// exiting on ctx.Done() inside the registration window returned without
// cleanupAll, and Server.Shutdown does not call it either — a console quit
// before the match started left the WS writer/reader goroutines alive until
// the pong deadline (120 s), kept open only by the os.Exit in the console.
// Every run() exit must close the outbound queues so the writer goroutines
// drain, send the close frame and release the sockets.
func TestShutdownDuringRegistrationClosesWSConnections(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2, MaxTurns: 10, TurnDelay: 50 * time.Millisecond, Width: 10, Height: 10,
	})
	srv := New(engine)
	srv.rounds.SetResultsDir(t.TempDir())
	ts := httptest.NewServer(testMux(srv))
	defer ts.Close()

	_, token := joinPlayer(t, ts, "Idle")
	conn, err := dialWSRaw(ts, token)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	srv.Shutdown()

	// The RoundManager must drop the client (cleanupAll wipes the map).
	deadline := time.Now().Add(2 * time.Second)
	for {
		srv.rounds.mu.Lock()
		n := len(srv.rounds.clients)
		srv.rounds.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d WS clients still registered 2 s after Shutdown — the registration-window ctx exit skipped cleanupAll (audit #152)", n)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// And the client socket must actually be released: the writer goroutine
	// sends the close frame once its queue is closed. A read that only ends
	// on the deadline means the connection was never closed.
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatal("connection still open 3 s after Shutdown — outbound queue was not closed (audit #152)")
		}
	}
}

// TestStartGame_BotsRegisteredBeforeReady: StartGame used to
// close gameStarted first and only then register the built-in bots. The
// round loop wakes on that channel, signals ready and arms the first turn,
// so the operator could see "Game started." while most participants had not
// joined yet — measured 2..11 of 21 registered at ready time — and turn 0
// could resolve without them. Ready must imply the full roster.
func TestStartGame_BotsRegisteredBeforeReady(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 21,
		MaxTurns:   50,
		TurnDelay:  30 * time.Second,
		Width:      40,
		Height:     40,
	})
	cfg := &GameConfig{MaxPlayers: 21, MaxTurns: 50, TurnDelay: "30s", Width: 40, Height: 40,
		BotsEnabled: true, ResultsDir: t.TempDir()}
	srv := NewWithConfig(engine, cfg)
	t.Cleanup(srv.Shutdown)

	registered := make(chan int, 1)
	go func() {
		<-srv.rounds.Ready()
		registered <- len(engine.Leaderboard())
	}()

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}

	select {
	case n := <-registered:
		if n != cfg.MaxPlayers {
			t.Fatalf("ready was signalled with %d registered participants, want %d", n, cfg.MaxPlayers)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("round manager never became ready")
	}
}

// TestStartGameReadyWaitsUseStoppableTimers: the Ready() waits
// in StartGame used time.After(5s) — on the success path the unused timer
// stays in the runtime timer heap until it fires (the same rule the turn
// timer follows via armTurnTimer/stopTurnTimer). The waste is
// invisible at runtime, so the rule is pinned at the source level: StartGame
// must arm time.NewTimer and Stop it on return.
//
// Since the wait is shared by the with-config and no-config paths
// (bots are registered before gameStarted is closed), so one arm is the
// expected count — the point of the pin is "stoppable timer, stopped on
// return", not the number of branches.
func TestStartGameReadyWaitsUseStoppableTimers(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatalf("reading server.go: %v", err)
	}
	text := string(src)
	const fn = "func (s *Server) StartGame()"
	start := strings.Index(text, fn)
	if start < 0 {
		t.Fatal("StartGame not found in server.go")
	}
	end := strings.Index(text[start+len(fn):], "\nfunc ")
	if end < 0 {
		t.Fatal("unterminated StartGame body in server.go")
	}
	body := text[start : start+len(fn)+end]

	if strings.Contains(body, "time.After(") {
		t.Error("StartGame uses time.After — an unused wait timer stays in the runtime timer heap until it fires (audit #153)")
	}
	if n := strings.Count(body, "time.NewTimer(5 * time.Second)"); n != 1 {
		t.Errorf("StartGame must arm one stoppable 5 s Ready() timer, found %d (audit #153)", n)
	}
	if n := strings.Count(body, "defer readyTimer.Stop()"); n != 1 {
		t.Errorf("the Ready() wait timer must be stopped on return, found %d defer Stop() calls (audit #153)", n)
	}
}
