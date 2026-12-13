using System;
using System.Collections.Generic;
using System.IO;
using System.Linq;
using System.Net;
using System.Net.Sockets;
using System.Net.WebSockets;
using System.Reflection;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Channels;
using System.Threading.Tasks;
using TerritoryWars.Api;
using TerritoryWars.Game;
using TerritoryWars.Models;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// Liveness and transport rules of the state channel (twclients/AGENTS §6.1,
/// §13.3): the WebSocket carries the game state, so the client must notice a
/// dead peer by itself instead of waiting for a frame that never comes,
/// must not lose a healthy idle connection, must not grow
/// memory when the loop stops consuming, and must release the socket it
/// replaces without ever hanging on teardown.
///
/// This is the C# counterpart of the Go client's internal/api/ws_liveness_test.go
/// and ws_write_test.go; the protocol rules are identical, only the transport
/// plumbing differs (§15).
/// </summary>
// Shares the process-wide Logger with LoggerTests and GameLoopTests: the
// dispose pin below reads the log file, and a concurrent Logger.Init would
// swap the writer out from under it.
[Collection("LoggerState")]
public class WebSocketLivenessTests
{
    private static readonly TimeSpan TestPingInterval = TimeSpan.FromMilliseconds(20);
    private static readonly TimeSpan TestPongTimeout = TimeSpan.FromMilliseconds(30);

    /// <summary>
    /// Mock that serves a WebSocket upgrade on any path and hands the
    /// established socket to the handler.
    /// </summary>
    private static (string baseUrl, HttpListener listener) StartWebSocketMock(
        Func<WebSocket, Task> handler)
    {
        int port;
        var probe = new TcpListener(IPAddress.Loopback, 0);
        probe.Start();
        port = ((IPEndPoint)probe.LocalEndpoint).Port;
        probe.Stop();

        var listener = new HttpListener();
        listener.Prefixes.Add($"http://127.0.0.1:{port}/");
        listener.Start();

        _ = Task.Run(async () =>
        {
            while (listener.IsListening)
            {
                HttpListenerContext ctx;
                try
                {
                    ctx = await listener.GetContextAsync();
                }
                catch
                {
                    return; // listener stopped
                }

                if (!ctx.Request.IsWebSocketRequest)
                {
                    ctx.Response.StatusCode = 404;
                    ctx.Response.Close();
                    continue;
                }

                var wsCtx = await ctx.AcceptWebSocketAsync(null);
                try
                {
                    await handler(wsCtx.WebSocket);
                }
                catch
                {
                    // The client went away mid-handler: the test asserts on the
                    // client side, not on the mock.
                }
            }
        });

        return ($"http://127.0.0.1:{port}", listener);
    }

    /// <summary>
    /// Dials the mock with the same socket setup GameApiClient uses
    /// (ws:// scheme, keepalive interval from the binding) so the pump under
    /// test sees production-shaped traffic.
    /// </summary>
    private static async Task<ClientWebSocket> DialAsync(string baseUrl)
    {
        var socket = new ClientWebSocket();
        socket.Options.KeepAliveInterval = WebSocketConnection.WsPingInterval;
        var uri = baseUrl.Replace("http://", "ws://") + "/ws?token=tok";
        using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));
        await socket.ConnectAsync(new Uri(uri), cts.Token);
        return socket;
    }

    private static string FindSourceFile(string relativePath)
    {
        // Test binaries live in Tests/bin/<cfg>/<tfm>/ — walk up until the
        // client source tree is found (same pattern as ProjectHygieneTests).
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir != null)
        {
            var candidate = Path.Combine(dir.FullName, relativePath);
            if (File.Exists(candidate))
                return candidate;
            dir = dir.Parent;
        }
        throw new FileNotFoundException(relativePath + " not found");
    }

    /// <summary>
    /// Keepalive parity of the three bindings (AGENTS §13.3): the
    /// Python binding is configured with websockets(ping_interval=20,
    /// ping_timeout=10), the Go binding pings every 20 s and puts a read
    /// deadline of ping+pong on every receive, and the C# binding sets
    /// KeepAliveInterval explicitly instead of taking the library default of
    /// 30 s. The event-wait budget of the loop is one shared value as well:
    /// 10 s in all three clients, where the C# client used to spread the same
    /// budget over a 10 s response wait plus an unbounded 500 ms polling loop.
    /// </summary>
    [Fact]
    public void KeepaliveAndEventBudgets_AreIdenticalInAllThreeBindings()
    {
        Assert.Equal(TimeSpan.FromSeconds(20), WebSocketConnection.WsPingInterval);
        Assert.Equal(TimeSpan.FromSeconds(10), WebSocketConnection.WsPongTimeout);
        // The pump's read deadline is derived from their sum: it must sit above
        // the server's own ping period (25 s, twserver/internal/server/server.go)
        // so a healthy connection never trips it.
        Assert.Equal(TimeSpan.FromSeconds(30),
            WebSocketConnection.WsPingInterval + WebSocketConnection.WsPongTimeout);

        // One event-wait budget for the whole loop (§6.1).
        Assert.Equal(TimeSpan.FromSeconds(10), GameLoop.DefaultEventTimeout);

        // Event buffer parity with Go's wsEventBuffer.
        Assert.Equal(64, WebSocketConnection.WsEventBuffer);

        // ClientWebSocket would otherwise ping at its 30 s library default: the
        // interval is set from the binding constant, not left to the library.
        var clientSource = File.ReadAllText(FindSourceFile("Api/GameApiClient.cs"));
        Assert.Contains("socket.Options.KeepAliveInterval = WebSocketConnection.WsPingInterval",
            clientSource);
    }

    /// <summary>
    /// The C# half of the keepalive parity check. Measured against a real server in a network
    /// namespace with the server→client direction DROPped: the old client
    /// never noticed — its HTTP polling loop logged the failing state reads and
    /// kept polling, so it stayed a zombie that was still registered but never
    /// played again.
    ///
    /// Here the peer completed the handshake and then sends nothing at all. The
    /// pump's read deadline must turn that silence into a connection failure:
    /// the event channel completes and Failure explains why.
    /// </summary>
    [Fact]
    public async Task ReadDeadline_TurnsSilentPeerIntoConnectionFailure()
    {
        var hold = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var (baseUrl, listener) = StartWebSocketMock(async ws =>
        {
            // Silent peer: no events, no close frame, just an open socket.
            _ = ws;
            await hold.Task;
        });

        try
        {
            var socket = await DialAsync(baseUrl);
            using var conn = new WebSocketConnection(socket, TestPingInterval, TestPongTimeout);

            var completed = await Task.WhenAny(
                conn.Events.Completion, Task.Delay(TimeSpan.FromSeconds(2)));
            Assert.True(ReferenceEquals(completed, conn.Events.Completion),
                "a silent peer never produced a connection failure — the read deadline "
                + "is not enforced (audit #198)");

            Assert.NotNull(conn.Failure);
            Assert.Contains("silent", conn.Failure!.Message);
            Assert.False(conn.IsAlive);
        }
        finally
        {
            hold.TrySetResult();
            listener.Stop();
        }
    }

    /// <summary>
    /// The other half of: a deadline alone would kill a healthy
    /// connection that simply has nothing to send, so the deadline has to be
    /// reset by peer activity. The real server broadcasts STILL_ALIVE every 3 s
    /// in every wait state — the registration window, a pause and the game
    /// itself (twserver/internal/server/round_manager.go) — so an idle match
    /// still produces data frames.
    ///
    /// Note the transport difference, which is the only allowed one (§15): the
    /// Go read pump is also reset by control frames, while ClientWebSocket
    /// consumes ping/pong inside the library and its own keepalive is a
    /// one-way probe that the peer never answers (measured: the client puts
    /// unsolicited Pong frames on the wire at KeepAliveInterval). The C#
    /// binding therefore relies on the server's data heartbeat; with a 30 s
    /// deadline against a 3 s heartbeat there is a tenfold margin.
    /// </summary>
    [Fact]
    public async Task PeerHeartbeat_KeepsConnectionAlivePastTheReadDeadline()
    {
        using var stop = new CancellationTokenSource();
        var (baseUrl, listener) = StartWebSocketMock(async ws =>
        {
            var frame = Encoding.UTF8.GetBytes("""{"type":"STILL_ALIVE","turn":1}""");
            while (!stop.Token.IsCancellationRequested && ws.State == WebSocketState.Open)
            {
                await ws.SendAsync(frame, WebSocketMessageType.Text, true, stop.Token);
                await Task.Delay(20, stop.Token); // the test deadline is 50 ms
            }
        });

        try
        {
            var socket = await DialAsync(baseUrl);
            using var conn = new WebSocketConnection(socket, TestPingInterval, TestPongTimeout);

            // Ten read deadlines without a single event consumed.
            await Task.Delay(TimeSpan.FromMilliseconds(500));

            Assert.Null(conn.Failure);
            Assert.True(conn.IsAlive,
                $"idle connection died anyway: {conn.Failure?.Message}");
            Assert.True(conn.Events.Count >= 5,
                $"the heartbeat did not reach the channel (count={conn.Events.Count})");
        }
        finally
        {
            stop.Cancel();
            listener.Stop();
        }
    }

    /// <summary>
    /// The pump must decode server frames with the production receive options
    /// (Wire.ReceiveOptions). The server's JSON spells most keys in lower case
    /// (turn, score, energy), which the un-attributed model properties only
    /// match through case-insensitive matching: deserializing without it binds
    /// the [JsonPropertyName] fields and silently leaves every number at 0 —
    /// a client that sees turn 0 forever and never plays again (§4 — identical
    /// treatment of one Observation in all clients).
    /// </summary>
    [Fact]
    public async Task ReadPump_DecodesNumbersWithTheWireOptions()
    {
        var (baseUrl, listener) = StartWebSocketMock(async ws =>
        {
            var frame = Encoding.UTF8.GetBytes(
                """{"type":"OBSERVATION","turn":11,"observation":{"turn":11,"score":70,"energy":5,"game_over":false}}""");
            await ws.SendAsync(frame, WebSocketMessageType.Text, true, CancellationToken.None);
            await Task.Delay(TimeSpan.FromSeconds(5));
        });

        try
        {
            var socket = await DialAsync(baseUrl);
            using var conn = new WebSocketConnection(socket,
                TimeSpan.FromSeconds(5), TimeSpan.FromSeconds(5));

            var evt = await conn.Events.ReadAsync(CancellationToken.None);

            Assert.Equal("OBSERVATION", evt.Type);
            Assert.Equal(11, evt.Turn);
            Assert.NotNull(evt.Observation);
            Assert.Equal(11, evt.Observation!.Turn);
            Assert.Equal(70, evt.Observation.Score);
            Assert.Equal(5, evt.Observation.Energy);
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// Overflow policy of the pump: a pump blocked on a full channel would
    /// stop reading, so the server would close a healthy connection — the
    /// oldest events are dropped instead and the socket stays usable. The loop
    /// notices the gap through the HTTP state slice of §6.1 rather than losing
    /// the connection.
    /// </summary>
    [Fact]
    public async Task EventBufferOverflow_DropsOldestEventsAndKeepsConnectionUsable()
    {
        const int sent = WebSocketConnection.WsEventBuffer + 50;

        var actionArrived = new TaskCompletionSource<string>(TaskCreationOptions.RunContinuationsAsynchronously);
        var (baseUrl, listener) = StartWebSocketMock(async ws =>
        {
            for (int i = 0; i < sent; i++)
            {
                var frame = Encoding.UTF8.GetBytes($$"""{"type":"STILL_ALIVE","turn":{{i}}}""");
                await ws.SendAsync(frame, WebSocketMessageType.Text, true, CancellationToken.None);
            }

            // The socket must still carry an action after the drop.
            var buf = new byte[4096];
            var result = await ws.ReceiveAsync(buf, CancellationToken.None);
            actionArrived.TrySetResult(Encoding.UTF8.GetString(buf, 0, result.Count));
        });

        try
        {
            var socket = await DialAsync(baseUrl);
            // Long deadline: here the only thing allowed to kill the connection
            // is the overflow policy itself.
            using var conn = new WebSocketConnection(socket,
                TimeSpan.FromSeconds(5), TimeSpan.FromSeconds(5));

            // Let the flood hit the full buffer while nobody is reading.
            await Task.Delay(TimeSpan.FromMilliseconds(300));

            Assert.True(conn.IsAlive,
                $"connection died on buffer overflow: {conn.Failure?.Message}");

            var events = new List<ServerEvent>();
            while (conn.Events.TryRead(out var evt))
                events.Add(evt);

            Assert.Equal(WebSocketConnection.WsEventBuffer, events.Count);
            // DropOldest, not DropWrite: the state the loop is waiting for is
            // the newest frame, so the tail of the flood must survive.
            Assert.Equal(sent - 1, events[^1].Turn);
            Assert.Equal(sent - WebSocketConnection.WsEventBuffer, events[0].Turn);

            await conn.SubmitActionAsync(new ActionMessage
            {
                Type = "ACTION",
                Turn = 1,
                Actions = new List<TerritoryWars.Models.Action> { new() { Type = "pass" } }
            });

            var arrived = await Task.WhenAny(actionArrived.Task, Task.Delay(TimeSpan.FromSeconds(5)));
            Assert.True(ReferenceEquals(arrived, actionArrived.Task),
                "the mock never received the action — the socket was unusable after the drop");
            var frame = await actionArrived.Task;
            // The wire format the loop is expected to produce (§15):
            // camelCase, and pass without a target key.
            Assert.Contains("\"type\":\"pass\"", frame);
            Assert.DoesNotContain("target", frame);
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// ConnectWebSocketAsync overwrote the socket field with the
    /// new connection, so the ClientWebSocket of the previous one stayed open
    /// until the finalizer ran — one leaked TCP descriptor per reconnect. The
    /// mock server counts the connections it has seen torn down at the TCP
    /// level; after a reconnect the abandoned one must already be gone.
    /// </summary>
    [Fact]
    public async Task ConnectWebSocketAsync_ClosesSocketOfPreviousConnection()
    {
        var (baseUrl, listener, closedConnections) = StartMockWebSocketPool();
        try
        {
            using var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            await api.ConnectWebSocketAsync(cts.Token);   // connection #1
            await api.ConnectWebSocketAsync(cts.Token);   // reconnect: #2

            // The new connection is alive, so only the abandoned one may show
            // up as closed. Give the FIN a short window to reach the peer.
            var deadline = DateTime.UtcNow.AddSeconds(5);
            while (closedConnections() < 1 && DateTime.UtcNow < deadline)
                await Task.Delay(50);

            Assert.True(closedConnections() >= 1,
                "the WebSocket of the previous connection was never closed (audit #126)");
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// The test above could not see the CloseAsync defect — the
    /// loop's real exit sequence is CloseAsync (GameLoop.RunOnConnectionAsync
    /// finally) followed by ConnectWebSocketAsync on the next reconnect, and
    /// CloseAsync used to consume the disposal flag, so both its own Dispose()
    /// and the teardown above early-returned: the pump survived to its read
    /// deadline and the abandoned socket stayed open until the finalizer.
    /// Against the pool mock (counts TCP teardowns, never answers a close
    /// frame) the sequence must show: CloseAsync completes the event channel
    /// (pump cancelled) and the mock observes the previous socket gone.
    /// </summary>
    [Fact]
    public async Task CloseAsync_ReleasesSocketOfPreviousConnection()
    {
        var (baseUrl, listener, closedConnections) = StartMockWebSocketPool();
        try
        {
            using var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            var first = await api.ConnectWebSocketAsync(cts.Token);
            await first.CloseAsync();                   // the loop's finally path
            await api.ConnectWebSocketAsync(cts.Token); // reconnect: #2

            // CloseAsync must have cancelled the pump: its channel completes.
            // Before the fix the pump lived on to its 30 s read deadline.
            var completed = await Task.WhenAny(
                first.Events.Completion, Task.Delay(TimeSpan.FromSeconds(5)));
            Assert.True(ReferenceEquals(completed, first.Events.Completion),
                "CloseAsync left the read pump running (audit #248)");

            // And the socket must be gone at the TCP level: the mock never
            // answers the close frame, so only the abort/dispose behind
            // Dispose() can produce the FIN/RST the mock counts.
            var deadline = DateTime.UtcNow.AddSeconds(5);
            while (closedConnections() < 1 && DateTime.UtcNow < deadline)
                await Task.Delay(50);

            Assert.True(closedConnections() >= 1,
                "CloseAsync left the previous socket open — its Dispose was " +
                "disabled by the consumed flag (audit #248)");
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// Dispose runs on the application-exit path, where waiting
    /// for a peer that never answers the close frame used to hang the client
    /// forever. The exit path aborts instead of performing the handshake.
    /// </summary>
    [Fact]
    public async Task Dispose_DoesNotHangWhenServerIgnoresCloseHandshake()
    {
        var (baseUrl, listener) = StartMockWebSocket();
        try
        {
            var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));
            await api.ConnectWebSocketAsync(cts.Token);

            // The mock keeps the socket open for 30 s and never echoes the
            // close frame.
            var dispose = Task.Run(api.Dispose);
            var finished = await Task.WhenAny(
                dispose, Task.Delay(TimeSpan.FromSeconds(15)));
            Assert.True(ReferenceEquals(finished, dispose),
                "Dispose() stuck in the WebSocket close handshake (audit #51)");
            await dispose; // surface any unexpected exception
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// Dispose() during an active receive must not be recorded as a connection
    /// failure (audit #300). Dispose used to cancel the pump and abort the
    /// socket without waiting for the pump: the pending ReceiveAsync then
    /// completed with WebSocketException instead of OperationCanceledException,
    /// the peer-silent filter in ReadPumpAsync no longer matched (the
    /// cancellation was already set), and the pump stored a failure and logged
    /// "[WS] Connection lost" — a normal stop and every planned reconnect
    /// reported a connection failure in the log. The fix makes Dispose wait
    /// for the pump before tearing the socket down, so the observable contract
    /// is: when Dispose returns, the pump has already exited (its channel is
    /// completed) and no failure was recorded.
    /// </summary>
    [Fact]
    public async Task Dispose_DuringActiveReceive_ExitsQuietly()
    {
        var hold = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var (baseUrl, listener) = StartWebSocketMock(async ws =>
        {
            // Silent peer: the pump stays parked in ReceiveAsync.
            _ = ws;
            await hold.Task;
        });

        try
        {
            var socket = await DialAsync(baseUrl);
            // Long keepalive pair: the read deadline (sum of the two) is 10 s,
            // so the only thing that can end this pump is Dispose itself.
            var conn = new WebSocketConnection(socket,
                TimeSpan.FromSeconds(5), TimeSpan.FromSeconds(5));

            await Task.Delay(TimeSpan.FromMilliseconds(200)); // let the pump enter the receive

            conn.Dispose();

            // The wait belongs to Dispose: after it returns the pump is gone,
            // not still unwinding somewhere on the thread pool.
            Assert.True(conn.Events.Completion.IsCompleted,
                "Dispose returned while the read pump was still running — it does not "
                + "wait for the pump before aborting the socket (audit #300)");

            // And the pump exited through the cancellation path: had the abort
            // raced it, the catch in ReadPumpAsync would have stored a failure
            // and logged the connection loss.
            Assert.Null(conn.Failure);
        }
        finally
        {
            hold.TrySetResult();
            listener.Stop();
        }
    }

    /// <summary>
    /// Companion of Dispose_DuringActiveReceive_ExitsQuietly for the case that
    /// bounded wait cannot cover: the drain window expires while the pump is
    /// still running — a flood of events, or a log write that blocks. Dispose
    /// then aborts the socket and walks away, and the pump's own exit must stay
    /// quiet. The old code released the pump's cancellation token under the
    /// live pump, so its next CreateLinkedTokenSource threw
    /// ObjectDisposedException into ReadPumpAsync's unconditional catch:
    /// SetFailure plus "[WS] Connection lost" — exactly the false connection
    /// failure the #300 fix existed to suppress. The token and the write lock
    /// are now released only when the drain confirmed the pump is gone.
    /// </summary>
    [Fact]
    public async Task Dispose_WhilePumpOutlivesDrain_ExitsQuietly()
    {
        var dir = Path.Combine(Path.GetTempPath(), "tw-ws-dispose-pin", Guid.NewGuid().ToString("N"));
        var logFile = Path.Combine(dir, "ws.log");
        TerritoryWars.Logger.Init(logFile);

        var stopMock = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var (baseUrl, listener) = StartWebSocketMock(async ws =>
        {
            // Nobody reads the channel, so every frame past the 64th takes the
            // drop-oldest logging path: the pump spends its time inside the
            // loop body — between receives, which is where a released token
            // used to bite.
            for (int i = 0; !stopMock.Task.IsCompleted; i++)
            {
                var frame = Encoding.UTF8.GetBytes($$"""{"type":"OBSERVATION","turn":{{i}}}""");
                await ws.SendAsync(frame, WebSocketMessageType.Text, true, CancellationToken.None);
                await Task.Delay(TimeSpan.FromMilliseconds(2));
            }
        });

        try
        {
            var socket = await DialAsync(baseUrl);
            var conn = new WebSocketConnection(socket,
                TimeSpan.FromSeconds(5), TimeSpan.FromSeconds(5),
                pumpDrainTimeout: TimeSpan.Zero);

            // The flood is running: the pump is looping, not parked.
            await Task.Delay(TimeSpan.FromMilliseconds(300));

            conn.Dispose();

            // The channel is bounded (DropOldest) and nobody consumed the flood,
            // so its reader is still full: Completion only fires once the pump
            // finished AND the buffer is empty. Drain first, then wait for the
            // pump's exit.
            while (conn.Events.TryRead(out _)) { }

            // The aborted socket ends the pump on its own; Dispose did not
            // wait for it, so give it a moment to finish and then look at what
            // the exit left behind.
            await Task.WhenAny(conn.Events.Completion, Task.Delay(TimeSpan.FromSeconds(5)));
            Assert.True(conn.Events.Completion.IsCompleted,
                "the read pump never finished after Dispose aborted its socket");

            Assert.Null(conn.Failure);

            string logged = string.Empty;
            if (File.Exists(logFile))
            {
                try { logged = File.ReadAllText(logFile); } catch (IOException) { }
            }
            Assert.DoesNotContain("Connection lost", logged);
        }
        finally
        {
            stopMock.TrySetResult();
            listener.Stop();
            TerritoryWars.Logger.Dispose();
            try { Directory.Delete(dir, true); } catch (IOException) { }
        }
    }

    /// <summary>
    /// Deterministic companion of the pin above. The ObjectDisposedException
    /// window is narrow — after the cancellation the pump normally leaves at
    /// its loop check before it can re-link the token — so the behavioral pin
    /// documents the contract but cannot be made to fail on the old code on
    /// demand. What must not regress is the shape of the teardown itself: the
    /// pump's cancellation token and the write lock are released only inside
    /// the drained guard, and the pump's unconditional catch re-checks the
    /// cancellation before it may call a teardown a lost connection.
    /// </summary>
    [Fact]
    public void Dispose_ReleasesPumpResourcesOnlyUnderTheDrainedGuard()
    {
        var source = File.ReadAllText(FindSourceFile("Api/WebSocketConnection.cs"));

        var start = source.IndexOf("public void Dispose()", StringComparison.Ordinal);
        Assert.True(start >= 0, "Dispose() not found in WebSocketConnection.cs");
        int open = source.IndexOf('{', start);
        int depth = 0, end = open;
        for (int i = open; i < source.Length; i++)
        {
            if (source[i] == '{') depth++;
            else if (source[i] == '}' && --depth == 0) { end = i; break; }
        }
        string body = source.Substring(open, end - open + 1);

        int guard = body.IndexOf("if (drained)", StringComparison.Ordinal);
        Assert.True(guard >= 0,
            "Dispose() waits for the pump with a bounded timeout but no longer " +
            "records whether that wait confirmed the pump is gone (audit #307)");
        string guardBlock = body.Substring(guard);
        Assert.Contains("_pumpCts.Dispose();", guardBlock);
        Assert.Contains("_writeLock.Dispose();", guardBlock);

        // Outside the guard the releases must be gone: unconditional ones are
        // what made the live pump's next CreateLinkedTokenSource throw.
        string beforeGuard = body.Substring(0, guard);
        Assert.DoesNotContain("_pumpCts.Dispose();", beforeGuard);
        Assert.DoesNotContain("_writeLock.Dispose();", beforeGuard);

        // The pump's final catch must keep a cancelled teardown quiet.
        Assert.Contains("if (ct.IsCancellationRequested) return;", source);
    }

    /// <summary>
    /// The loop's normal exit path closes the connection politely; either way
    /// the binding must stop accepting work afterwards, so a stale connection
    /// cannot be used to submit an action after its socket is gone.
    /// </summary>
    [Fact]
    public async Task CloseAsync_StopsTheChannelAndRejectsFurtherActions()
    {
        var hold = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        var (baseUrl, listener) = StartWebSocketMock(async ws =>
        {
            var buf = new byte[4096];
            try
            {
                while (true)
                {
                    var result = await ws.ReceiveAsync(buf, CancellationToken.None);
                    if (result.MessageType == WebSocketMessageType.Close) break;
                }
            }
            catch (WebSocketException)
            {
                // Abort instead of a close frame — still a ended connection.
            }
            await hold.Task;
        });

        try
        {
            var socket = await DialAsync(baseUrl);
            var conn = new WebSocketConnection(socket,
                TimeSpan.FromSeconds(5), TimeSpan.FromSeconds(5));

            await conn.CloseAsync();

            Assert.False(conn.IsAlive);
            await conn.Events.Completion; // the channel completed, no hang

            var ex = await Record.ExceptionAsync(() => conn.SubmitActionAsync(new ActionMessage
            {
                Type = "ACTION",
                Turn = 1,
                Actions = new List<TerritoryWars.Models.Action> { new() { Type = "pass" } }
            }));
            Assert.NotNull(ex);
        }
        finally
        {
            hold.TrySetResult();
            listener.Stop();
        }
    }

    /// <summary>
    /// Guard against the old schemes coming back (twclients/AGENTS §6.1): the
    /// state channel belongs to the connection, the client is HTTP-only, and
    /// neither the message queue nor the action-verdict machinery nor the
    /// manual token adoption of the previous C# design is reachable. A second
    /// path for actions or for state is exactly the divergence that made half
    /// of the client defects language-specific.
    /// </summary>
    [Fact]
    public void GameApiClient_ExposesNoActionSubmitterNoQueueNoTokenAdoption()
    {
        var names = typeof(GameApiClient)
            .GetMethods(BindingFlags.Public | BindingFlags.Instance)
            .Select(m => m.Name)
            .ToList();

        // Actions go out over the connection, never over HTTP and never through
        // a client-level submitter that writes to a socket field.
        Assert.DoesNotContain(names, n => n.Contains("SubmitAction"));

        // The response queue and its verdict machinery are gone: a verdict is an
        // ordinary event, not a turn signal (§6.1).
        Assert.DoesNotContain(names, n => n.Contains("WaitForActionResponse"));
        Assert.DoesNotContain(names, n => n.Contains("Dequeue"));
        Assert.DoesNotContain(names, n => n.Contains("BufferedMessage"));

        // JoinAsync adopts the token, so the manual adoption of the old
        // reconnect branch has no callers left.
        Assert.DoesNotContain(names, n => n == "UpdateToken");

        var fields = typeof(GameApiClient)
            .GetFields(BindingFlags.NonPublic | BindingFlags.Instance)
            .Select(f => f.Name)
            .ToList();
        Assert.DoesNotContain("_messageQueue", fields);
        Assert.DoesNotContain("_webSocket", fields);

        // What stays is the canonical surface: HTTP for join/state/leaderboard
        // and one dial that returns the state channel.
        Assert.Contains("JoinAsync", names);
        Assert.Contains("GetObservationAsync", names);
        Assert.Contains("GetLeaderboardAsync", names);
        Assert.Contains("ConnectWebSocketAsync", names);

        // And the connection is the only writer of actions.
        var connNames = typeof(WebSocketConnection)
            .GetMethods(BindingFlags.Public | BindingFlags.Instance)
            .Select(m => m.Name)
            .ToList();
        Assert.Contains("SubmitActionAsync", connNames);
    }

    /// <summary>
    /// Minimal mock WebSocket server over raw TCP: completes the client
    /// handshake and then keeps the connection idle without ever answering a
    /// close frame. Raw TCP (not HttpListener) so the teardown assertions do
    /// not depend on the listener's own framing.
    /// </summary>
    private static (string baseUrl, TcpListener listener) StartMockWebSocket()
    {
        var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        int port = ((IPEndPoint)listener.LocalEndpoint).Port;

        _ = Task.Run(async () =>
        {
            try
            {
                using var client = await listener.AcceptTcpClientAsync();
                var stream = client.GetStream();
                var buf = new byte[4096];
                int n = await stream.ReadAsync(buf, 0, buf.Length);
                var request = Encoding.ASCII.GetString(buf, 0, n);

                string? key = null;
                foreach (var line in request.Split("\r\n"))
                {
                    if (line.StartsWith("Sec-WebSocket-Key:", StringComparison.OrdinalIgnoreCase))
                    {
                        key = line.Split(':', 2)[1].Trim();
                        break;
                    }
                }
                if (key == null) return;

                var accept = Convert.ToBase64String(SHA1.HashData(
                    Encoding.ASCII.GetBytes(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")));
                var response =
                    "HTTP/1.1 101 Switching Protocols\r\n" +
                    "Upgrade: websocket\r\n" +
                    "Connection: Upgrade\r\n" +
                    $"Sec-WebSocket-Accept: {accept}\r\n\r\n";
                await stream.WriteAsync(Encoding.ASCII.GetBytes(response));

                // Keep the connection open until the client goes away.
                await Task.Delay(TimeSpan.FromSeconds(30));
            }
            catch
            {
                // Test finished — nothing to serve.
            }
        });

        return ($"http://127.0.0.1:{port}", listener);
    }

    /// <summary>
    /// Mock WebSocket server that serves any number of connections and counts
    /// how many of them the client has actually torn down at the TCP level
    /// (EOF or reset), so tests can observe socket leaks.
    /// </summary>
    private static (string baseUrl, TcpListener listener, Func<int> closedConnections)
        StartMockWebSocketPool()
    {
        var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        int port = ((IPEndPoint)listener.LocalEndpoint).Port;
        int closed = 0;

        _ = Task.Run(async () =>
        {
            try
            {
                while (true)
                {
                    var client = await listener.AcceptTcpClientAsync();
                    _ = Task.Run(async () =>
                    {
                        using (client)
                        {
                            var stream = client.GetStream();
                            var buf = new byte[4096];
                            int n = await stream.ReadAsync(buf, 0, buf.Length);
                            var request = Encoding.ASCII.GetString(buf, 0, n);

                            string? key = null;
                            foreach (var line in request.Split("\r\n"))
                            {
                                if (line.StartsWith("Sec-WebSocket-Key:",
                                        StringComparison.OrdinalIgnoreCase))
                                {
                                    key = line.Split(':', 2)[1].Trim();
                                    break;
                                }
                            }
                            if (key == null) return;

                            var accept = Convert.ToBase64String(SHA1.HashData(
                                Encoding.ASCII.GetBytes(
                                    key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")));
                            var response =
                                "HTTP/1.1 101 Switching Protocols\r\n" +
                                "Upgrade: websocket\r\n" +
                                "Connection: Upgrade\r\n" +
                                $"Sec-WebSocket-Accept: {accept}\r\n\r\n";
                            await stream.WriteAsync(Encoding.ASCII.GetBytes(response));

                            // Read until the client closes the connection.
                            try
                            {
                                while (await stream.ReadAsync(buf, 0, buf.Length) > 0) { }
                            }
                            catch (IOException)
                            {
                                // RST instead of FIN — still a closed socket.
                            }
                            Interlocked.Increment(ref closed);
                        }
                    });
                }
            }
            catch
            {
                // listener.Stop() ends the accept loop.
            }
        });

        return ($"http://127.0.0.1:{port}", listener, () => Volatile.Read(ref closed));
    }
}
