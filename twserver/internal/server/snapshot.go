package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"twserver/internal/game"
)

// botBookkeeping is the narrow view of the BotManager the results snapshot
// needs: which registered players were built-in bots, and the per-action
// history the viewer sidebar shows. Declared here so the results writer does
// not depend on the whole BotManager surface (and hand-built managers in
// tests can leave it unset).
type botBookkeeping interface {
	BotIDs() map[string]bool
	LogEntries() []BotLogEntry
}

// renderSnapshotHTML turns the viewer page into a standalone snapshot: the
// live page is a shell that pulls state over SSE, so the snapshot embeds the
// frozen state and history as window.SNAPSHOT and viewer.html renders that
// instead of connecting (see the init block in viewer.html). The file opens
// from disk without a server.
func renderSnapshotHTML(state map[string]interface{}, history interface{}) ([]byte, error) {
	page, err := viewerFS.ReadFile("viewer.html")
	if err != nil {
		return nil, fmt.Errorf("read embedded viewer page: %w", err)
	}

	payload := map[string]interface{}{
		"state":   state,
		"history": history,
	}
	// The payload is embedded in a <script> element, so the HTML tokenizer
	// decides where the element ends — and it does that before the JS
	// parser ever sees the string literal. json.Marshal's default HTML
	// escaping (\u003c, \u003e, \u0026) is what keeps a player name from
	// contributing script tokens: without it a name carrying "</script"
	// closes the block early, and a name carrying "<!--" plus "<script"
	// puts the tokenizer into the double-escaped state where the real
	// "</script>" is no longer a terminator — the rest of the page is
	// swallowed into the data block and the snapshot stops rendering
	// Escaping is done by the encoder, not by a post-pass
	// over the bytes: a "</"-only replacement misses the comment form.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	if err := enc.Encode(payload); err != nil {
		return nil, fmt.Errorf("encode snapshot state: %w", err)
	}
	data := bytes.TrimRight(buf.Bytes(), "\n")

	block := "<script>\n" +
		"  // --- Match snapshot (written by the server when the match ended;\n" +
		"  // --- the page renders this frozen state instead of following the live SSE).\n" +
		"  window.SNAPSHOT = " + string(data) + ";\n" +
		"</script>\n"

	// Inject as a separate script element BEFORE the page's own script
	// block: the page is one IIFE whose init runs immediately, so data
	// appended inside that block would be set only after the init checked
	// window.SNAPSHOT.
	idx := bytes.LastIndex(page, []byte("<script"))
	if idx < 0 {
		return nil, fmt.Errorf("embedded viewer page has no script block")
	}
	out := append([]byte{}, page[:idx]...)
	out = append(out, []byte(block)...)
	out = append(out, page[idx:]...)
	out = bytes.Replace(out, []byte("<title>Territory Wars — Viewer</title>"),
		[]byte("<title>Territory Wars — Match Snapshot</title>"), 1)
	return out, nil
}

// snapshotStateAndHistory builds the viewer snapshot payload from the live
// components. Like every other viewer read it only consumes Engine/BotManager
// state (twserver/AGENTS §9: the visualization never computes game results).
// The phase is supplied by the caller because the snapshot describes a match
// that has already ended, not the phase the server happens to be in.
func snapshotStateAndHistory(engine *game.Engine, bots botBookkeeping, phase MatchPhase) (map[string]interface{}, []BotLogEntry) {
	var botIDs map[string]bool
	var entries []BotLogEntry
	if bots != nil {
		botIDs = bots.BotIDs()
		entries = bots.LogEntries()
	}
	return buildViewerState(engine, botIDs, entries, phase), entries
}

// uniqueResultsFile opens results.<stamp>.<ext> for writing; if that name is
// already taken (two matches saved in the same second), a counter suffix
// keeps both records — the point of the timestamped name is that saves never
// overwrite each other. The file is created with O_EXCL: stat-then-truncate
// let two server processes sharing a results directory clobber the same
// name inside that window.
func uniqueResultsFile(dir, stamp, ext string) (*os.File, error) {
	path := filepath.Join(dir, fmt.Sprintf("results.%s.%s", stamp, ext))
	for n := 2; ; n++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err == nil {
			return f, nil
		}
		if !os.IsExist(err) {
			return nil, err
		}
		path = filepath.Join(dir, fmt.Sprintf("results.%s-%d.%s", stamp, n, ext))
	}
}

// resultsTimestamp is the shared timestamp for one save: the text table and
// the HTML snapshot must be recognisable as the same match record.
func resultsTimestamp() string {
	return time.Now().Local().Format("060102.150405")
}
