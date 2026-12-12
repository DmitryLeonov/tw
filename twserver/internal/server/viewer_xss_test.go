package server

import (
	"strings"
	"testing"
)

// TestViewerHTML_EscapesPlayerNames: the viewer page interpolates
// player-controlled strings (names, rejection reasons) into innerHTML
// templates. Unescaped, a name like <img src=x onerror=...> executes in the
// operator's browser — and the results snapshot written after the match
// carries the same payload into a saved file (audit #114). The page must
// define escapeHtml and route every such interpolation through it.
func TestViewerHTML_EscapesPlayerNames(t *testing.T) {
	page, err := viewerFS.ReadFile("viewer.html")
	if err != nil {
		t.Fatalf("read embedded page: %v", err)
	}
	s := string(page)

	if !strings.Contains(s, "function escapeHtml(") {
		t.Fatal("viewer.html has no escapeHtml helper")
	}

	// Every interpolation of a player-controlled value into an innerHTML
	// template must be wrapped: ${escapeHtml(<expr>)}. A raw ${<expr>} is
	// acceptable only on lines assigning textContent — the DOM API does not
	// parse markup there, so those sites are safe by construction.
	for _, raw := range []string{
		"${p.name || p.id}",                       // players table (two rebuild sites)
		"${p.name || id}",                         // sidebar legend
		"${entry.player_name || entry.player_id}", // history detail panel
		"${entry.action_type}",
		"${entry.reason}",
	} {
		for _, line := range strings.Split(s, "\n") {
			if !strings.Contains(line, raw) {
				continue
			}
			if strings.Contains(line, "textContent") {
				continue
			}
			t.Errorf("viewer.html interpolates %s without escapeHtml: %s", raw, strings.TrimSpace(line))
		}
	}

	// Positive side: the wrapped forms are actually present — a test above
	// could otherwise pass by deleting the feature.
	for _, wrapped := range []string{
		"${escapeHtml(p.name || p.id)}",
		"${escapeHtml(p.name || id)}",
		"${escapeHtml(entry.player_name || entry.player_id)}",
		"${escapeHtml(entry.action_type)}",
		"${escapeHtml(entry.reason)}",
	} {
		if !strings.Contains(s, wrapped) {
			t.Errorf("viewer.html is missing the escaped form %s", wrapped)
		}
	}
}
