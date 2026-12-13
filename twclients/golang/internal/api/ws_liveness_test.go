package api

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"twclient/internal/models"
)

// discardLogger keeps the test output clean: the pumps log warnings for the
// exact conditions these tests provoke.
func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// isTimeout reports whether a transport error came from a deadline expiring
// rather than from a reset connection.
func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// TestKeepaliveBudgetParity pins the client-side keepalive budget
// (twclients/AGENTS §13.3). The Python binding is configured with
// websockets(ping_interval=20, ping_timeout=10) and the C# binding sets
// KeepAliveInterval explicitly, so all three clients must notice a dead peer
// on the same schedule. The read deadline is one ping interval plus one pong
// timeout, i.e. 30 s — the window inside which the game loop's eventTimeout
// (10 s) has already taken its HTTP state slice.
func TestKeepaliveBudgetParity(t *testing.T) {
	if WSPingInterval != 20*time.Second {
		t.Errorf("WSPingInterval = %v, want 20s (parity with websockets ping_interval)", WSPingInterval)
	}
	if WSPongTimeout != 10*time.Second {
		t.Errorf("WSPongTimeout = %v, want 10s (parity with websockets ping_timeout)", WSPongTimeout)
	}
	// ConnectWebSocket passes exactly these, and newWSConnection derives the
	// read deadline from their sum: both the server ping (25 s) and our own
	// ping (20 s) reset it before it expires.
	if got := WSPingInterval + WSPongTimeout; got != 30*time.Second {
		t.Errorf("production read deadline = %v, want 30s", got)
	}
}

// dialRaw dials the mock server directly so a test can wrap the connection in
// a WSConnection with a millisecond keepalive budget instead of waiting 30 s
// for the production deadline.
func dialRaw(t *testing.T, server *httptest.Server) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{}
	raw, _, err := dialer.Dial("ws"+server.URL[len("http"):], nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return raw
}

// TestReadDeadlineDetectsSilentPeer is the Go half of audit #198. Measured
// against a real server in a network namespace with the server→client direction
// DROPped: the old polling loop logged "failed to get observation during
// polling" 17 times, never reconnected and stayed a zombie forever, because
// gorilla's read blocked without a deadline and the server's own close frame
// travelled the same blackholed direction.
//
// Here the peer is alive but sends nothing at all (no events, no pings, and it
// swallows our pings instead of answering them). The read deadline must turn
// that silence into a transport error: the Events channel closes and Err()
// explains why.
func TestReadDeadlineDetectsSilentPeer(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		// Swallow pings instead of answering them: this is what a peer on the
		// far side of a one-way black hole looks like from here.
		conn.SetPingHandler(func(string) error { return nil })
		<-release
		_ = conn.Close()
	}))
	defer server.Close()

	conn := newWSConnection(dialRaw(t, server), discardLogger(), 20*time.Millisecond, 30*time.Millisecond)
	defer conn.Close()

	select {
	case evt, ok := <-conn.Events():
		if ok {
			t.Fatalf("unexpected event from a silent peer: %+v", evt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("silent peer never produced a connection error — the read deadline is not enforced")
	}

	err := conn.Err()
	if err == nil {
		t.Fatal("Err() is nil after the read pump stopped")
	}
	if !isTimeout(err) {
		t.Errorf("Err() = %v, want a deadline-exceeded error", err)
	}
}

// TestOwnPingKeepsIdleConnectionAlive is the other half of audit #198: the
// read deadline alone would kill a healthy connection that simply has nothing
// to send, so the client must run its own ping. The peer here sends no data
// frames and no pings but does answer pings with pongs — exactly a server
// whose event path is idle while its socket is fine. The connection must stay
// alive well past the read deadline.
func TestOwnPingKeepsIdleConnectionAlive(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// gorilla answers pings with pongs by default; just drain the socket
		// so the read side keeps running and the pong can travel back.
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	// readDeadline = 50 ms, our ping every 20 ms: without that ping the pump
	// dies after 50 ms, with it the pongs keep resetting the deadline.
	conn := newWSConnection(dialRaw(t, server), discardLogger(), 20*time.Millisecond, 30*time.Millisecond)
	defer conn.Close()

	select {
	case evt, ok := <-conn.Events():
		if ok {
			t.Fatalf("unexpected event: %+v", evt)
		}
		t.Fatalf("connection died although the peer answers pings: %v", conn.Err())
	case <-time.After(500 * time.Millisecond):
		// Still alive after ten read deadlines — the own ping is working.
	}
}

// TestEventBufferOverflowKeepsConnectionAlive pins the pump's overflow policy:
// a pump blocked on a full channel would stop answering pings and get a
// healthy connection closed by the server, so events are dropped with a
// warning instead. The loop notices the gap through the HTTP state slice of
// §6.1 rather than losing the connection.
//
// The drop is the OLDEST event, not the incoming one (§6.2/§19.2, same policy
// as the C# channel's DropOldest): the loop acts on the newest state, so
// keeping the tail of the stream is what preserves the usable information
// (audit #223).
func TestEventBufferOverflowKeepsConnectionAlive(t *testing.T) {
	const sent = wsEventBuffer + 50

	release := make(chan struct{})
	defer close(release)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()

		for i := 0; i < sent; i++ {
			if err := conn.WriteJSON(models.Event{Type: "STILL_ALIVE", Turn: i}); err != nil {
				return
			}
		}
		// Keep the socket alive with the heartbeat the real server also sends,
		// so the only thing that can kill the client is its own overflow policy.
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
					return
				}
			case <-release:
				return
			}
		}
	}))
	defer server.Close()

	conn := newWSConnection(dialRaw(t, server), discardLogger(), 20*time.Millisecond, 30*time.Millisecond)
	defer conn.Close()

	// Let the pump hit the full buffer while nobody is reading.
	time.Sleep(300 * time.Millisecond)

	seen := []int{}
	// The pump has to finish reading the whole burst before the surviving set
	// is final, so an under-filled channel is retried until the deadline
	// instead of being treated as the answer.
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case evt, ok := <-conn.Events():
			if !ok {
				t.Fatalf("connection died on buffer overflow: %v", conn.Err())
			}
			seen = append(seen, evt.Turn)
			continue
		default:
		}
		if len(seen) < wsEventBuffer && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if len(seen) != wsEventBuffer {
			t.Fatalf("saw %d events, want exactly the buffer size %d", len(seen), wsEventBuffer)
		}
		// Drop-oldest: the survivors are the newest frames, so the stream
		// ends with the last thing the server sent and starts where the
		// dropped prefix ends.
		if got, want := seen[len(seen)-1], sent-1; got != want {
			t.Fatalf("last surviving event has turn %d, want %d — the newest frame was dropped", got, want)
		}
		if got, want := seen[0], sent-wsEventBuffer; got != want {
			t.Fatalf("first surviving event has turn %d, want %d — the pump must drop the oldest events",
				got, want)
		}
		// The socket must still be usable after the drop.
		if err := conn.SubmitAction(models.ActionMessage{Type: "ACTION", Turn: 1,
			Actions: []models.Action{{Type: "pass"}}}); err != nil {
			t.Fatalf("connection unusable after an overflow drop: %v", err)
		}
		return
	}
}

// TestOverLimitFrameStopsReadPump (audit #255): без SetReadLimit read-pump
// принимал кадры любого размера, тогда как Python-привязка ограничена
// дефолтным max_size=1 MiB у websockets. Сбойный или враждебный сервер
// обязывает читателя остановиться на лимите: Events закрывается, а Err()
// объясняет причину — websocket.ErrReadLimit (в gorilla это он, а не
// ErrMessageTooLarge из других библиотек).
func TestOverLimitFrameStopsReadPump(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Кадр за лимитом 4 MiB: gorilla проверяет длину из заголовка кадра
		// и отказывает, не читая тело, поэтому размер здесь минимально
		// превышающий.
		_ = conn.WriteMessage(websocket.TextMessage, make([]byte, (4<<20)+1))
		<-release
	}))
	defer server.Close()

	// Секундный бюджет вместо миллисекундного: за него гарантированно
	// приходит именно ошибка лимита, а не истечение дедлайна чтения.
	conn := newWSConnection(dialRaw(t, server), discardLogger(), time.Second, time.Second)
	defer conn.Close()

	select {
	case evt, ok := <-conn.Events():
		if ok {
			t.Fatalf("over-limit frame reached the loop: %+v", evt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("over-limit frame did not stop the read pump — SetReadLimit is not enforced")
	}

	err := conn.Err()
	if !errors.Is(err, websocket.ErrReadLimit) {
		t.Errorf("Err() = %v, want websocket.ErrReadLimit", err)
	}
}

// TestUndecodableFrameIsSkipped (audit #256) — паритет с python
// TestUndecodableEventFrames: кадр, который не является JSON, логируется и
// пропускается; сокет и следующий кадр остаются рабочими, и это не ошибка
// соединения.
func TestUndecodableFrameIsSkipped(t *testing.T) {
	release := make(chan struct{})
	defer close(release)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage, []byte("not json")); err != nil {
			return
		}
		if err := conn.WriteJSON(models.Event{Type: "OBSERVATION", Turn: 3}); err != nil {
			return
		}
		<-release
	}))
	defer server.Close()

	// Секундный бюджет: сервер после двух кадров молчит, и при
	// миллисекундном дедлайне чтения тест мерил бы таймаут, а не пропуск
	// неразбираемого кадра.
	conn := newWSConnection(dialRaw(t, server), discardLogger(), time.Second, time.Second)
	defer conn.Close()

	select {
	case evt, ok := <-conn.Events():
		if !ok {
			t.Fatalf("connection died on an undecodable frame: %v", conn.Err())
		}
		if evt.Type != "OBSERVATION" || evt.Turn != 3 {
			t.Fatalf("got %+v, want the OBSERVATION that follows the garbage frame", evt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the frame after the undecodable one never reached the loop")
	}

	// Err() осмысленна только после закрытия Events (см. её комментарий),
	// поэтому «ошибки нет» проверяется напрямую: read-pump жив и readErr
	// не записан. Сокет при этом остаётся пригоден для отправки действия.
	if conn.readErr != nil {
		t.Errorf("readErr = %v, want nil: skipping a frame is not a connection error", conn.readErr)
	}
	if err := conn.SubmitAction(models.ActionMessage{Type: "ACTION", Turn: 3,
		Actions: []models.Action{{Type: "pass"}}}); err != nil {
		t.Errorf("connection unusable after an undecodable frame: %v", err)
	}
}
