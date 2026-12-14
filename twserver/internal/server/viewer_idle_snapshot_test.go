package server

import (
	"runtime"
	"testing"
	"time"

	"twserver/internal/game"
)

// The monitoring loop broadcasts on every resolved turn and on every
// viewer_update_interval tick. Building a snapshot walks the whole board and
// marshals it, which used to happen even when nobody was watching — an
// always-running server with no viewer attached paid that cost forever. With
// no subscribers the broadcast must return before the snapshot is built.
// SSE connections receive their first frame inline, so skipping the walk
// never leaves a subscriber stale.
//
// Allocated bytes are measured instead of wall time: the number is stable
// under load, and the board walk is exactly the work being skipped. The
// RoundManager loop is left in the waiting phase (gameStarted open) so the
// only allocations in the window come from the broadcast itself.
func TestViewer_BroadcastSkipsSnapshotWithoutSubscribers(t *testing.T) {
	v := newQuiescentViewer(t)

	idle := allocBytesPerCall(func() { v.broadcastState() })

	// Attach one subscriber and measure the same call doing its real work.
	c := attachViewerClient(v)
	defer detachViewerClient(v, c)

	broadcast := allocBytesPerCall(func() { v.broadcastState() })

	// Sanity check on the measurement itself: a 20x20 board snapshot is
	// hundreds of kilobytes, so a small number here means the test has
	// stopped observing the work it is meant to pin.
	if broadcast < 10_000 {
		t.Fatalf("subscribed broadcast allocated only %d bytes — the measurement is no longer meaningful", broadcast)
	}
	if idle*50 > broadcast {
		t.Errorf("broadcast with no subscribers allocated %d bytes per call against %d with one — the snapshot is still being built for nobody",
			idle, broadcast)
	}
}

// The history broadcast skips the same way: copying and rendering the bot log
// is only worth doing once somebody is subscribed.
func TestViewer_BroadcastHistorySkipsWithoutSubscribers(t *testing.T) {
	v := newQuiescentViewer(t)
	for i := 0; i < 500; i++ {
		v.botManager.logger.Log(BotLogEntry{Turn: i % 10, PlayerID: "p01", PlayerName: "Bot-1", ActionType: "move", Accepted: true})
	}

	idle := allocBytesPerCall(func() { v.broadcastHistory() })

	c := attachViewerClient(v)
	defer detachViewerClient(v, c)

	broadcast := allocBytesPerCall(func() { v.broadcastHistory() })

	if broadcast < 5_000 {
		t.Fatalf("subscribed history broadcast allocated only %d bytes — the measurement is no longer meaningful", broadcast)
	}
	if idle*50 > broadcast {
		t.Errorf("history broadcast with no subscribers allocated %d bytes per call against %d with one — the log is still being copied for nobody",
			idle, broadcast)
	}
}

// newQuiescentViewer builds a viewer over a 20x20 board with two registered
// players and a RoundManager that cannot resolve turns, so allocations
// measured around a broadcast belong to the broadcast.
func newQuiescentViewer(t *testing.T) *Viewer {
	t.Helper()
	engine := game.NewEngine(game.Config{
		MaxPlayers: 4,
		MaxTurns:   10,
		TurnDelay:  50 * time.Millisecond,
		Width:      20,
		Height:     20,
	})
	for _, name := range []string{"Alice", "Bob"} {
		if _, err := engine.Join(name); err != nil {
			t.Fatal(err)
		}
	}
	rm := NewRoundManager(engine, make(chan struct{})) // gameStarted open: no turns, no heartbeats
	rm.SetResultsDir(t.TempDir())
	// The loop is stopped before the measurement starts: nothing else may
	// allocate inside the window, and the viewer only reads engine and
	// lifecycle state, it does not need a running coordinator.
	rm.Shutdown()

	bm := NewBotManager(engine, rm, nil)
	return NewViewer(engine, bm, rm)
}

// attachViewerClient registers a subscriber without an HTTP stream: the test
// only needs the broadcast to take the delivery path.
func attachViewerClient(v *Viewer) *viewerClient {
	c := &viewerClient{
		events: make(chan viewerEvent, 64),
		done:   make(chan struct{}),
	}
	v.mu.Lock()
	v.clients[c] = true
	v.mu.Unlock()
	return c
}

func detachViewerClient(v *Viewer, c *viewerClient) {
	v.mu.Lock()
	delete(v.clients, c)
	v.mu.Unlock()
}

// allocBytesPerCall reports the average bytes allocated per call to f.
// TotalAlloc is cumulative and unaffected by collection, so a GC first keeps
// unrelated churn out of the window.
func allocBytesPerCall(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const runs = 20
	for i := 0; i < runs; i++ {
		f()
	}
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) / runs
}
