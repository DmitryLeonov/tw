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
	// json.Marshal escapes <, > and & so a player name cannot break out of
	// the script element; the explicit "</" split below additionally keeps
	// a "</script>" sequence inside a string from closing the block early.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, fmt.Errorf("encode snapshot state: %w", err)
	}
	data := bytes.ReplaceAll(bytes.TrimRight(buf.Bytes(), "\n"), []byte("</"), []byte("<\\/"))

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
func snapshotStateAndHistory(engine *game.Engine, bots botBookkeeping) (map[string]interface{}, []BotLogEntry) {
	var botIDs map[string]bool
	var entries []BotLogEntry
	if bots != nil {
		botIDs = bots.BotIDs()
		entries = bots.LogEntries()
	}
	return buildViewerState(engine, botIDs, entries), entries
}

// uniqueResultsPath picks results.<stamp>.<ext>; if that name is already
// taken (two matches saved in the same second), a counter suffix keeps both
// records — the point of the timestamped name is that saves never overwrite
// each other (audit #112).
func uniqueResultsPath(dir, stamp, ext string) string {
	path := filepath.Join(dir, fmt.Sprintf("results.%s.%s", stamp, ext))
	for n := 2; ; n++ {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return path
		}
		path = filepath.Join(dir, fmt.Sprintf("results.%s-%d.%s", stamp, n, ext))
	}
}

// resultsTimestamp is the shared timestamp for one save: the text table and
// the HTML snapshot must be recognisable as the same match record.
func resultsTimestamp() string {
	return time.Now().Local().Format("060102.150405")
}
