package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"twserver/internal/game"
)

// TestPrintResults_RollsBackPairOnTextWriteFailure: when the claimed text
// file cannot be written, both claimed names must disappear — the rollback
// uniqueResultsPair documents (twserver/AGENTS §15.8). A zero-byte txt left
// behind would sit next to the retried -2 pair as an empty fake record of
// the same second.
func TestPrintResults_RollsBackPairOnTextWriteFailure(t *testing.T) {
	engine := game.NewEngine(game.Config{
		MaxPlayers: 2,
		MaxTurns:   10,
		TurnDelay:  time.Second,
		Width:      10,
		Height:     10,
	})
	rm := NewRoundManager(engine, make(chan struct{}))
	defer rm.Stop()
	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}
	dir := t.TempDir()
	rm.SetResultsDir(dir)
	// Force the failure after the pair is claimed: closing the file makes
	// the write fail with "file already closed".
	rm.faultBeforeTextWrite = func(f *os.File) { _ = f.Close() }
	if err := rm.PrintResults(); err == nil {
		t.Fatal("expected the injected post-claim write failure")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read results dir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("claimed pair not rolled back, leftovers: %v", names)
	}
}

// resultsStem is the pair identity: the text table and the HTML snapshot of
// one match must share everything but the extension (AGENTS §15.8).
func resultsStem(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// The results record is named by the second it was written in, and two saves
// claiming the same name must both survive. uniqueResultsPair used to be
// probed with os.Stat and the caller then truncated the name it picked, so
// two server processes sharing a results directory — or two saves racing
// inside the same second — could pick the same path and overwrite each
// other. The helper now creates each file itself with O_EXCL, so a name is
// claimed at the moment it is chosen.
func TestUniqueResultsPair_ClaimsNamesWithOExcl(t *testing.T) {
	dir := t.TempDir()
	stamp := "20261213-120000"

	firstTxt, firstHtml, err := uniqueResultsPair(dir, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := firstTxt.WriteString("first match"); err != nil {
		t.Fatal(err)
	}
	if _, err := firstHtml.WriteString("<html>first</html>"); err != nil {
		t.Fatal(err)
	}
	_ = firstTxt.Close()
	_ = firstHtml.Close()

	secondTxt, secondHtml, err := uniqueResultsPair(dir, stamp)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secondTxt.WriteString("second match"); err != nil {
		t.Fatal(err)
	}
	if _, err := secondHtml.WriteString("<html>second</html>"); err != nil {
		t.Fatal(err)
	}
	_ = secondTxt.Close()
	_ = secondHtml.Close()

	// Every name is claimed once — no two files of the two records collide.
	names := []string{firstTxt.Name(), firstHtml.Name(), secondTxt.Name(), secondHtml.Name()}
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] {
			t.Fatalf("two saves claimed %s", name)
		}
		seen[name] = true
	}
	// Within each record the txt and html carry the same counter suffix.
	if resultsStem(firstTxt.Name()) != resultsStem(firstHtml.Name()) {
		t.Errorf("first record split across %s and %s", firstTxt.Name(), firstHtml.Name())
	}
	if resultsStem(secondTxt.Name()) != resultsStem(secondHtml.Name()) {
		t.Errorf("second record split across %s and %s", secondTxt.Name(), secondHtml.Name())
	}
	if resultsStem(firstTxt.Name()) == resultsStem(secondTxt.Name()) {
		t.Fatalf("both records claimed stem %s", resultsStem(firstTxt.Name()))
	}

	for _, tc := range []struct{ path, want string }{
		{firstTxt.Name(), "first match"},
		{firstHtml.Name(), "<html>first</html>"},
		{secondTxt.Name(), "second match"},
		{secondHtml.Name(), "<html>second</html>"},
	} {
		data, err := os.ReadFile(tc.path)
		if err != nil {
			t.Errorf("read %s: %v", tc.path, err)
			continue
		}
		if string(data) != tc.want {
			t.Errorf("%s holds %q, want %q", tc.path, data, tc.want)
		}
	}
}

// A file that already carries the exact timestamped name must never be
// truncated — that is the whole difference from stat-then-write.
func TestUniqueResultsPair_NeverTruncatesExisting(t *testing.T) {
	dir := t.TempDir()
	stamp := "20261213-120001"
	taken := filepath.Join(dir, "results."+stamp+".txt")
	if err := os.WriteFile(taken, []byte("already recorded"), 0644); err != nil {
		t.Fatal(err)
	}

	textFile, htmlFile, err := uniqueResultsPair(dir, stamp)
	if err != nil {
		t.Fatal(err)
	}
	defer textFile.Close()
	defer htmlFile.Close()

	if textFile.Name() == taken {
		t.Fatalf("the helper claimed the existing %s instead of a free name", taken)
	}
	data, err := os.ReadFile(taken)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "already recorded" {
		t.Errorf("%s was modified: %q", taken, data)
	}
}

// The pair must never cross between two processes saving in the same second.
// With per-extension counters this interleaving produced a broken record:
// process A claimed the base txt, process B claimed the base html, and A's
// html claim then landed on "-2" — A's txt and html no longer described the
// same match. So when the html name is taken, the text file this call just
// created must be rolled back and BOTH names move to the next suffix.
func TestUniqueResultsPair_PairsNeverCross(t *testing.T) {
	dir := t.TempDir()
	stamp := "20261213-120002"

	// Another process already holds the base html of this second.
	takenHtml := filepath.Join(dir, "results."+stamp+".html")
	if err := os.WriteFile(takenHtml, []byte("<html>other match</html>"), 0644); err != nil {
		t.Fatal(err)
	}

	textFile, htmlFile, err := uniqueResultsPair(dir, stamp)
	if err != nil {
		t.Fatal(err)
	}
	defer textFile.Close()
	defer htmlFile.Close()

	if resultsStem(textFile.Name()) != resultsStem(htmlFile.Name()) {
		t.Fatalf("record split across %s and %s", textFile.Name(), htmlFile.Name())
	}
	if htmlFile.Name() == takenHtml {
		t.Fatalf("the helper claimed the existing %s", takenHtml)
	}
	data, err := os.ReadFile(takenHtml)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "<html>other match</html>" {
		t.Errorf("%s was modified: %q", takenHtml, data)
	}

	// The rolled-back text file must leave no orphan behind: the directory
	// holds exactly the other match's html and this record's moved pair.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("directory holds %d entries (%v), want 3 — the rolled-back txt left an orphan", len(entries), names)
	}
}
