package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The viewer page offers an action button (start / pause / resume depending
// on the phase, audit #233 and #235) and a stop button. They call the console
// endpoints, which are localhost-only: the page hides the buttons on a
// non-loopback host, but the server-side check is the only real restriction,
// so these tests pin that check down for every command the page can send.

// viewerPage returns the embedded viewer page as text.
func viewerPage(t *testing.T) string {
	t.Helper()
	page, err := viewerFS.ReadFile("viewer.html")
	if err != nil {
		t.Fatalf("read embedded page: %v", err)
	}
	return string(page)
}

// postConsole calls a console endpoint as the given remote address and
// returns the recorded response.
func postConsole(t *testing.T, srv *Server, path, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	switch path {
	case "/api/v1/start":
		srv.Start(rec, req)
	case "/api/v1/pause":
		srv.PauseHTTP(rec, req)
	case "/api/v1/resume":
		srv.ResumeHTTP(rec, req)
	case "/api/v1/stop":
		srv.Stop(rec, req)
	default:
		t.Fatalf("unknown console path %s", path)
	}
	return rec
}

// TestConsoleEndpoints_RejectNonLocalhost: start, pause, resume and stop must
// answer 403 to a remote caller and must not touch the match.
func TestConsoleEndpoints_RejectNonLocalhost(t *testing.T) {
	srv := newLifecycleTestServer(t)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	for _, path := range []string{"/api/v1/start", "/api/v1/pause", "/api/v1/resume", "/api/v1/stop"} {
		rec := postConsole(t, srv, path, "203.0.113.7:52000")
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s from a remote address: expected 403, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}

	// Nothing above may have started, paused or stopped the match.
	if srv.gameHasStarted() {
		t.Error("/api/v1/start from a remote address must not start the match")
	}
	if srv.rounds.MatchStarted() {
		t.Error("match must not have entered the game loop")
	}
	if srv.rounds.MatchPaused() {
		t.Error("/api/v1/pause from a remote address must not pause anything")
	}
}

// TestConsoleEndpoints_AcceptLocalhost: the same commands are served to a
// loopback caller — the page's buttons would be useless otherwise.
func TestConsoleEndpoints_AcceptLocalhost(t *testing.T) {
	srv := newLifecycleTestServer(t)
	engine := srv.engine

	if _, err := engine.Join("P1"); err != nil {
		t.Fatalf("join: %v", err)
	}

	// Both loopback spellings the page can be loaded with.
	for _, addr := range []string{"127.0.0.1:52000", "[::1]:52000"} {
		rec := postConsole(t, srv, "/api/v1/start", addr)
		if rec.Code != http.StatusOK {
			t.Fatalf("start from %s: expected 200, got %d: %s", addr, rec.Code, rec.Body.String())
		}
	}
	// StartGame waits for the round loop to report ready, so the match is in
	// the game loop as soon as the endpoint answers 200.
	if !srv.rounds.MatchStarted() {
		t.Fatal("match did not enter the game loop after /api/v1/start")
	}

	rec := postConsole(t, srv, "/api/v1/pause", "127.0.0.1:52000")
	if rec.Code != http.StatusOK {
		t.Fatalf("pause: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !srv.rounds.MatchPaused() {
		t.Error("/api/v1/pause from localhost must pause the match")
	}

	rec = postConsole(t, srv, "/api/v1/resume", "127.0.0.1:52000")
	if rec.Code != http.StatusOK {
		t.Fatalf("resume: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if srv.rounds.MatchPaused() {
		t.Error("/api/v1/resume from localhost must clear the pause")
	}

	rec = postConsole(t, srv, "/api/v1/stop", "127.0.0.1:52000")
	if rec.Code != http.StatusOK {
		t.Fatalf("stop: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if srv.rounds.MatchStarted() {
		t.Error("/api/v1/stop from localhost must end the match")
	}
}

// TestViewerHTML_MatchControlsMarkup: the buttons live between the Status
// field and the connection indicator, carry player-style glyphs instead of
// text, and are hidden by CSS until the page decides they are usable.
func TestViewerHTML_MatchControlsMarkup(t *testing.T) {
	s := viewerPage(t)

	statusIdx := strings.Index(s, `id="game-status"`)
	controlsIdx := strings.Index(s, `id="match-controls"`)
	indicatorIdx := strings.Index(s, `id="status-indicator"`)
	if statusIdx < 0 || controlsIdx < 0 || indicatorIdx < 0 {
		t.Fatal("viewer.html is missing the Status field, the match controls or the connection indicator")
	}
	if !(statusIdx < controlsIdx && controlsIdx < indicatorIdx) {
		t.Error("the match controls must sit between the Status field and the connection indicator")
	}

	// Player-style glyphs instead of text labels; one action button plus stop
	// (audit #235 merged start into it).
	for _, want := range []string{
		`id="mc-action" title="Start match" aria-label="Start match" disabled>▶</button>`,
		`id="mc-stop" title="Stop match" aria-label="Stop match" disabled>⏹</button>`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("viewer.html is missing the control markup %s", want)
		}
	}
	for _, gone := range []string{`id="mc-start"`, `id="mc-toggle"`} {
		if strings.Contains(s, gone) {
			t.Errorf("viewer.html still has the separate control button %s", gone)
		}
	}

	// Hidden by default; only the .visible class shows them, so a page that
	// never runs the gate (a results snapshot) shows no controls.
	if !strings.Contains(s, "#match-controls { display: none") {
		t.Error("the match controls must be hidden by default in CSS")
	}
	if !strings.Contains(s, "#match-controls.visible { display: inline-flex") {
		t.Error("the match controls need a .visible class to be shown")
	}
}

// TestViewerHTML_MatchControlsLoopbackGate: the buttons appear only when the
// page itself was loaded from localhost/127.0.0.1/[::1], and never in the
// snapshot mode.
func TestViewerHTML_MatchControlsLoopbackGate(t *testing.T) {
	s := viewerPage(t)

	for _, want := range []string{
		"const LOOPBACK_HOSTS = ['localhost', '127.0.0.1', '[::1]'];",
		"location.hostname",
		"if (pageIsLoopback()) controlsEl.className = 'visible';",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("viewer.html is missing the loopback gate part %q", want)
		}
	}

	// The gate belongs to the live branch. The snapshot branch must not touch
	// the controls: that file is opened from disk, there is no server to
	// command, and a recorded match must not invite the operator to press
	// buttons that would hit whatever happens to listen on the port.
	start := strings.Index(s, "if (window.SNAPSHOT) {")
	if start < 0 {
		t.Fatal("viewer.html has no snapshot init branch")
	}
	snapshotBranch := s[start:]
	if end := strings.Index(snapshotBranch, "} else {"); end >= 0 {
		snapshotBranch = snapshotBranch[:end]
	}
	if strings.Contains(snapshotBranch, "controlsEl") {
		t.Error("the snapshot branch must not touch the match controls")
	}
}

// TestViewerHTML_MatchControlsFollowServerPhase: availability of every button
// is derived from the phase the server reports, and the combined pause/resume
// button sends the command matching the current phase. The page never decides
// what is legal — it mirrors the server's phase and shows its refusal.
func TestViewerHTML_MatchControlsFollowServerPhase(t *testing.T) {
	s := viewerPage(t)

	for _, want := range []string{
		"if (phase === 'waiting') return { path: '/api/v1/start', glyph: '▶', label: 'Start' };",
		"if (phase === 'playing') return { path: '/api/v1/pause', glyph: '⏸', label: 'Pause' };",
		"if (phase === 'paused') return { path: '/api/v1/resume', glyph: '⏯', label: 'Resume' };",
		"actionBtn.disabled = commandInFlight || !action;",
		"actionBtn.textContent = shownAction.glyph;",
		"const shownAction = action || ACTION_DEFAULT;",
		"stopBtn.disabled = commandInFlight || !stop;",
		"const shownStop = stop || STOP_DEFAULT;",
		"fetch(path, { method: 'POST' })",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("viewer.html is missing the availability rule %q", want)
		}
	}

	// In "stopped" the merged button has no command: the match is over and
	// must be closed, which is what the stop button does.
	start := strings.Index(s, "function phaseAction(phase) {")
	if start < 0 {
		t.Fatal("viewer.html has no phaseAction mapping")
	}
	if !strings.Contains(s[start:start+600], "return null;") {
		t.Error("phaseAction must return no command for the phases the action button cannot handle")
	}

	// The refusal of a rejected command is reported to the operator.
	if !strings.Contains(s, "res.body.error") {
		t.Error("viewer.html must show the server's refusal text next to the buttons")
	}
}

// TestViewerHTML_StopButtonGlyphFollowsPhase (audit #236): while the match is
// running the second button stops it (⏹). After a regular finish the match is
// already over, and pressing the button only closes it and reopens the
// registration window — so in the "stopped" phase the same command is shown as
// a restart (↻). The command itself must not change: it stays POST /api/v1/stop,
// because the server, not the page, owns the lifecycle.
func TestViewerHTML_StopButtonGlyphFollowsPhase(t *testing.T) {
	s := viewerPage(t)

	start := strings.Index(s, "function stopAction(phase) {")
	if start < 0 {
		t.Fatal("viewer.html has no stopAction mapping")
	}
	body := s[start:]
	if end := strings.Index(body, "\n  }"); end >= 0 {
		body = body[:end]
	}

	for _, want := range []string{
		"if (phase === 'playing' || phase === 'paused')",
		"return { glyph: '⏹', title: 'Stop match' };",
		"if (phase === 'stopped')",
		"return { glyph: '↻',",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("stopAction is missing %q", want)
		}
	}
	// Nothing to stop before the match has started.
	if !strings.Contains(body, "return null;") {
		t.Error("stopAction must offer no command outside a started match")
	}

	// The glyph and the description are applied to the button, and the command
	// stays the stop endpoint whatever the glyph says.
	for _, want := range []string{
		"stopBtn.textContent = shownStop.glyph;",
		"stopBtn.title = shownStop.title;",
		`stopBtn.setAttribute('aria-label', shownStop.title);`,
		"const STOP_DEFAULT = { glyph: '⏹', title: 'Stop match' };",
		"const ACTION_DEFAULT = { glyph: '▶', title: 'Start match' };",
		"stopBtn.addEventListener('click', () => sendCommand('/api/v1/stop'));",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("viewer.html is missing the stop button rule %q", want)
		}
	}

	// A button with no command in the current phase falls back to its neutral
	// glyph instead of keeping the previous phase's symbol: a ↻ left sitting in
	// the registration window would advertise a match that is not there.
	update := strings.Index(s, "function updateMatchControls() {")
	if update < 0 {
		t.Fatal("viewer.html has no updateMatchControls")
	}
	body = s[update:]
	if end := strings.Index(body, "\n  }"); end >= 0 {
		body = body[:end]
	}
	for _, want := range []string{
		"const shownAction = action || ACTION_DEFAULT;",
		"const shownStop = stop || STOP_DEFAULT;",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("updateMatchControls is missing the neutral glyph fallback %q", want)
		}
	}
}

// TestSnapshotHTML_MatchControlsStayHidden: the recorded match file carries
// the same page, so it must keep the controls hidden as well.
func TestSnapshotHTML_MatchControlsStayHidden(t *testing.T) {
	out, err := renderSnapshotHTML(map[string]interface{}{
		"turn":      3,
		"phase":     "stopped",
		"game_over": true,
	}, nil)
	if err != nil {
		t.Fatalf("render snapshot: %v", err)
	}
	s := string(out)

	if !strings.Contains(s, "window.SNAPSHOT") {
		t.Fatal("snapshot has no embedded state block")
	}
	if !strings.Contains(s, "#match-controls { display: none") {
		t.Error("the snapshot lost the CSS rule that keeps the controls hidden")
	}
	// The snapshot script block is injected before the page script, so the
	// page takes the snapshot branch and the loopback gate never runs.
	initIdx := strings.Index(s, "if (window.SNAPSHOT) {")
	gateIdx := strings.Index(s, "if (pageIsLoopback()) controlsEl.className = 'visible';")
	if initIdx < 0 || gateIdx < 0 {
		t.Fatal("snapshot lost the viewer init block")
	}
	snapshotBlock := s[:initIdx]
	if !strings.Contains(snapshotBlock, "window.SNAPSHOT =") {
		t.Error("the embedded state block must precede the page script")
	}
}
