package server

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"twserver/internal/game"
)

// TestSaveResultsWritesTextAndSnapshot: every match save leaves a text table
// and an HTML snapshot of the viewer page under the same basename. File names
// carry seconds — minute granularity let two matches ending in the same
// minute overwrite each other's record.
func TestSaveResultsWritesTextAndSnapshot(t *testing.T) {
	e := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 1000, TurnDelay: 20 * time.Millisecond, Width: 10, Height: 10})
	s := New(e)
	dir := t.TempDir()
	s.rounds.SetResultsDir(dir)
	t.Cleanup(s.Shutdown)

	if _, err := e.Join("Alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := s.StartGame(); !started || err != nil {
		t.Fatalf("start: %v", err)
	}
	for e.Turn() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	s.StopGame()

	texts, _ := filepath.Glob(filepath.Join(dir, "results.*.txt"))
	htmls, _ := filepath.Glob(filepath.Join(dir, "results.*.html"))
	if len(texts) != 1 || len(htmls) != 1 {
		t.Fatalf("expected one .txt and one .html results file, got %v / %v", texts, htmls)
	}
	name := filepath.Base(texts[0])
	if !regexp.MustCompile(`^results\.\d{6}\.\d{6}\.txt$`).MatchString(name) {
		t.Errorf("results file name %q is not YYMMDD.HHMMSS", name)
	}
	if base := strings.TrimSuffix(filepath.Base(htmls[0]), ".html"); base != strings.TrimSuffix(name, ".txt") {
		t.Errorf("snapshot %q does not share the basename of %q", htmls[0], name)
	}

	// Two matches started back to back must not overwrite each other: with
	// the old minute-granularity name both landed in one file.
	if _, err := e.Join("Bob"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := s.StartGame(); !started || err != nil {
		t.Fatalf("start: %v", err)
	}
	for e.Turn() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	s.StopGame()
	texts, _ = filepath.Glob(filepath.Join(dir, "results.*.txt"))
	if len(texts) < 2 {
		t.Errorf("two matches left %d results files, want 2 (name collision)", len(texts))
	}
}

// TestRenderSnapshotHTML: the snapshot is the viewer page with the frozen
// state embedded — opening it must not need a server.
func TestRenderSnapshotHTML(t *testing.T) {
	state := map[string]interface{}{
		"match_id": "abc",
		"turn":     7,
		"players":  []map[string]interface{}{{"id": "p01", "name": "Alice"}},
		"cells":    []map[string]interface{}{},
	}
	history := []map[string]interface{}{{"turn": 1, "player_name": "Alice", "accepted": true}}

	out, err := renderSnapshotHTML(state, history)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !bytes.Contains(out, []byte("window.SNAPSHOT")) {
		t.Error("snapshot data is not embedded in the page")
	}
	if !bytes.Contains(out, []byte("Alice")) {
		t.Error("frozen state content is missing")
	}
	if bytes.Count(out, []byte("<script")) != bytes.Count(out, []byte("</script>")) {
		t.Error("unbalanced script tags in the snapshot")
	}
	// The payload script must run before the page's own IIFE: the page is
	// one immediately-invoked function whose init checks window.SNAPSHOT.
	if bytes.Index(out, []byte("window.SNAPSHOT = ")) > bytes.Index(out, []byte("(function()")) {
		t.Error("snapshot data is embedded after the page script starts")
	}

	// A player name carrying markup must not close the embedded script tag.
	// Inside a script element only the raw sequence "</script" is dangerous;
	// the renderer escapes every "</", so the output must contain no more
	// closing tags than the original page plus the injected data block.
	evil := map[string]interface{}{
		"players": []map[string]interface{}{{"id": "p01", "name": "x</script><script>alert(1)</script>"}},
	}
	out, err = renderSnapshotHTML(evil, nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	page, err := viewerFS.ReadFile("viewer.html")
	if err != nil {
		t.Fatalf("read embedded page: %v", err)
	}
	if want, n := bytes.Count(page, []byte("</script"))+1, bytes.Count(out, []byte("</script")); n != want {
		t.Errorf("player name broke out of the embedded script block: %d closing script tags, want %d", n, want)
	}
	// The embedded payload must still be valid JSON.
	start := bytes.Index(out, []byte("window.SNAPSHOT = "))
	if start < 0 {
		t.Fatal("snapshot payload not found")
	}
	end := bytes.Index(out[start:], []byte(";\n"))
	if end < 0 {
		t.Fatal("snapshot payload is unterminated")
	}
	var decoded map[string]interface{}
	if err := json.Unmarshal(out[start+len("window.SNAPSHOT = "):start+end], &decoded); err != nil {
		t.Errorf("embedded snapshot payload is not valid JSON: %v", err)
	}
}

// TestRenderSnapshotHTML_ScriptTokensCannotComeFromData: the
// "</" → "<\/" replacement covered the closing tag only. Inside a <script>
// element the HTML tokenizer first walks the "script data escaped" states:
// a "<!--" followed by "<script" switches it to the double-escaped state,
// where "</script>" is data rather than the end of the element. The page's
// own script block was then swallowed into the snapshot data block and the
// saved match opened as a blank field — the operator lost the visual record
// of the match. Encoder-side HTML escaping (\u003c) removes every raw "<"
// from the payload, so neither form can appear.
func TestRenderSnapshotHTML_ScriptTokensCannotComeFromData(t *testing.T) {
	page, err := viewerFS.ReadFile("viewer.html")
	if err != nil {
		t.Fatalf("read embedded page: %v", err)
	}
	const hostile = `a<!--b<script>alert(1)</script>c`
	state := map[string]interface{}{
		"players": []map[string]interface{}{{"id": "p01", "name": hostile}},
	}

	out, err := renderSnapshotHTML(state, nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if want, n := bytes.Count(page, []byte("<script"))+1, bytes.Count(out, []byte("<script")); n != want {
		t.Errorf("player name contributed script tokens: %d opening script tags, want %d", n, want)
	}
	if want, n := bytes.Count(page, []byte("</script"))+1, bytes.Count(out, []byte("</script")); n != want {
		t.Errorf("player name contributed closing script tags: %d, want %d", n, want)
	}

	// Escaping must be lossless: the payload still decodes to the name.
	start := bytes.Index(out, []byte("window.SNAPSHOT = "))
	if start < 0 {
		t.Fatal("snapshot payload not found")
	}
	end := bytes.Index(out[start:], []byte(";\n"))
	if end < 0 {
		t.Fatal("snapshot payload is unterminated")
	}
	var decoded struct {
		State struct {
			Players []struct {
				Name string `json:"name"`
			} `json:"players"`
		} `json:"state"`
	}
	if err := json.Unmarshal(out[start+len("window.SNAPSHOT = "):start+end], &decoded); err != nil {
		t.Fatalf("embedded snapshot payload is not valid JSON: %v", err)
	}
	if len(decoded.State.Players) != 1 || decoded.State.Players[0].Name != hostile {
		t.Errorf("hostile name did not survive the escaping round trip: %+v", decoded.State.Players)
	}
}

// TestSnapshotRecordShowsStoppedPhase: the HTML record always describes a
// match that has ended, so the frozen page must open in the "Stopped" status
// — deriving the phase from the live coordinator instead would show whatever
// the server happened to be doing when the file was written.
func TestSnapshotRecordShowsStoppedPhase(t *testing.T) {
	e := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 1000, TurnDelay: 20 * time.Millisecond, Width: 8, Height: 8})
	s := New(e)
	dir := t.TempDir()
	s.rounds.SetResultsDir(dir)
	t.Cleanup(s.Shutdown)

	if _, err := e.Join("Alice"); err != nil {
		t.Fatalf("join: %v", err)
	}
	if started, err := s.StartGame(); !started || err != nil {
		t.Fatalf("start: %v", err)
	}
	for e.Turn() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	s.StopGame()

	htmls, _ := filepath.Glob(filepath.Join(dir, "results.*.html"))
	if len(htmls) != 1 {
		t.Fatalf("expected one HTML snapshot, got %v", htmls)
	}
	data, err := os.ReadFile(htmls[0])
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if !bytes.Contains(data, []byte(`"phase":"stopped"`)) {
		t.Error("snapshot payload does not carry the stopped phase")
	}
}

// TestSnapshotRecordStatusIsAliveNotConnection pins the status column of the
// HTML match record (user request 14.12.2026). At save time the server has
// already closed the outbound queues after game over, so the connected flags
// race the socket teardown — clients that unwind faster show 🔴 while slower
// ones still show 🟢, and the frozen picture describes teardown order, not
// the match. The record must therefore show the same fact as the Alive
// column of the text record: 🟢 alive / ❌ eliminated. The live page keeps
// the three-state glyph (🟢/🔴/❌) — connection state is meaningful there.
func TestSnapshotRecordStatusIsAliveNotConnection(t *testing.T) {
	page := viewerPage(t)

	for _, want := range []string{
		"const isSnapshot = !!window.SNAPSHOT;",
		"p.eliminated ? '❌' : (isSnapshot || p.connected ? '🟢' : '🔴')",
		`<th id="status-head" title="Status"></th>`,
		"statusHeadEl.title = 'Alive';",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("viewer.html is missing the snapshot status rule %q", want)
		}
	}

	// The ungated cell would read the live connection flag in the record.
	if strings.Contains(page, "p.eliminated ? '❌' : (p.connected ? '🟢' : '🔴')") {
		t.Error("viewer.html renders the status cell from the connection flag without the snapshot gate")
	}
}
