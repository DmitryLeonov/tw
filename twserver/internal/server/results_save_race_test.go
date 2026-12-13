package server

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestConcurrentStopAndShutdownSaveResultsOnce (audit #111): SaveResultsOnStop
// checked resultsSaved and set it in two separate rm.mu critical sections with
// PrintResults (real file IO) in between, so a POST /api/v1/stop racing with a
// console quit (Server.Shutdown) both saw "not saved yet" and wrote the same
// match twice. The check, the save and the flag must form one critical
// section.
func TestConcurrentStopAndShutdownSaveResultsOnce(t *testing.T) {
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

	counter, restore := captureSaveLog()
	defer restore()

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

	if n := counter.count(); n != 1 {
		t.Errorf("results records written for one stopped match: %d, want 1", n)
	}
	if files := listResultsTexts(t, resultsDir); len(files) != 1 {
		t.Errorf("results files in %s: %v, want exactly one record", resultsDir, files)
	}
}

// TestStopSaveRetriesAfterWriteFailure (audit #111): the "this match is
// already saved" claim is only kept when the record actually reached the
// disk. The old code raised the flag without looking at the result of the
// write, so a failed write dropped the match from results/ permanently.
func TestStopSaveRetriesAfterWriteFailure(t *testing.T) {
	srv, _ := newResultsTestServer(t, 1000)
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

	// A regular file in place of the results directory: MkdirAll fails with
	// ENOTDIR for any user, which does not depend on permission bits (the
	// test suite may run as root).
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, nil, 0644); err != nil {
		t.Fatalf("create blocker: %v", err)
	}
	srv.rounds.SetResultsDir(blocked)
	if srv.rounds.SaveResultsOnStop() {
		t.Error("SaveResultsOnStop reported success although the results dir cannot be created")
	}

	writable := t.TempDir()
	srv.rounds.SetResultsDir(writable)
	if !srv.rounds.SaveResultsOnStop() {
		t.Fatal("the match was not recorded after the results dir was fixed — the failed write left a stale claim")
	}
	if files := listResultsTexts(t, writable); len(files) != 1 {
		t.Errorf("results files: %v, want exactly one record", files)
	}
}

// TestResultsCommandMidMatchLeavesRecordToEnd (audit #181): the console
// "results" command shares the save path with the game over/stop saves, and
// the "this match is already recorded" flag is match-scoped. Pressing
// "results" while the match was still running wrote a partial table and
// claimed the flag, so the end-of-match save was skipped: the results
// directory kept one record of a match that never finished ("Game over: no")
// and the actual result was lost. The table must stay printable at any time;
// the file must come from the finished match.
func TestResultsCommandMidMatchLeavesRecordToEnd(t *testing.T) {
	srv, resultsDir := newResultsTestServer(t, 4) // max_turns=4, turn_delay=50ms
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	// The results table is printed with fmt to os.Stdout by both the command
	// and the game-over save. Swap the stream before the match starts and
	// restore it after the match ends so no server goroutine reads the global
	// while it is being replaced.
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

	if started, err := srv.StartGame(); !started || err != nil {
		t.Fatalf("start: started=%v err=%v", started, err)
	}
	if !waitEngineState(engine, func() bool { return engine.Turn() >= 1 }, 5*time.Second) {
		t.Fatal("turns did not advance")
	}

	srv.rounds.ShowResults()
	if files := listResultsTexts(t, resultsDir); len(files) != 0 {
		t.Errorf("results pressed mid-match wrote %d record files, want 0: %v", len(files), files)
	}

	// The match finishes on its own; its save must be the record.
	if !waitEngineState(engine, engine.IsGameOver, 5*time.Second) {
		t.Fatal("match never ended")
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(listResultsTexts(t, resultsDir)) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	files := listResultsTexts(t, resultsDir)
	if len(files) != 1 {
		t.Fatalf("results files after the match ended: %v, want exactly one record", files)
	}
	content, err := os.ReadFile(filepath.Join(resultsDir, files[0]))
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	if !strings.Contains(string(content), "Game over: yes") {
		t.Errorf("the single record is not the end-of-match one:\n%s", content)
	}

	// The operator still saw the current standings on the mid-match press.
	if !strings.Contains(out.String(), "Game over: no") {
		t.Error("the mid-match results press printed nothing — the table must stay available while the match runs")
	}
	if !waitForLog(out, "Game over: yes", 2*time.Second) {
		t.Error("the finished match did not print its results table")
	}
}
