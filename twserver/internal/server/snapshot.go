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

// uniqueResultsPair claims results.<stamp>.txt and results.<stamp>.html for
// writing and returns both open files. The record is a pair (AGENTS §15.8),
// so the counter suffix that resolves a collision (two matches saved in the
// same second) moves BOTH extensions together: claiming each extension with
// its own counter let the pairs cross between two server processes sharing a
// results directory — one match got the base txt with the "-2" html, the
// other the "-2" txt with the base html. Files are created with O_EXCL: a
// name is claimed at the moment it is chosen, so stat-then-truncate cannot
// let two processes clobber the same name. If the text name is free but the
// html name is taken, the just-created text file is removed and the next
// suffix is tried — O_EXCL guarantees this call is the file's only creator,
// so the removal cannot destroy another save's record.
func uniqueResultsPair(dir, stamp string) (textFile, htmlFile *os.File, err error) {
	for n := 1; ; n++ {
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("-%d", n)
		}
		textPath := filepath.Join(dir, fmt.Sprintf("results.%s%s.txt", stamp, suffix))
		htmlPath := filepath.Join(dir, fmt.Sprintf("results.%s%s.html", stamp, suffix))

		textFile, err = os.OpenFile(textPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err != nil {
			if os.IsExist(err) {
				continue
			}
			return nil, nil, err
		}
		htmlFile, err = os.OpenFile(htmlPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
		if err == nil {
			return textFile, htmlFile, nil
		}
		_ = textFile.Close()
		if rmErr := os.Remove(textPath); rmErr != nil {
			return nil, nil, fmt.Errorf("roll back %s: %w", textPath, rmErr)
		}
		if !os.IsExist(err) {
			return nil, nil, err
		}
	}
}

// resultsTimestamp is the shared timestamp for one save: the text table and
// the HTML snapshot must be recognisable as the same match record.
func resultsTimestamp() string {
	return time.Now().Local().Format("060102.150405")
}
