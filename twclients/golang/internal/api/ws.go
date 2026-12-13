package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"twclient/internal/models"
)

// WebSocket keepalive budget (twclients/AGENTS §13.3).
//
// The server pings every 25 s and closes the connection when no pong arrives
// within its pong wait of 120 s (twserver/internal/server/server.go).
// Answering the server's pings is not sufficient on its own: when the peer is
// alive but silent (a half-open TCP path), the client's read call waits
// forever and the server's own close frame travels the same broken direction,
// so it never arrives. The client therefore runs its own ping and enforces a
// read deadline, which turns "the peer stopped talking" into a connection
// error the game loop can recover from (audit #198).
//
// The values match the Python binding (websockets ping_interval=20,
// ping_timeout=10) so all three clients notice a dead peer on the same
// schedule.
const (
	WSPingInterval = 20 * time.Second
	WSPongTimeout  = 10 * time.Second

	// wsEventBuffer is how many decoded events may wait for the game loop.
	// The loop drains the channel continuously while it waits for the next
	// observation, so the depth only matters for bursts.
	wsEventBuffer = 64
)

// ErrConnectionLost is reported when the WebSocket read pump stopped without
// a more specific transport error.
var ErrConnectionLost = errors.New("websocket connection lost")

// WSConnection is one WebSocket connection to the game server.
//
// It is the whole transport half of the canonical interaction scheme
// (twclients/AGENTS §6.1): the game loop never touches the socket, it reads
// decoded events from Events() and writes actions with SubmitAction. The read
// pump runs on its own goroutine, keeps the connection alive (server pings are
// answered, our own pings are sent, reads have a deadline) and closes the
// Events channel when the connection dies, so a silent peer surfaces as a
// closed channel plus Err() instead of an endless wait.
type WSConnection struct {
	conn   *websocket.Conn
	logger *slog.Logger

	// Keepalive budget of this connection. Production always uses the
	// package constants (twclients/AGENTS §13.3); the fields exist so tests
	// can exercise the same code paths on a millisecond scale instead of
	// waiting 30 s for a deadline.
	pingInterval time.Duration
	pongTimeout  time.Duration
	readDeadline time.Duration

	// writeMu serializes action writes. gorilla/websocket allows only one
	// concurrent caller of the message write methods (audit #52). Control
	// frames use WriteControl, which the library documents as safe to call
	// concurrently with WriteMessage, so ping/pong never queue behind a
	// stalled action write.
	writeMu sync.Mutex

	events chan models.Event

	// done is closed by Close and stops the ping ticker.
	done      chan struct{}
	closeOnce sync.Once

	// readErr is written before the events channel is closed, so a reader
	// that observed the close is allowed to read it.
	readErr error
}

// newWSConnection wraps a dialed connection and starts its pumps.
func newWSConnection(conn *websocket.Conn, logger *slog.Logger, pingInterval, pongTimeout time.Duration) *WSConnection {
	w := &WSConnection{
		conn:         conn,
		logger:       logger,
		pingInterval: pingInterval,
		pongTimeout:  pongTimeout,
		// One ping interval plus one pong timeout: on a healthy connection
		// both the server ping (25 s) and our own ping (20 s) reset the
		// deadline before it expires.
		readDeadline: pingInterval + pongTimeout,
		events:       make(chan models.Event, wsEventBuffer),
		done:         make(chan struct{}),
	}

	// audit #255: лимит размера читаемого кадра. Без него read-pump
	// принимает кадры любого размера, тогда как Python-привязка ограничена
	// дефолтным max_size=1 MiB у websockets: сбойный или враждебный сервер
	// превращался в неограниченное потребление памяти клиентом. 4 MiB —
	// с большим запасом перекрывает самые крупные серверные OBSERVATION.
	conn.SetReadLimit(4 << 20)

	// Answer server pings with pongs, otherwise the server closes the
	// connection when its read deadline expires (audit #52). The default
	// gorilla ping handler would also shorten the read deadline to 10 s, so
	// the handler owns the deadline.
	conn.SetPingHandler(func(appData string) error {
		_ = conn.SetReadDeadline(time.Now().Add(w.readDeadline))
		return conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(w.pongTimeout))
	})
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(w.readDeadline))
	})

	go w.readPump()
	go w.pingPump()
	return w
}

// Events returns the channel of server events for this connection. It is
// closed when the connection dies; Err() then explains why.
func (w *WSConnection) Events() <-chan models.Event {
	return w.events
}

// Err returns why the read pump stopped. It is only meaningful after the
// Events channel has been closed.
func (w *WSConnection) Err() error {
	if w.readErr != nil {
		return w.readErr
	}
	return ErrConnectionLost
}

// SubmitAction sends one action message. The write deadline matters for the
// half-open case: without it a write to a peer that stopped reading would
// block the game loop forever.
func (w *WSConnection) SubmitAction(msg models.ActionMessage) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	if err := w.conn.SetWriteDeadline(time.Now().Add(w.pongTimeout)); err != nil {
		return fmt.Errorf("setting WebSocket write deadline: %w", err)
	}
	if err := w.conn.WriteJSON(msg); err != nil {
		return fmt.Errorf("writing action to WebSocket: %w", err)
	}
	return nil
}

// Close shuts the connection and its pumps down. Safe to call more than once.
func (w *WSConnection) Close() {
	w.closeOnce.Do(func() {
		close(w.done)
		// Ask politely first; the read pump turns the resulting error into
		// a channel close either way.
		_ = w.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(w.pongTimeout))
		_ = w.conn.Close()
	})
}

// readPump decodes every incoming frame into an Event and publishes it.
// Control frames (ping/pong/close) never reach it: gorilla hands them to the
// handlers above.
func (w *WSConnection) readPump() {
	defer close(w.events)

	for {
		// Reset per read: any frame — an event, a ping or a pong — proves
		// the peer is still talking.
		if err := w.conn.SetReadDeadline(time.Now().Add(w.readDeadline)); err != nil {
			w.readErr = fmt.Errorf("setting WebSocket read deadline: %w", err)
			return
		}

		_, data, err := w.conn.ReadMessage()
		if err != nil {
			w.readErr = err
			return
		}

		var evt models.Event
		if err := json.Unmarshal(data, &evt); err != nil {
			w.logger.Warn("undecodable WebSocket frame ignored", "error", err)
			continue
		}

		select {
		case w.events <- evt:
		case <-w.done:
			w.readErr = ErrConnectionLost
			return
		default:
			// The consumer is stuck. Dropping keeps the pump alive: a pump
			// blocked on a send would stop reading frames and get a healthy
			// connection closed. The oldest event goes, not this one — the
			// loop acts on the newest state, and AGENTS §6.2/§19.2 pin the
			// drop-oldest policy (audit #223).
			select {
			case old := <-w.events:
				w.logger.Warn("event buffer full, oldest event dropped",
					"type", old.Type, "turn", old.Turn, "buffer", wsEventBuffer)
			default:
			}
			// Single producer: the slot just freed guarantees this send.
			select {
			case w.events <- evt:
			case <-w.done:
				w.readErr = ErrConnectionLost
				return
			}
		}
	}
}

// pingPump sends our own pings so a peer that is alive but silent is detected
// within the read deadline instead of never (audit #198).
func (w *WSConnection) pingPump() {
	ticker := time.NewTicker(w.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			if err := w.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(w.pongTimeout)); err != nil {
				// The socket is gone. Closing here unblocks the read pump
				// immediately rather than waiting for its deadline.
				w.logger.Debug("WebSocket ping failed, closing connection", "error", err)
				w.Close()
				return
			}
		}
	}
}
