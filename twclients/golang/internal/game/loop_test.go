package game

import "testing"

// TestIsFatalJoinError: AGENTS §13.2 lists the server's join rejection
// strings; a match must stop the client gracefully, transient errors may
// be retried. "already registered" was missing from the Go client (audit
// #49) — the client kept retrying until max_reconnects and exited with
// code 1 instead of exiting gracefully.
func TestIsFatalJoinError(t *testing.T) {
	fatal := []string{
		`join failed with status 409: {"error":"game stopped — restart to play again"}`,
		`join failed with status 409: {"error":"match is full"}`,
		`join failed with status 409: {"error":"player name \"Alice\" already registered as p01"}`,
		// Legacy string kept for older servers.
		`join failed with status 409: {"error":"registration is closed"}`,
	}
	for _, msg := range fatal {
		if !isFatalJoinError(msg) {
			t.Errorf("expected fatal classification for: %s", msg)
		}
	}

	notFatal := []string{
		"join failed with status 500: internal error",
		"dial tcp 127.0.0.1:8080: connect: connection refused",
		"join failed with status 409: {\"error\":\"some future rejection\"}",
	}
	for _, msg := range notFatal {
		if isFatalJoinError(msg) {
			t.Errorf("expected non-fatal classification for: %s", msg)
		}
	}
}
