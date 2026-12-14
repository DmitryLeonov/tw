using System.Net.WebSockets;
using System.Text;
using System.Text.Json;
using System.Threading.Channels;
using TerritoryWars.Models;

namespace TerritoryWars.Api;

/// <summary>
/// WebSocket binding of the canonical client scheme (twclients/AGENTS §6.1):
/// the state channel of the client is this connection. One read pump turns
/// every server frame into a ServerEvent and publishes it on a bounded
/// channel; the game loop consumes that channel. Actions are written back on
/// the same connection. HTTP is not a state source — it stays only for join,
/// the recovery/final snapshot and the leaderboard.
///
/// This is the C# counterpart of the Go client's api.WSConnection
/// (internal/api/ws.go) and of the Python client's receive_event(): only the
/// transport plumbing differs between the three clients, the protocol rules
/// are identical (§15).
/// </summary>
public sealed class WebSocketConnection : IDisposable
{
    /// <summary>
    /// Keepalive parity with the server and the other two clients: the server
    /// pings every 25 s and closes when no pong arrives within wsPongWait
    /// (twserver/internal/server/server.go), the Python client uses
    /// websockets(ping_interval=20, ping_timeout=10) and the Go client sends
    /// its own pings every 20 s and fails the connection when its ping write
    /// or its read deadline expires (internal/api/ws.go). ClientWebSocket
    /// pings automatically at KeepAliveInterval and answers the server's
    /// pings, so the interval is set explicitly here rather than left at the
    /// library default of 30 s.
    /// </summary>
    public static readonly TimeSpan WsPingInterval = TimeSpan.FromSeconds(20);

    /// <summary>
    /// How long the client waits past its own ping for the peer to prove
    /// itself before declaring the connection lost. The sum of the two is the
    /// read deadline the pump puts on every receive; a half-open TCP peer
    /// that answers nothing is detected by that deadline.
    /// </summary>
    public static readonly TimeSpan WsPongTimeout = TimeSpan.FromSeconds(10);

    /// <summary>
    /// Depth of the event channel. Overflow drops the oldest event and keeps
    /// the connection: dropping the newest one (the channel's DropWrite mode)
    /// would throw away the state the loop is waiting for, and an unbounded
    /// queue turns a stalled consumer into a memory leak. 64 frames is more
    /// than a full turn's broadcast (ACCEPTED + RESOLVED + OBSERVATION per
    /// player) while staying readable in a student's debugger.
    /// </summary>
    public const int WsEventBuffer = 64;

    /// <summary>
    /// Bound of one outbound frame. Without it a peer that stops reading
    /// leaves SendAsync pending forever and the game loop hangs instead of
    /// reconnecting (parity with the Go write deadline).
    /// </summary>
    private static readonly TimeSpan WriteTimeout = TimeSpan.FromSeconds(10);

    /// <summary>
    /// Bound of the close handshake. CloseOutputAsync only waits for our own
    /// frame to leave; the deadline keeps a deaf server from stalling the
    /// loop on shutdown (Dispose must never hang).
    /// </summary>
    private static readonly TimeSpan CloseTimeout = TimeSpan.FromSeconds(2);

    /// <summary>
    /// How long Dispose() waits for the read pump to react to its
    /// cancellation before aborting the socket anyway. Long enough for the
    /// cancellation to reach a pending receive, short enough that a socket
    /// ignoring it cannot stall the client's exit.
    /// </summary>
    private static readonly TimeSpan PumpDrainTimeout = TimeSpan.FromSeconds(1);

    private readonly ClientWebSocket _ws;
    private readonly TimeSpan _pingInterval;
    private readonly TimeSpan _pongTimeout;
    private readonly TimeSpan _readDeadline;
    private readonly TimeSpan _pumpDrainTimeout;
    private readonly Channel<ServerEvent> _events;
    private readonly CancellationTokenSource _pumpCts;
    private readonly Task _pump;
    private readonly SemaphoreSlim _writeLock = new(1, 1);
    private Exception? _failure;
    private int _disposed;

    /// <summary>
    /// Wraps an established socket. The keepalive budget is a per-connection
    /// value, not a global, so tests can prove the deadline detection without
    /// waiting 30 s; production uses the parity constants above.
    /// pumpDrainTimeout is injectable for the same reason: a test can force
    /// the drain wait to expire while the pump is still running and prove
    /// that teardown stays quiet even then (audit #307).
    /// </summary>
    public WebSocketConnection(ClientWebSocket ws,
        TimeSpan? pingInterval = null, TimeSpan? pongTimeout = null,
        TimeSpan? pumpDrainTimeout = null)
    {
        _ws = ws;
        _pingInterval = pingInterval ?? WsPingInterval;
        _pongTimeout = pongTimeout ?? WsPongTimeout;
        _readDeadline = _pingInterval + _pongTimeout;
        _pumpDrainTimeout = pumpDrainTimeout ?? PumpDrainTimeout;
        _events = Channel.CreateBounded<ServerEvent>(new BoundedChannelOptions(WsEventBuffer)
        {
            FullMode = BoundedChannelFullMode.DropOldest,
        });
        _pumpCts = new CancellationTokenSource();
        _pump = Task.Run(() => ReadPumpAsync(_pumpCts.Token));
    }

    /// <summary>
    /// The state channel: every server frame, in arrival order. The game loop
    /// reads its next state here; nothing else is a state source (§6.1).
    /// </summary>
    public ChannelReader<ServerEvent> Events => _events.Reader;

    /// <summary>
    /// Why the connection stopped, null while it is healthy.
    /// </summary>
    public Exception? Failure => Volatile.Read(ref _failure);

    /// <summary>
    /// True while the connection can still carry actions and events.
    /// </summary>
    public bool IsAlive =>
        Volatile.Read(ref _failure) == null
        && _ws.State is WebSocketState.Connecting or WebSocketState.Open;

    /// <summary>
    /// Serializes writes: ClientWebSocket allows only one concurrent SendAsync,
    /// so a second concurrent writer throws InvalidOperationException.
    /// </summary>
    public async Task SubmitActionAsync(ActionMessage message, CancellationToken ct = default)
    {
        var failure = Failure;
        if (failure != null)
            throw new WebSocketException("WebSocket connection is closed", failure);
        var json = JsonSerializer.Serialize(message, Wire.SendOptions);
        var bytes = Encoding.UTF8.GetBytes(json);

        await _writeLock.WaitAsync(ct).ConfigureAwait(false);
        try
        {
            using var timeout = new CancellationTokenSource(WriteTimeout);
            using var linked = CancellationTokenSource.CreateLinkedTokenSource(ct, timeout.Token);
            await _ws.SendAsync(bytes, WebSocketMessageType.Text, true, linked.Token)
                .ConfigureAwait(false);
        }
        catch (Exception ex) when (ex is not OperationCanceledException || !ct.IsCancellationRequested)
        {
            SetFailure(new WebSocketException("WebSocket write failed", ex));
            throw new WebSocketException("WebSocket write failed", ex);
        }
        finally
        {
            // Dispose() releases the semaphore once the pump is down; a send
            // that was still unwinding at that moment must not fail on the
            // release itself — the connection is already gone.
            try { _writeLock.Release(); } catch (ObjectDisposedException) { }
        }
    }

    /// <summary>
    /// Sends the close frame; the release of the socket (pump cancel, abort,
    /// dispose) is done by the Dispose() call at the end. CloseAsync must not
    /// consume the disposal flag itself: that used to disable its own
    /// Dispose(), so the normal loop exit left the pump running to its read
    /// deadline and the socket open until the finalizer — the reconnect
    /// teardown was a no-op after it.
    /// CloseOutputAsync does not wait for the peer's close frame, so a server
    /// that never answers cannot stall the loop; the deadline only bounds our
    /// own frame.
    /// </summary>
    public async Task CloseAsync()
    {
        // Непотребляющая проверка — освобождение выполняет
        // Dispose(), у него собственный Interlocked-guard от гонок.
        if (Volatile.Read(ref _disposed) == 1) return;
        try
        {
            if (_ws.State == WebSocketState.Open)
            {
                using var timeout = new CancellationTokenSource(CloseTimeout);
                await _ws.CloseOutputAsync(WebSocketCloseStatus.NormalClosure, "closing", timeout.Token)
                    .ConfigureAwait(false);
            }
        }
        catch
        {
            // A close handshake that fails is expected when the peer is gone.
        }
        Dispose();
    }

    public void Dispose()
    {
        if (Interlocked.Exchange(ref _disposed, 1) == 1) return;
        // No close handshake here: GameApiClient.Dispose() runs on the
        // application-exit path, and waiting for a server that never answers
        // used to hang it.
        _pumpCts.Cancel();
        // The pump is waited for BEFORE the socket is torn down. Aborting
        // first raced the pump's pending ReceiveAsync: when the socket died
        // before the cancellation landed, the pump caught WebSocketException
        // instead of OperationCanceledException, the "peer silent" filter in
        // ReadPumpAsync no longer matched (the cancellation was already set),
        // and a normal stop or a planned reconnect logged a connection
        // failure. The wait is bounded — Dispose must never hang on a socket
        // that ignores the cancellation.
        bool drained;
        try { drained = _pump.Wait(_pumpDrainTimeout); } catch { drained = true; }
        SafeAbort();
        _ws.Dispose();
        // Both are released only once the pump is gone: nothing can take the
        // cancellation token or the write lock after this point. When the
        // bounded wait expired the pump is still running — it links a fresh
        // CTS to _pumpCts on every iteration, so disposing the token under it
        // made the next CreateLinkedTokenSource throw ObjectDisposedException,
        // and the pump reported that as a lost connection: a normal stop or a
        // planned reconnect logged "[WS] Connection lost" and set Failure.
        // The socket is already aborted, so the pump ends by itself, and its
        // cancellation check keeps that exit quiet (audit #307).
        if (drained)
        {
            _pumpCts.Dispose();
            _writeLock.Dispose();
        }
    }

    /// <summary>
    /// Reads frames until the connection ends. Every receive carries a read
    /// deadline: without one a peer that stops answering (half-open TCP) keeps
    /// this await pending forever, the event channel stays empty, and the loop
    /// never notices (the old read loop had no deadline, so a
    /// silent peer meant a zombie client that re-registered but never played).
    /// </summary>
    private async Task ReadPumpAsync(CancellationToken ct)
    {
        var buffer = new byte[8192];
        var message = new MemoryStream();
        try
        {
            while (!ct.IsCancellationRequested)
            {
                using var readCts = CancellationTokenSource.CreateLinkedTokenSource(ct);
                readCts.CancelAfter(_readDeadline);

                WebSocketReceiveResult result;
                try
                {
                    result = await _ws.ReceiveAsync(buffer, readCts.Token).ConfigureAwait(false);
                }
                catch (OperationCanceledException) when (!ct.IsCancellationRequested)
                {
                    throw new WebSocketException(
                        $"WebSocket peer silent for {_readDeadline.TotalSeconds:0}s");
                }

                if (result.MessageType == WebSocketMessageType.Close)
                    throw new WebSocketException(
                        $"server closed the WebSocket ({result.CloseStatus}): {result.CloseStatusDescription}");

                message.Write(buffer, 0, result.Count);
                if (!result.EndOfMessage) continue;

                var text = Encoding.UTF8.GetString(message.ToArray());
                message.SetLength(0);

                ServerEvent? evt = null;
                try
                {
                    // Same wire options as the writer: the server's JSON is
                    // snake_case for the fields the models spell with
                    // [JsonPropertyName] but plain camelCase for the rest
                    // (turn, score, energy), so deserializing without the
                    // policy silently leaves those at their default value.
                    evt = JsonSerializer.Deserialize<ServerEvent>(text, Wire.ReceiveOptions);
                }
                catch (JsonException ex)
                {
                    Logger.WriteLine($"[WS] Failed to parse event: {ex.Message}");
                }
                if (evt == null || string.IsNullOrEmpty(evt.Type)) continue;

                // DropOldest: the newest frame is what the loop needs, and the
                // buffer is bounded so a stalled consumer cannot grow memory.
                // Count is available on a bounded channel, so the drop that
                // TryWrite performs silently is still visible in the log.
                if (_events.Reader.Count >= WsEventBuffer)
                    Logger.WriteLine($"[WS] Event buffer full ({WsEventBuffer}): dropping the oldest " +
                        $"event to publish {evt.Type} (turn {evt.Turn}) — the loop is not consuming events");
                _events.Writer.TryWrite(evt);
            }
            if (!ct.IsCancellationRequested)
                SetFailure(new WebSocketException("WebSocket connection closed"));
        }
        catch (OperationCanceledException)
        {
            // Application shutdown: not a connection failure.
        }
        catch (Exception ex)
        {
            // The socket died while the application was already tearing the
            // connection down (Dispose aborts it, and a pump still inside the
            // loop can also lose the linked CTS). Either way the cancellation
            // verdict is ours, not the peer's: reporting it as "connection
            // lost" made a normal stop or a planned reconnect log a failure
            // the operator then reads as a dropped match (audit #307).
            if (ct.IsCancellationRequested) return;
            SetFailure(ex);
            Logger.WriteLine($"[WS] Connection lost: {ex.Message}");
        }
        finally
        {
            _events.Writer.TryComplete();
        }
    }

    private void SetFailure(Exception err)
    {
        Interlocked.CompareExchange(ref _failure, err, null);
    }

    private void SafeAbort()
    {
        try { _ws.Abort(); } catch { }
    }
}
