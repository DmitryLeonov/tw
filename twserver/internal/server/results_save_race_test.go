package server

import (
	"os"
	"path/filepath"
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
