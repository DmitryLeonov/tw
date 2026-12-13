package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The viewer page offers an action button (start / pause / resume depending
// on the phase) and a stop button. They call the console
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
	// (merged start into it).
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
		"if (phase === 'waiting') return { path: '/api/v1/start', glyph: '▶', title: 'Start match' };",
		"if (phase === 'playing') return { path: '/api/v1/pause', glyph: '⏸', title: 'Pause match' };",
		"if (phase === 'paused') return { path: '/api/v1/resume', glyph: '⏯', title: 'Resume match' };",
		"actionBtn.disabled = commandInFlight || !action;",
		"actionBtn.textContent = shownAction.glyph;",
		"actionBtn.title = shownAction.title;",
		"const shownAction = action || ACTION_DEFAULT;",
		"stopBtn.disabled = commandInFlight || !stop;",
		"const shownStop = stop || STOP_DEFAULT;",
		"fetch(path, { method: 'POST', signal: ctrl.signal })",
		"const ctrl = new AbortController();",
		"setTimeout(() => ctrl.abort(), commandTimeoutMs)",
		"clearTimeout(timer);",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("viewer.html is missing the availability rule %q", want)
		}
	}

	// commandInFlight gates the buttons for as long as the command fetch
	// lives, so every command fetch must carry an abort timer: a wedged
	// request may not leave the controls dead until the page is reloaded.
	if n := strings.Count(s, "new AbortController()"); n != 2 {
		t.Errorf("the two console command fetches must both be abortable, got %d AbortController uses", n)
	}

	// The tooltip text comes from the same field the button applies
	// PhaseAction used to hand out "label" while the button
	// read "title", so the hover text rendered as "undefined".
	start := strings.Index(s, "function phaseAction(phase) {")
	if start < 0 {
		t.Fatal("viewer.html has no phaseAction mapping")
	}
	if strings.Contains(s[start:start+600], "label:") {
		t.Error("phaseAction must describe its command in the field the button reads (title), not label")
	}

	// In "stopped" the merged button has no command: the match is over and
	// must be closed, which is what the stop button does.
	if !strings.Contains(s[start:start+600], "return null;") {
		t.Error("phaseAction must return no command for the phases the action button cannot handle")
	}
	if !strings.Contains(s[start:start+600], "return null;") {
		t.Error("phaseAction must return no command for the phases the action button cannot handle")
	}

	// The refusal of a rejected command is reported to the operator.
	if !strings.Contains(s, "res.body.error") {
		t.Error("viewer.html must show the server's refusal text next to the buttons")
	}
}

// TestViewerHTML_StopButtonGlyphFollowsPhase: while the match is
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

// TestViewerHTML_ClientRemoveButtons: every connected human
// client in the plain legend list gets a ✕ that removes it, but only while
// the match has not started and only on a live loopback page. The crosses
// belong to the legend, not to the results table, and the id reaches the
// server through a handler, not through markup.
func TestViewerHTML_ClientRemoveButtons(t *testing.T) {
	s := viewerPage(t)

	// The cross exists and is styled.
	if !strings.Contains(s, "btn.className = 'client-remove';") {
		t.Error("viewer.html does not render the client-remove button")
	}
	if !strings.Contains(s, "btn.textContent = '✕';") {
		t.Error("the client-remove button must show a cross")
	}
	if !strings.Contains(s, "#legend .client-remove {") {
		t.Error("the client-remove button has no CSS rule under #legend")
	}

	// It is built as an element inside the legend loop, so the player id
	// never passes through innerHTML, and it sends the remove command.
	legend := strings.Index(s, "// Update legend")
	if legend < 0 {
		t.Fatal("viewer.html has no legend update block")
	}
	legendEnd := strings.Index(s[legend:], "\n  }")
	if legendEnd < 0 {
		t.Fatal("could not find the end of the legend update block")
	}
	legendBlock := s[legend : legend+legendEnd]
	for _, want := range []string{
		"document.createElement('button')",
		"btn.addEventListener('click', () => removeClient(id));",
		"if (!isBot && controlsEnabled && currentPhase() === 'waiting') {",
	} {
		if !strings.Contains(legendBlock, want) {
			t.Errorf("the legend block is missing %q", want)
		}
	}
	if strings.Contains(legendBlock, "${id}") || strings.Contains(legendBlock, "${p.id}") {
		t.Error("the player id must not be interpolated into legend markup")
	}

	// The crosses belong to the legend only: the results table rows must
	// not grow a remove control (the list, not the table).
	// The legend update lives inside updatePlayersTable, so the table part
	// is everything before it.
	table := strings.Index(s, "function updatePlayersTable() {")
	tableEnd := strings.Index(s[table:], "// Update legend")
	if table < 0 || tableEnd < 0 {
		t.Fatal("could not isolate the results table rows")
	}
	if strings.Contains(s[table:table+tableEnd], "client-remove") {
		t.Error("the results table must not carry the client-remove control")
	}

	// The command: POST /api/v1/remove with the player id as JSON — the
	// console contract the server-side tests pin down.
	remove := strings.Index(s, "function removeClient(playerID) {")
	if remove < 0 {
		t.Fatal("viewer.html has no removeClient handler")
	}
	removeEnd := strings.Index(s[remove:], "\n  }")
	removeBlock := s[remove : remove+removeEnd]
	for _, want := range []string{
		"fetch('/api/v1/remove', {",
		"method: 'POST'",
		"body: JSON.stringify({ player_id: playerID })",
	} {
		if !strings.Contains(removeBlock, want) {
			t.Errorf("removeClient is missing %q", want)
		}
	}

	// The gate flag is set only in the live branch — the snapshot branch
	// never enables the crosses, because a recorded match has no server to
	// command.
	initIdx := strings.Index(s, "if (window.SNAPSHOT) {")
	elseIdx := strings.Index(s[initIdx:], "} else {")
	if initIdx < 0 || elseIdx < 0 {
		t.Fatal("viewer.html has no snapshot/live init split")
	}
	if strings.Contains(s[initIdx:initIdx+elseIdx], "controlsEnabled =") {
		t.Error("the snapshot branch must not enable the client-remove crosses")
	}
	if !strings.Contains(s[initIdx+elseIdx:], "controlsEnabled = pageIsLoopback();") {
		t.Error("the live branch must set controlsEnabled from pageIsLoopback()")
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

// TestViewerHTML_TypeBadgeGlyphs: the results table and the player legend
// mark participants with glyphs instead of the words Bot/Human.
// The pair is chosen by where the player runs, not by who types: 💻 for a
// built-in bot (it lives inside the server process), 🌐 for an external
// client (it connects over the network — a client is a bot of another kind,
// not necessarily a person). The table is rebuilt through one shared row
// template (normal update and the sort re-render both call it) and saved
// results snapshots use the very same page, so the markup is pinned once for
// all of them. The glyph
// stands on its own — the coloured badge background is gone (the glyph
// carries the meaning now), and the legend puts the glyph BEFORE the name so
// the icons line up vertically across rows of different name lengths.
// The table has no separate type column any more — the glyph sits
// inside the player cell right after the colour swatch, in the same order as
// in the legend. The engine/API terminology (bot/human) stays untouched —
// glyphs are only presentation.
func TestViewerHTML_TypeBadgeGlyphs(t *testing.T) {
	s := viewerPage(t)

	cell := `<td><span class="player-dot" style="background:${color}"></span>${isBot ? '💻' : '🌐'} ${escapeHtml(p.name || p.id)}</td>`
	if n := strings.Count(s, cell); n != 1 {
		t.Errorf("the shared row template must carry the glyph after the swatch exactly once, got %d", n)
	}
	// Legend: swatch, glyph, name — the glyph precedes the name so it
	// aligns vertically regardless of name length.
	if !strings.Contains(s, `<span class="swatch" style="background:${color}"></span>${isBot ? '💻' : '🌐'} ${escapeHtml(p.name || id)}`) {
		t.Error("the player legend must put the glyph before the name")
	}
	if strings.Contains(s, "'Bot' : 'Human'") {
		t.Error("the Bot/Human words must be gone from the page markup")
	}
	// The coloured badge is gone entirely — no badge markup, no CSS rules.
	if strings.Contains(s, "badge") {
		t.Error("the badge wrapper and its colour rules must be gone (audit #241)")
	}
}

// TestViewerHTML_ResultsTableColumns: column layout of the results table
// The observer-facing columns are row number (#), player
// territory, energy, status — the type glyph lives inside the
// player cell after the colour swatch and there is no separate type column;
// Score is hidden (it carries little information for an observer; the API
// state keeps the field). Headers follow their column; numeric cells
// align right, glyph cells center. The Territory and Energy headers are
// single glyphs (🚩, ⚡) with a title tooltip so the meaning survives; the
// Status header is an empty cell with a tooltip only. The # column is not
// sortable and shows row positions, not player-bound numbers.
func TestViewerHTML_ResultsTableColumns(t *testing.T) {
	s := viewerPage(t)

	if !strings.Contains(s, `<th data-sort="territory" title="Territory">↓ 🚩</th>`) {
		t.Error("the Territory header must be the flag glyph with the sort arrow on its left")
	}
	if !strings.Contains(s, `<th data-sort="energy" title="Energy">⚡</th>`) {
		t.Error("the Energy header must be the lightning glyph with a tooltip")
	}
	if strings.Contains(s, `data-sort="score"`) {
		t.Error("the Score column must be hidden from the results table")
	}
	// The separate Type column is gone — the glyph moved into
	// the player cell — and its header is gone with it.
	if strings.Contains(s, `title="Type"`) || strings.Contains(s, ">Type</th>") {
		t.Error("the separate Type column and its header must be gone (audit #246)")
	}
	// The first column is a plain row number: header "#", no data-sort,
	// cells carry the loop position.
	if !strings.Contains(s, "<th>#</th>") {
		t.Error("the row number column header must be a plain # without sorting")
	}
	if n := strings.Count(s, "<td>${i + 1}</td>"); n != 1 {
		t.Errorf("the shared row template must carry the row number cell exactly once, got %d", n)
	}
	// The name header is titled Player.
	if !strings.Contains(s, `<th data-sort="name">Player</th>`) {
		t.Error("the name header must be titled Player")
	}
	if strings.Contains(s, ">Name</th>") {
		t.Error("the old Name header word must be gone")
	}
	// Column order # -> player -> territory in the shared row template: the
	// player cell (swatch, glyph, name) sits between the row number and
	// the territory number.
	for _, order := range []string{
		"<td>${i + 1}</td>\n        <td><span class=\"player-dot\"",
		" ${escapeHtml(p.name || p.id)}</td>\n        <td>${p.territory || 0}</td>",
	} {
		if !strings.Contains(s, order) {
			t.Error("the column order # -> player -> territory must hold in the shared row template")
		}
	}
	// The Status header carries no word: the cells are self-describing
	// glyphs and the column is not sortable, so only the tooltip keeps the
	// name available (the id lets snapshot mode rename it to Alive — see
	// TestSnapshotRecordStatusIsAliveNotConnection).
	if !strings.Contains(s, `<th id="status-head" title="Status"></th>`) {
		t.Error("the Status header must be an empty cell with a tooltip")
	}
	if strings.Contains(s, ">Status</th>") {
		t.Error("the Status header word must be gone")
	}
	if strings.Contains(s, "<td>${p.score}</td>") {
		t.Error("score cells must be gone from the shared row template")
	}
	if n := strings.Count(s, "<td>${p.territory || 0}</td>"); n != 1 {
		t.Errorf("the shared row template must carry the territory cell exactly once, got %d", n)
	}

	// Alignment: every header centered (the block starts with the rule),
	// numeric columns right, glyph columns center.
	if !strings.Contains(s, "#players-table th {\n    text-align: center;") {
		t.Error("table headers must be centered")
	}
	for _, rule := range []string{
		"#players-table td:nth-child(1) { text-align: center; }", // row number
		"#players-table td:nth-child(3) { text-align: right; }",  // territory
		"#players-table td:nth-child(4) { text-align: right; }",  // energy
		"#players-table td:nth-child(5) { text-align: center; }", // status
		// Headers follow their column: Player left, numeric
		// headers right; the # and status headers stay centered.
		"#players-table th:nth-child(2) { text-align: left; }",
		"#players-table th:nth-child(3) { text-align: right; }",
		"#players-table th:nth-child(4) { text-align: right; }",
	} {
		if !strings.Contains(s, rule) {
			t.Errorf("missing alignment rule %q", rule)
		}
	}

	// Sort arrows of the right-aligned headers sit on the left of the
	// glyph, and the base-text extraction strips arrows from both ends so
	// the arrow side can flip without stacking arrows.
	if !strings.Contains(s, "const arrowLeftSorts = { territory: true, energy: true };") {
		t.Error("the arrow side map for right-aligned headers must exist")
	}
	if !strings.Contains(s, `arrow + ' ' + headerBaseTexts[k]`) {
		t.Error("updateArrows must prefix the arrow for left-arrow headers")
	}
	if !strings.Contains(s, `replace(/[↑↓]/g, '')`) {
		t.Error("header base text must strip arrows from both ends")
	}
}

// TestViewerHTML_SortArrowMatchesOrder pins the arrow↔order agreement
// The comparator reads sortDir=true as DESCENDING, so the
// rendered arrow for sortDir=true must be '↓', and the static markup's
// initial '↓ 🚩' must agree with the initial sortDir={territory:true} —
// otherwise the first SSE frame flips the arrow without any click.
func TestViewerHTML_SortArrowMatchesOrder(t *testing.T) {
	s := viewerPage(t)

	// Comparator: sortDir=true is descending (largest first).
	if !strings.Contains(s, "return sortDir[sortKey] ? vb - va : va - vb;") {
		t.Error("comparator must read sortDir=true as descending")
	}
	// updateArrows: same reading — descending renders '↓'.
	if !strings.Contains(s, "const desc = sortDir[k];") {
		t.Error("updateArrows must read the sortDir flag under its descending meaning")
	}
	if !strings.Contains(s, "const arrow = desc ? '\u2193' : '\u2191';") {
		t.Error("descending sort must render the down arrow")
	}
	// Initial state and static markup must agree (no flip on first paint).
	if !strings.Contains(s, "let sortDir = { territory: true };") {
		t.Error("initial sort must be territory descending")
	}
	if !strings.Contains(s, `<th data-sort="territory" title="Territory">↓ 🚩</th>`) {
		t.Error("static territory header must carry the down arrow matching the initial order")
	}
}

// TestViewerHTML_HistorySelection pins the history highlight:
// the selection key is turn+player_id (one entry per player action per
// turn), only the clicked entry is highlighted, and the highlight is
// restored when updateHistory rebuilds the list on every SSE frame.
func TestViewerHTML_HistorySelection(t *testing.T) {
	s := viewerPage(t)

	if !strings.Contains(s, "li.dataset.key = entry.turn + ':' + entry.player_id;") {
		t.Error("history entries must be keyed by turn+player_id, not turn alone")
	}
	if strings.Contains(s, "li.dataset.turn") {
		t.Error("the turn-only selection key must not come back")
	}
	if !strings.Contains(s, "if (li.dataset.key === selectedHistoryKey) li.classList.add('selected');") {
		t.Error("updateHistory must restore the selected class after rebuilding the list")
	}
	if !strings.Contains(s, "items.forEach(li => li.classList.toggle('selected', li.dataset.key === selectedHistoryKey));") {
		t.Error("the click handler must highlight exactly the clicked entry")
	}
}
