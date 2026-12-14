using System;
using System.Collections.Concurrent;
using System.Collections.Generic;
using System.Diagnostics;
using System.IO;
using System.Net;
using System.Net.Sockets;
using System.Net.WebSockets;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using TerritoryWars.Api;
using TerritoryWars.Game;
using TerritoryWars.Strategy;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// GameLoop against a local mock server (twclients/AGENTS §14). The mock
/// implements the server's push contract (twserver/internal/server/round_manager.go,
/// docs/api-spec.md §11): the WebSocket handshake is followed by CONNECTED +
/// OBSERVATION, and every submitted action is answered by ACTION_ACCEPTED,
/// TURN_RESOLVED and the next OBSERVATION. That is the canonical interaction
/// scheme of §6.1, so these tests pin the same rules as the Go client's
/// internal/game/loop_test.go: the event stream is the state source, ordinary
/// events are not turn signals, the HTTP state slice is the fallback, and the
/// recovery/wait-for-next-game states are shared by every game-over trajectory.
/// </summary>
// Shares the process-wide Logger with LoggerTests: the leaderboard warning
// pin below observes the log file, and a concurrent Logger.Init from
// LoggerTests would swap the writer out from under it.
[Collection("LoggerState")]
public class GameLoopTests
{
    /// <summary>
    /// Mock server with the endpoints the client uses. The WebSocket handler
    /// receives the established socket and the 1-based index of that handshake,
    /// so one test can script game 1 on connection #1 and game 2 on #2.
    /// </summary>
    private sealed class MockServer
    {
        // internal, not private: unlike Java, C# does not let the containing
        // type reach into a nested type's private members, and the mock's
        // plumbing is driven from StartMockServer below. The class itself is
        // private, so nothing of this is visible outside the test class.
        internal readonly HttpListener _listener = new();
        internal readonly ConcurrentQueue<string> _frames = new();
        internal readonly List<string> _httpOrder = new();
        internal int _stateCalls, _joinCalls, _wsHandshakes, _leaderboardHits;

        public string BaseUrl { get; internal set; } = string.Empty;

        public int StateCalls => Volatile.Read(ref _stateCalls);
        public int JoinCalls => Volatile.Read(ref _joinCalls);
        public int WsHandshakes => Volatile.Read(ref _wsHandshakes);
        public int LeaderboardHits => Volatile.Read(ref _leaderboardHits);
        public int Frames => _frames.Count;

        public IReadOnlyList<string> FramePayloads => _frames.ToArray();

        /// <summary>Order in which the client hit the HTTP endpoints.</summary>
        public IReadOnlyList<string> HttpOrder
        {
            get { lock (_httpOrder) return _httpOrder.ToArray(); }
        }

        public void RecordFrame(string payload) => _frames.Enqueue(payload);

        public void RecordHttp(string endpoint)
        {
            lock (_httpOrder) _httpOrder.Add(endpoint);
        }

        public void Stop()
        {
            try { _listener.Stop(); } catch { }
            try { _listener.Close(); } catch { }
        }
    }

    private static MockServer StartMockServer(
        Func<WebSocket, int, Task> wsHandler,
        Func<int, (int status, string body)> state,
        Func<int, (int status, string body)>? join = null,
        string leaderboard = """
            {"status":{"turn":5},
             "leaderboard":[{"player_id":"p01","score":42},{"player_id":"p02","score":30}],
             "results":[]}
            """,
        int? wsRejectStatus = null,
        TimeSpan? stateSlowFirst = null)
    {
        int port;
        var probe = new TcpListener(IPAddress.Loopback, 0);
        probe.Start();
        port = ((IPEndPoint)probe.LocalEndpoint).Port;
        probe.Stop();

        var mock = new MockServer();
        mock.BaseUrl = $"http://127.0.0.1:{port}";
        mock._listener.Prefixes.Add($"http://127.0.0.1:{port}/");
        mock._listener.Start();

        _ = Task.Run(async () =>
        {
            while (mock._listener.IsListening)
            {
                HttpListenerContext ctx;
                try
                {
                    ctx = await mock._listener.GetContextAsync();
                }
                catch
                {
                    return; // listener stopped
                }

                if (ctx.Request.IsWebSocketRequest)
                {
                    int index = Interlocked.Increment(ref mock._wsHandshakes);
                    if (wsRejectStatus != null)
                    {
                        // api-spec §11: after a natural game over the /ws
                        // handshake is refused — the match's event loop is gone.
                        ctx.Response.StatusCode = wsRejectStatus.Value;
                        ctx.Response.Close();
                        continue;
                    }
                    var wsCtx = await ctx.AcceptWebSocketAsync(null);
                    _ = Task.Run(async () =>
                    {
                        try
                        {
                            await wsHandler(wsCtx.WebSocket, index);
                        }
                        catch
                        {
                            // The client tore the socket down: the assertions
                            // are made on the client side, not on the mock.
                        }
                        finally
                        {
                            // A handler that returns means "the server dropped
                            // this connection": without an explicit teardown the
                            // listener keeps the socket open and the client
                            // cannot observe the disconnect it is being tested on.
                            // The close frame is flushed first so events the
                            // handler just sent still reach the client.
                            try
                            {
                                if (wsCtx.WebSocket.State == WebSocketState.Open)
                                {
                                    using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(2));
                                    await wsCtx.WebSocket.CloseOutputAsync(
                                        WebSocketCloseStatus.NormalClosure, "mock done", cts.Token);
                                }
                            }
                            catch { }
                            try { wsCtx.WebSocket.Dispose(); } catch { }
                        }
                    });
                    continue; // upgraded: no plain HTTP response
                }

                // Plain HTTP is served on its own task: a handler that
                // stalls (stateSlowFirst below) must not block the listener
                // for the other endpoints — the client keeps reaching
                // join/leaderboard while the slow call is still in flight,
                // like against a real server.
                _ = Task.Run(async () =>
                {
                    string path = ctx.Request.Url!.AbsolutePath;
                    (int status, string body) response;
                    switch (path)
                    {
                        case "/api/v1/state":
                            mock.RecordHttp("state");
                            int stateCall = Interlocked.Increment(ref mock._stateCalls);
                            if (stateSlowFirst != null && stateCall == 1)
                                await Task.Delay(stateSlowFirst.Value);
                            response = state(stateCall);
                            break;
                        case "/api/v1/join":
                            mock.RecordHttp("join");
                            response = (join ??
                                (_ => (201, """{"player_id":"p01","token":"fresh-token","websocket_url":"/ws"}""")))
                                (Interlocked.Increment(ref mock._joinCalls));
                            break;
                        case "/api/v1/leaderboard":
                            mock.RecordHttp("leaderboard");
                            Interlocked.Increment(ref mock._leaderboardHits);
                            response = (200, leaderboard);
                            break;
                        default:
                            response = (404, """{"error":"not found"}""");
                            break;
                    }

                    try
                    {
                        ctx.Response.StatusCode = response.status;
                        ctx.Response.ContentType = "application/json";
                        var bytes = Encoding.UTF8.GetBytes(response.body);
                        await ctx.Response.OutputStream.WriteAsync(bytes);
                    }
                    catch
                    {
                        // The client gave up on a slow answer (the timeout
                        // pins) — the refusal it observed is the assertion,
                        // the mock must stay alive for the next request.
                    }
                    finally
                    {
                        try { ctx.Response.Close(); } catch { }
                    }
                });
            }
        });

        return mock;
    }

    private static string StateJson(int turn, bool gameOver = false, int score = 10) =>
        $$"""
        {"match_id":"m1","player_id":"p01","turn":{{turn}},"game_over":{{(gameOver ? "true" : "false")}},
         "width":40,"height":40,"energy":5,"score":{{score}},
         "cells":[],"players":[],"available_actions":["pass"]}
        """;

    /// <summary>
    /// The OBSERVATION frame the server puts on the state channel
    /// (round_manager.Connect and the broadcast after TURN_RESOLVED).
    /// </summary>
    private static string ObservationEvent(int turn, bool gameOver = false, int score = 5) =>
        $$$"""
        {"type":"OBSERVATION","turn":{{{turn}}},"observation":{"match_id":"m1","player_id":"p01","turn":{{{turn}}},
         "game_over":{{{(gameOver ? "true" : "false")}}},"width":40,"height":40,"energy":5,"score":{{{score}}},
         "cells":[],"players":[],"available_actions":["pass"]}}
        """;

    private static Task SendEventAsync(WebSocket ws, string json) =>
        ws.SendAsync(Encoding.UTF8.GetBytes(json), WebSocketMessageType.Text, true,
            CancellationToken.None);

    /// <summary>
    /// Reads one client frame; null when the peer is gone.
    /// </summary>
    private static async Task<string?> ReceiveFrameAsync(WebSocket ws)
    {
        var buf = new byte[8192];
        try
        {
            var result = await ws.ReceiveAsync(buf, CancellationToken.None);
            if (result.MessageType == WebSocketMessageType.Close)
                return null;
            return Encoding.UTF8.GetString(buf, 0, result.Count);
        }
        catch (Exception)
        {
            return null;
        }
    }

    /// <summary>
    /// The server's push contract on one connection: CONNECTED + OBSERVATION
    /// right after the handshake, then ACTION_ACCEPTED + TURN_RESOLVED +
    /// OBSERVATION for every submitted action.
    /// </summary>
    private static async Task ServeGameChannel(MockServer mock, WebSocket ws, int turn,
        bool resolveTurns = true)
    {
        await SendEventAsync(ws, """{"type":"CONNECTED","message":"connected"}""");
        await SendEventAsync(ws, ObservationEvent(turn, false, 5));

        while (true)
        {
            var payload = await ReceiveFrameAsync(ws);
            if (payload == null)
                return;
            mock.RecordFrame(payload);
            if (!resolveTurns)
                continue;

            await SendEventAsync(ws, $$"""{"type":"ACTION_ACCEPTED","turn":{{turn}}}""");
            await SendEventAsync(ws, $$"""{"type":"TURN_RESOLVED","turn":{{turn}},"results":[]}""");
            turn++;
            await SendEventAsync(ws, ObservationEvent(turn, false, 5));
        }
    }

    /// <summary>
    /// Strategy stub that records the turn of every observation it was asked
    /// about, so a test can prove which state the decision was made from.
    /// </summary>
    private sealed class RecordingStrategy : IGameStrategy
    {
        private readonly List<int> _turns = new();

        public TerritoryWars.Models.Action Decide(TerritoryWars.Models.Observation observation)
        {
            lock (_turns) _turns.Add(observation.Turn);
            return new TerritoryWars.Models.Action { Type = "pass" };
        }

        public int[] Turns
        {
            get { lock (_turns) return _turns.ToArray(); }
        }
    }

    /// <summary>
    /// Strategy stub that fails on every turn — models the loop body breaking
    /// while the connection itself stays healthy.
    /// </summary>
    private sealed class ThrowingStrategy : IGameStrategy
    {
        public TerritoryWars.Models.Action Decide(TerritoryWars.Models.Observation observation)
            => throw new InvalidOperationException("strategy failure");
    }

    /// <summary>
    /// Strategy stub that always passes — the action type the old loop never
    /// submitted over the WebSocket.
    /// </summary>
    private sealed class PassStrategy : IGameStrategy
    {
        public TerritoryWars.Models.Action Decide(TerritoryWars.Models.Observation observation)
            => new() { Type = "pass" };
    }

    /// <summary>
    /// Repeated non-WebSocket errors must stay bounded by
    /// maxRetries — the client must never retry forever. The mock refuses the
    /// /ws handshake and answers the state check with 401 (the shape after
    /// StopGame invalidated all tokens) and join with 500 (transient).
    /// </summary>
    [Fact]
    public async Task RunAsync_TerminatesAfterMaxReconnects_OnHttp401()
    {
        var mock = StartMockServer(
            (ws, _) => Task.CompletedTask,
            _ => (401, """{"error":"invalid or missing token"}"""),
            _ => (500, """{"error":"internal mock failure"}"""),
            wsRejectStatus: 401);
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "stale-token", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(60));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(45)));

            Assert.True(run.IsCompleted,
                "game loop never terminated on repeated HTTP 401 errors");
            Assert.False(run.IsFaulted); // graceful stop, no escaped exception
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// Parity pin: the Go client (loop.go reconnectDelay) and the
    /// Python client (game_loop.py RECONNECT_DELAY_SECONDS) use the same 2 s
    /// backoff. With max_retries=10 every client then exits ~20 s after the
    /// server disappears; the old 5 s C# delay kept the clients alive ~50 s and
    /// they re-registered into the NEXT server run while Go/Python were already
    /// dead.
    /// </summary>
    [Fact]
    public void DefaultReconnectDelay_IsTwoSeconds_ParityWithGoAndPython()
    {
        Assert.Equal(TimeSpan.FromSeconds(2), GameLoop.DefaultReconnectDelay);
    }

    /// <summary>
    /// Behavioural check: the delay must actually be applied between
    /// failed reconnect attempts. Against the dead mock (join 500 → non-fatal,
    /// state 401) maxRetries=3 produces exactly two backoff sleeps: ~4 s with
    /// the 2 s parity value, ~10 s with the old 5 s one.
    /// </summary>
    [Fact]
    public async Task RunAsync_AppliesTwoSecondBackoff_BetweenFailedAttempts()
    {
        var mock = StartMockServer(
            (ws, _) => Task.CompletedTask,
            _ => (401, """{"error":"invalid or missing token"}"""),
            _ => (500, """{"error":"internal mock failure"}"""),
            wsRejectStatus: 401);
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "stale-token", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(60));

            var sw = Stopwatch.StartNew();
            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(30)));
            sw.Stop();

            Assert.True(run.IsCompleted, "game loop never terminated on the dead mock");
            Assert.False(run.IsFaulted);
            Assert.True(sw.Elapsed >= TimeSpan.FromSeconds(3),
                "reconnect retries ran without the backoff delay");
            Assert.True(sw.Elapsed < TimeSpan.FromSeconds(8),
                $"reconnect backoff took {sw.Elapsed.TotalSeconds:F1}s — longer than the 2s parity value");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// The backoff must be charged for EVERY failed recovery
    /// attempt, not only for a failed re-join. Mock: the state channel works
    /// and the state endpoint serves a valid live observation — the recovery
    /// branch completes every time. What keeps failing is the loop body itself,
    /// so the old code ran attempt after attempt with no pause at all and burned
    /// max_reconnects in milliseconds instead of ~20 s (§13.1.5).
    /// </summary>
    [Fact]
    public async Task RunAsync_AppliesBackoff_WhenRecoverySucceedsButTheLoopKeepsFailing()
    {
        MockServer mock = null!;
        mock = StartMockServer(
            (ws, _) => ServeGameChannel(mock, ws, 1),
            _ => (200, StateJson(1)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "some-token", 5, "TestBot");
            var loop = new GameLoop(api, new ThrowingStrategy(), maxRetries: 3,
                eventTimeout: TimeSpan.FromMilliseconds(200));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(60));

            var sw = Stopwatch.StartNew();
            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(30)));
            sw.Stop();

            Assert.True(run.IsCompleted,
                "game loop never terminated on the always-failing loop body");
            Assert.False(run.IsFaulted); // graceful stop via max reconnects

            // The recovery branch really ran repeatedly: every failed attempt
            // re-dialled the state channel.
            Assert.True(mock.WsHandshakes >= 2,
                $"only {mock.WsHandshakes} WebSocket handshakes — the recovery branch never ran");

            // maxRetries=3 → two backoff sleeps ≈ 4 s. The old code paid no
            // delay on this path and stopped within milliseconds.
            Assert.True(sw.Elapsed >= TimeSpan.FromSeconds(3),
                $"recovery attempts ran without the backoff delay: {sw.Elapsed.TotalSeconds:F1}s");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// The first rule of the canonical scheme (§6.1) and: the
    /// WebSocket event stream is the state source and every turn's action —
    /// including pass — goes back over that same connection. The mock answers
    /// the state endpoint with a turn the event stream never mentions; if the
    /// loop read it, the state counter would be non-zero and the decisions would
    /// be made from turn 99.
    /// </summary>
    [Fact]
    public async Task RunAsync_StateChannelIsWebSocketOnly()
    {
        MockServer mock = null!;
        mock = StartMockServer(
            (ws, _) => ServeGameChannel(mock, ws, 0),
            _ => (200, StateJson(99, score: 999)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var strategy = new RecordingStrategy();
            var loop = new GameLoop(api, strategy, maxRetries: 10,
                eventTimeout: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(2));

            await loop.RunAsync(cts.Token); // ends via cancellation

            Assert.True(mock.Frames >= 3,
                $"actions submitted = {mock.Frames}, want ≥3 turns played from WS events");
            Assert.Equal(0, mock.StateCalls);
            // HTTP is not polled per turn: the state channel is the state source.
            Assert.DoesNotContain("state", mock.HttpOrder);

            var turns = strategy.Turns;
            Assert.True(turns.Length >= 4,
                $"decisions made from turns [{string.Join(",", turns)}], want at least 0,1,2,3");
            for (int i = 0; i < 4; i++)
                Assert.Equal(i, turns[i]);

            // pass is submitted like any other action: the old code
            // skipped the send, so every pass turn resolved only on the server's
            // TurnDelay timeout.
            Assert.Contains("\"type\":\"pass\"", mock.FramePayloads[0]);
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// The second rule of §6.1: ACTION_ACCEPTED, TURN_RESOLVED, ERROR and
    /// STILL_ALIVE are ordinary events, not turn signals. The mock pushes them
    /// with a turn ahead of the last OBSERVATION; the loop must neither play
    /// that turn nor treat the wait as over, and it must not submit a second
    /// action for the turn it already submitted.
    /// </summary>
    [Fact]
    public async Task RunAsync_NonObservationEventsDoNotAdvanceTurn()
    {
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            await SendEventAsync(ws, ObservationEvent(0));
            var first = await ReceiveFrameAsync(ws);
            if (first != null)
                mock.RecordFrame(first);

            // Everything a resolved turn produces EXCEPT the new OBSERVATION:
            // the turn number moves, the state does not.
            await SendEventAsync(ws, """{"type":"ACTION_ACCEPTED","turn":0}""");
            await SendEventAsync(ws, """{"type":"TURN_RESOLVED","turn":0,"results":[]}""");
            await SendEventAsync(ws, """{"type":"ERROR","turn":1,"message":"stale turn"}""");
            await SendEventAsync(ws, """{"type":"STILL_ALIVE","turn":1}""");

            string? frame;
            while ((frame = await ReceiveFrameAsync(ws)) != null)
                mock.RecordFrame(frame);
        }, _ => (200, StateJson(0)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 10,
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(1.5));

            await loop.RunAsync(cts.Token); // ends via cancellation

            Assert.Equal(1, mock.Frames);
            // Ordinary events are not a connection problem either: no reconnect
            // churn, no consumed budget.
            Assert.Equal(1, mock.WsHandshakes);
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// The fallback of §6.1: when the event stream says nothing for the event
    /// budget, exactly one HTTP state slice is taken, and when that slice is
    /// newer the loop plays the turn it reports.
    /// </summary>
    [Fact]
    public async Task RunAsync_SilentEventStream_TakesOneHttpSliceAndPlaysThatTurn()
    {
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            // Upgrade, then total silence: no CONNECTED, no OBSERVATION.
            string? frame;
            while ((frame = await ReceiveFrameAsync(ws)) != null)
                mock.RecordFrame(frame);
        }, _ => (200, StateJson(7, score: 12)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var strategy = new RecordingStrategy();
            var loop = new GameLoop(api, strategy, maxRetries: 10,
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(1));

            await loop.RunAsync(cts.Token); // ends via cancellation

            Assert.True(mock.Frames >= 1,
                "the loop never played although the HTTP slice reported a newer turn");
            Assert.Equal(7, strategy.Turns[0]);
            Assert.Equal(1, mock.WsHandshakes); // the slice is not a reconnect
            // One slice per expired budget, not a polling loop (§6.1).
            Assert.True(mock.StateCalls <= 12,
                $"state reads = {mock.StateCalls}: the slice became a polling loop");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// The client-side half of the keepalive parity check. Measured against a real server
    /// behind a one-way black hole (netns + DROP on the server→client
    /// direction), the pre-refactoring HTTP-polling loop logged
    /// "failed to get observation during polling" 17 times, never reconnected
    /// and stayed a zombie forever, because a failing poll was only logged. In
    /// the canonical scheme a silent event stream plus a failing state slice
    /// means the peer is gone: the loop must reconnect.
    /// </summary>
    [Fact]
    public async Task RunAsync_SilentEventStreamWithFailingSlice_Reconnects()
    {
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            // Half-open: the socket accepts writes but nothing comes back.
            while (await ReceiveFrameAsync(ws) != null) { }
        }, _ => (401, """{"error":"invalid or missing token"}"""));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 10,
                reconnectDelay: TimeSpan.FromMilliseconds(100),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(3));

            await loop.RunAsync(cts.Token); // ends via cancellation

            Assert.True(mock.WsHandshakes >= 2,
                $"WebSocket connections = {mock.WsHandshakes}, want ≥2: a silent stream plus a "
                + "failing slice must be treated as a lost connection");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// A paused game (or a long pre-start wait) does not advance the
    /// turn and the server only sends STILL_ALIVE. Treating that as fatal
    /// dropped a healthy WebSocket and reconnected in a churn loop. The client
    /// keeps waiting on the same connection; only cancellation ends the run.
    /// </summary>
    [Fact]
    public async Task RunAsync_EventBudgetExpiry_DoesNotReconnectAPausedMatch()
    {
        MockServer mock = null!;
        mock = StartMockServer(
            (ws, _) => ServeGameChannel(mock, ws, 0, resolveTurns: false),
            _ => (200, StateJson(0)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 10,
                eventTimeout: TimeSpan.FromMilliseconds(200));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            var run = loop.RunAsync(cts.Token);
            await Task.Delay(TimeSpan.FromSeconds(1));

            Assert.Equal(1, mock.WsHandshakes);
            // One action for the one turn the channel reported; the wait that
            // follows must not re-submit it.
            Assert.Equal(1, mock.Frames);
            Assert.False(run.IsCompleted); // still waiting on the same connection

            cts.Cancel();
            await run;
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// What the event budget measures is the silence of the stream, not the
    /// length of the wait: every event restarts it, a STILL_ALIVE heartbeat
    /// included. The mock keeps the match on turn 0 and heartbeats every 20 ms,
    /// so the stream never goes silent for eventTimeout and the loop must not
    /// read HTTP state at all — a state slice every eventTimeout while the
    /// server heartbeats is the timer polling §6.1 forbids. Parity pin with the
    /// Go TestEventBudgetRestartsOnEveryEvent.
    /// </summary>
    [Fact]
    public async Task RunAsync_EventBudgetRestartsOnEveryEvent()
    {
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            await SendEventAsync(ws, ObservationEvent(0));
            var heartbeat = Task.Run(async () =>
            {
                // The server broadcasts STILL_ALIVE every 3 s during a match and
                // while waiting to start (round_manager); 20 ms makes the pause
                // outlast several event budgets inside one test.
                using var until = new CancellationTokenSource(TimeSpan.FromSeconds(2));
                while (!until.IsCancellationRequested)
                {
                    try
                    {
                        await Task.Delay(20, until.Token);
                        await SendEventAsync(ws, """{"type":"STILL_ALIVE","message":"server alive"}""");
                    }
                    catch
                    {
                        return; // the client tore the socket down
                    }
                }
            });
            while (await ReceiveFrameAsync(ws) is string frame)
                mock.RecordFrame(frame);
            await heartbeat;
        }, _ => (200, StateJson(0)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 10,
                eventTimeout: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(1.2));

            await loop.RunAsync(cts.Token); // ends via cancellation

            Assert.Equal(0, mock.StateCalls);
            Assert.Equal(1, mock.WsHandshakes);
            Assert.True(mock.Frames >= 1,
                "the one turn the stream reported was never played");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// GAME_OVER on the state channel carries no payload
    /// (round_manager.broadcastGameOver sends only a message), so the result the
    /// client reports has to be read over HTTP — the one place where the state
    /// slice belongs to the normal path rather than to a fallback.
    /// The old C# code let GAME_OVER fall into the response-queue default and
    /// waited out the full 10 s deadline before noticing.
    /// </summary>
    [Fact]
    public async Task RunAsync_GameOverEvent_ReadsFinalSnapshotOverHttp()
    {
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            await SendEventAsync(ws, ObservationEvent(11, score: 70));
            await SendEventAsync(ws, """{"type":"GAME_OVER","message":"game has ended"}""");
            while (await ReceiveFrameAsync(ws) != null) { }
        }, _ => (200, StateJson(12, gameOver: true, score: 77)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(200),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(4));

            var run = loop.RunAsync(cts.Token);
            // The final report must appear at once, not after an event budget.
            var deadline = DateTime.UtcNow.AddSeconds(2);
            while (mock.LeaderboardHits == 0 && DateTime.UtcNow < deadline)
                await Task.Delay(50);

            Assert.True(mock.LeaderboardHits >= 1,
                "the final report never ran after the GAME_OVER event");

            // The final snapshot is the HTTP read that precedes the report.
            var order = mock.HttpOrder;
            Assert.True(order.Count >= 2, $"HTTP reads after GAME_OVER: [{string.Join(",", order)}]");
            Assert.Equal("state", order[0]);
            Assert.Equal("leaderboard", order[1]);

            // §13.4: game over is not the end of the client — it keeps polling
            // for the reset while the server answers, budget untouched.
            Assert.False(run.IsCompleted);
            deadline = DateTime.UtcNow.AddSeconds(2);
            while (mock.StateCalls < 3 && DateTime.UtcNow < deadline)
                await Task.Delay(50);
            Assert.True(mock.StateCalls >= 3,
                $"only {mock.StateCalls} state reads — the wait-for-next-game phase never ran (§13.4)");

            cts.Cancel();
            await run;
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// GAME_OVER arrives before any observation did and the final HTTP
    /// snapshot cannot be read — the (null, true) pair from the GAME_OVER
    /// branch. The match still ended: Go synthesizes
    /// models.Observation{GameOver: true} and Python Observation.final_snapshot()
    /// to print the final report; skipping the report here let the client
    /// slip into the wait-for-next-game state without ever announcing the
    /// end of the match or the leaderboard (§6.1 p.7).
    /// </summary>
    [Fact]
    public async Task RunAsync_GameOverWithoutAnySnapshot_StillReportsGameOver()
    {
        var dir = Path.Combine(Path.GetTempPath(), "tw-gameover-nosnapshot", Guid.NewGuid().ToString("N"));
        var logFile = Path.Combine(dir, "loop.log");
        TerritoryWars.Logger.Init(logFile);
        MockServer mock = null!;
        mock = StartMockServer(
            async (ws, _) =>
            {
                await SendEventAsync(ws, """{"type":"GAME_OVER","message":"game has ended"}""");
                while (await ReceiveFrameAsync(ws) != null) { }
            },
            stateCall => stateCall == 1
                ? (500, """{"error":"state unavailable"}""")
                : (200, StateJson(12, gameOver: true, score: 77)));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(200),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(4));

            var run = loop.RunAsync(cts.Token);

            // The final report runs even without a snapshot — the leaderboard
            // fetch is part of it, and on the old code it never happened.
            var deadline = DateTime.UtcNow.AddSeconds(2);
            while (mock.LeaderboardHits == 0 && DateTime.UtcNow < deadline)
                await Task.Delay(50);
            Assert.True(mock.LeaderboardHits >= 1,
                "the final report was skipped when GAME_OVER arrived without any snapshot");

            // The failed snapshot read is itself reported, and the end of the
            // match is announced from the synthesized observation.
            string logged = string.Empty;
            deadline = DateTime.UtcNow.AddSeconds(2);
            while ((!logged.Contains("Final state unavailable") || !logged.Contains("Game over!"))
                   && DateTime.UtcNow < deadline)
            {
                try
                {
                    if (File.Exists(logFile))
                        logged = File.ReadAllText(logFile);
                }
                catch (IOException)
                {
                    // The writer holds the file for this instant; retry.
                }
                await Task.Delay(50);
            }
            Assert.Contains("Final state unavailable", logged);
            Assert.Contains("Game over!", logged);

            // §13.4: the report is not a stop — the loop keeps polling for the reset.
            Assert.False(run.IsCompleted);
            deadline = DateTime.UtcNow.AddSeconds(2);
            while (mock.StateCalls < 3 && DateTime.UtcNow < deadline)
                await Task.Delay(50);
            Assert.True(mock.StateCalls >= 3,
                $"only {mock.StateCalls} state reads — the wait-for-next-game phase never ran (§13.4)");

            cts.Cancel();
            await run;
        }
        finally
        {
            mock.Stop();
            TerritoryWars.Logger.Dispose();
            try { Directory.Delete(dir, true); } catch (IOException) { }
        }
    }

    // Mirror of Go's TestPrintFinalStateLeaderboardWithoutList: when the
    // leaderboard fetch succeeds but the payload has no usable list — the
    // "leaderboard" key is missing or holds something other than an array —
    // the client must warn instead of going silent, and the loop must still
    // settle into the wait-for-next-game state. The warning is observed
    // through the Logger's file sink: capturing the console would race the
    // other test classes.
    [Theory]
    [InlineData("""{"status":{"turn":5}}""")]
    [InlineData("""{"status":{"turn":5},"leaderboard":"oops"}""")]
    public async Task PrintFinalLeaderboard_ResponseWithoutList_WarnsAndKeepsWaiting(string leaderboard)
    {
        var dir = Path.Combine(Path.GetTempPath(), "tw-leaderboard-pin", Guid.NewGuid().ToString("N"));
        var logFile = Path.Combine(dir, "loop.log");
        TerritoryWars.Logger.Init(logFile);
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            await SendEventAsync(ws, ObservationEvent(11, score: 70));
            await SendEventAsync(ws, """{"type":"GAME_OVER","message":"game has ended"}""");
            while (await ReceiveFrameAsync(ws) != null) { }
        }, _ => (200, StateJson(12, gameOver: true, score: 77)), leaderboard: leaderboard);
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(200),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(4));

            var run = loop.RunAsync(cts.Token);
            var deadline = DateTime.UtcNow.AddSeconds(2);
            while (mock.LeaderboardHits == 0 && DateTime.UtcNow < deadline)
                await Task.Delay(50);
            Assert.True(mock.LeaderboardHits >= 1, "the final report never ran");

            string logged = string.Empty;
            deadline = DateTime.UtcNow.AddSeconds(2);
            while (!logged.Contains("Leaderboard response has no list") && DateTime.UtcNow < deadline)
            {
                try
                {
                    if (File.Exists(logFile))
                        logged = File.ReadAllText(logFile);
                }
                catch (IOException)
                {
                    // The writer holds the file for this instant; retry.
                }
                await Task.Delay(50);
            }
            Assert.Contains("Leaderboard response has no list", logged);

            // The warning is not a stop: the loop keeps polling for the reset.
            Assert.False(run.IsCompleted);
            deadline = DateTime.UtcNow.AddSeconds(2);
            while (mock.StateCalls < 3 && DateTime.UtcNow < deadline)
                await Task.Delay(50);
            Assert.True(mock.StateCalls >= 3,
                $"only {mock.StateCalls} state reads — the wait-for-next-game phase never ran (§13.4)");

            cts.Cancel();
            await run;
        }
        finally
        {
            mock.Stop();
            TerritoryWars.Logger.Dispose();
            try { Directory.Delete(dir, true); } catch (IOException) { }
        }
    }

    // Mirror of the Go/Python malformed-entry pins: the fetch succeeds but a
    // list entry is not an object, player_id is not a string, or score is not
    // a number. TryGetProperty throws on a non-object entry and GetString on
    // a non-string id, and the outer catch turned that DATA problem into a
    // truncated table plus a false "Could not fetch leaderboard". The reader
    // must skip what it cannot use and keep numbering like Go's i+1 and
    // Python's enumerate (skipped entries included).
    [Theory]
    [InlineData("""{"leaderboard":["oops",{"player_id":"p01","score":42}]}""",
        "2. p01: score=42")]
    [InlineData("""{"leaderboard":[{"player_id":7,"score":"x"}]}""",
        "1. 7: score=0")]
    public async Task PrintFinalLeaderboard_MalformedEntries_TableContinues(string leaderboard, string expectedLine)
    {
        var dir = Path.Combine(Path.GetTempPath(), "tw-leaderboard-malformed", Guid.NewGuid().ToString("N"));
        var logFile = Path.Combine(dir, "loop.log");
        TerritoryWars.Logger.Init(logFile);
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            await SendEventAsync(ws, ObservationEvent(11, score: 70));
            await SendEventAsync(ws, """{"type":"GAME_OVER","message":"game has ended"}""");
            while (await ReceiveFrameAsync(ws) != null) { }
        }, _ => (200, StateJson(12, gameOver: true, score: 77)), leaderboard: leaderboard);
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(200),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(4));

            var run = loop.RunAsync(cts.Token);
            string logged = string.Empty;
            var deadline = DateTime.UtcNow.AddSeconds(3);
            while (!logged.Contains(expectedLine) && DateTime.UtcNow < deadline)
            {
                try
                {
                    if (File.Exists(logFile))
                        logged = File.ReadAllText(logFile);
                }
                catch (IOException)
                {
                    // The writer holds the file for this instant; retry.
                }
                await Task.Delay(50);
            }
            Assert.Contains(expectedLine, logged);
            Assert.DoesNotContain("Could not fetch leaderboard", logged);

            cts.Cancel();
            await run;
        }
        finally
        {
            mock.Stop();
            TerritoryWars.Logger.Dispose();
            try { Directory.Delete(dir, true); } catch (IOException) { }
        }
    }

    /// <summary>
    /// §13.4: a game over must NOT end the client. The primary
    /// trajectory: GAME_OVER on the state channel, then StopGame invalidates
    /// the tokens (state 401), so the client re-joins per §13.2 and plays the
    /// next match on a fresh state channel. The old code broke the loop on the
    /// game-over verdict, so cross-game survival happened only by accident.
    /// </summary>
    [Fact]
    public async Task RunAsync_SurvivesWebSocketGameOver_RejoinsAndPlaysTheNextGame()
    {
        int over = 0, rejoined = 0, stateReads = 0;
        MockServer mock = null!;
        mock = StartMockServer(async (ws, index) =>
        {
            if (index == 1)
            {
                // Game 1: state on the channel, the submitted action, then
                // GAME_OVER and the socket drops.
                await SendEventAsync(ws, ObservationEvent(0, score: 9));
                var frame = await ReceiveFrameAsync(ws);
                if (frame == null)
                    return;
                mock.RecordFrame(frame);
                await SendEventAsync(ws, """{"type":"GAME_OVER","message":"game has ended"}""");
                Volatile.Write(ref over, 1);
                return;
            }
            // Game 2: the state channel keeps working, so the loop plays.
            await ServeGameChannel(mock, ws, 0);
        },
        _ =>
        {
            if (Volatile.Read(ref over) == 0)
                return (200, StateJson(0, score: 9));
            // The match ended naturally: the token is still alive, so the
            // client's final-snapshot read succeeds (twserver/AGENTS §15).
            if (Interlocked.Increment(ref stateReads) == 1)
                return (200, StateJson(0, gameOver: true, score: 9));
            if (Volatile.Read(ref rejoined) == 0)
                // Now the operator pressed StopGame: all tokens invalidated.
                return (401, """{"error":"invalid or missing token"}""");
            // Engine reset, next game waiting to start.
            return (200, StateJson(0));
        },
        _ =>
        {
            Volatile.Write(ref rejoined, 1);
            return (201, """{"player_id":"p01","token":"fresh-token","websocket_url":"/ws"}""");
        });
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 5,
                reconnectDelay: TimeSpan.FromMilliseconds(100),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(3));

            await loop.RunAsync(cts.Token); // cancelled while playing game 2

            Assert.True(mock.JoinCalls >= 1, "client never re-joined after the game over (§13.4)");
            Assert.True(mock.Frames >= 2,
                $"client submitted {mock.Frames} actions — it never played the second game (§13.4)");
            Assert.True(mock.WsHandshakes >= 2,
                "the second game was never given a state channel (§6.1)");
            // The wait-for-next-game phase ran: the state is checked with the
            // old token before the re-join (§13.2), so the mock saw the 401
            // twice — once for the final snapshot, once as the wait poll.
            Assert.True(mock.StateCalls >= 2,
                $"only {mock.StateCalls} state reads — the wait-for-next-game phase never ran");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// §13.2: during a match the server keeps a disconnected
    /// player registered with its token alive, so the recovery must re-dial
    /// with the SAME token. An unconditional re-join answers
    /// "player name ... already registered" — fatal by §13.2 — and kills the
    /// client after one recoverable disconnect. The mock makes join fatal on
    /// purpose: reaching it at all fails this test.
    /// </summary>
    [Fact]
    public async Task RunAsync_ReconnectWithValidToken_DoesNotRejoin()
    {
        MockServer mock = null!;
        mock = StartMockServer(async (ws, index) =>
        {
            if (index == 1)
            {
                // The socket drops right after the first state — the shape of a
                // recoverable disconnect.
                await SendEventAsync(ws, ObservationEvent(0));
                return;
            }
            await ServeGameChannel(mock, ws, 0);
        },
        _ => (200, StateJson(0)),
        _ => (409, """{"error":"player name \"TestBot\" already registered as p01"}"""));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 5,
                reconnectDelay: TimeSpan.FromMilliseconds(100),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(2));

            var run = loop.RunAsync(cts.Token);
            var finished = await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(4)));
            Assert.True(ReferenceEquals(finished, run), "run did not finish on cancellation");
            await run;

            Assert.Equal(0, mock.JoinCalls);
            Assert.True(mock.WsHandshakes >= 2,
                $"only {mock.WsHandshakes} handshakes — the dropped socket was never re-dialled");
            Assert.True(mock.Frames >= 1,
                "the client did not keep playing on the second connection");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// §13.2/§13.4: the recovery path must run the HTTP state
    /// check BEFORE re-joining. After a natural game over the server keeps the
    /// token valid, refuses the /ws handshake (api-spec §11) and answers join
    /// with the fatal "game already started" until the operator stops the match
    /// (twserver/AGENTS §15). The old recovery went straight from a failed dial
    /// to JoinAsync, hit that fatal verdict and exited — a client whose socket
    /// died at the end of a match died with it instead of entering the
    /// wait-for-next-game state the explicit game-over branch reaches.
    /// </summary>
    [Fact]
    public async Task RunAsync_GameOverFoundDuringRecovery_WaitsForNextGameWithoutRejoin()
    {
        int stateCalls = 0;
        var mock = StartMockServer(
            (ws, _) => Task.CompletedTask,
            _ =>
            {
                if (Interlocked.Increment(ref stateCalls) == 1)
                    // The match was still running when the loop started; it
                    // ends while the socket is down.
                    return (200, StateJson(1));
                // Natural game over: the token is still valid, the operator has
                // not stopped the match yet.
                return (200, StateJson(5, gameOver: true, score: 42));
            },
            _ => (409, """{"error":"game already started — new players can join only before the start"}"""),
            wsRejectStatus: 409);
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(100),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(3)));

            Assert.False(run.IsCompleted,
                "client exited after the rejected handshake instead of waiting for the next game (§13.4)");
            Assert.Equal(0, mock.JoinCalls);
            Assert.True(mock.StateCalls >= 3,
                $"only {mock.StateCalls} state reads — the wait-for-next-game phase never ran");
            Assert.True(mock.LeaderboardHits >= 1,
                "the final leaderboard was not printed on this game-over path (parity with Go and Python)");

            cts.Cancel();
            await run;
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// §13.2: a fatal join verdict inside the match (the state
    /// check says the token is gone, the re-join is refused with the server's
    /// "already registered" verdict) ends the loop with the Fatal outcome,
    /// which Program.cs turns into exit code 1 — the same verdict the Go and
    /// Python clients report. Retrying it would repeat a verdict the server
    /// will not lift.
    /// </summary>
    [Fact]
    public async Task RunAsync_FatalJoinVerdict_ReportsFatalOutcome()
    {
        var mock = StartMockServer(
            (ws, _) => Task.CompletedTask,
            _ => (401, """{"error":"invalid or missing token"}"""),
            _ => (409, """{"error":"player name \"TestBot\" already registered as p1"}"""),
            wsRejectStatus: 401);
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "stale-token", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 5,
                reconnectDelay: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            var outcome = await loop.RunAsync(cts.Token);

            Assert.Equal(GameLoop.GameOutcome.Fatal, outcome);
            Assert.Equal(1, mock.JoinCalls); // no retries after the verdict (§13.2)
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// §13.1.5 +: exhausting the reconnect budget is the designed
    /// stop, not a failure — the outcome stays Stop and the process exits 0 in
    /// all three clients.
    /// </summary>
    [Fact]
    public async Task RunAsync_ExhaustedReconnectBudget_ReportsStopOutcome()
    {
        var mock = StartMockServer(
            (ws, _) => Task.CompletedTask,
            _ => (401, """{"error":"invalid or missing token"}"""),
            _ => (500, """{"error":"internal mock failure"}"""),
            wsRejectStatus: 401);
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "stale-token", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(30));

            var outcome = await loop.RunAsync(cts.Token);

            Assert.Equal(GameLoop.GameOutcome.Stop, outcome);
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// §13.4/§13.2: while waiting for the next game, a fatal join rejection
    /// ("game already started") must stop the client gracefully instead of
    /// retrying.
    /// </summary>
    [Fact]
    public async Task RunAsync_StopsOnFatalJoin_WhileWaitingForNextGame()
    {
        int over = 0;
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            await SendEventAsync(ws, ObservationEvent(5, score: 42));
            await SendEventAsync(ws, """{"type":"GAME_OVER","message":"game has ended"}""");
            Volatile.Write(ref over, 1);
            while (await ReceiveFrameAsync(ws) != null) { }
        },
        _ => Volatile.Read(ref over) == 0
            ? (200, StateJson(5, score: 42))
            // StopGame invalidated the tokens: the wait-for-next-game phase
            // re-joins per §13.2 and the server answers with the fatal verdict.
            : (401, """{"error":"invalid or missing token"}"""),
        _ => (409, """{"error":"game already started — new players can join only before the start"}"""));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 5,
                reconnectDelay: TimeSpan.FromMilliseconds(100),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(5)));

            Assert.True(run.IsCompleted,
                "client kept waiting despite the fatal join rejection (§13.2)");
            Assert.False(run.IsFaulted);
            Assert.Equal(GameLoop.GameOutcome.Fatal, await run); // exit code 1
            Assert.Equal(1, mock.JoinCalls);
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// §13.1.5/§13.4: waiting for the next game is unbounded while the server
    /// is up, but a server PROCESS that disappears must still stop the client
    /// within max_retries failed attempts (≈20 s with the 2 s backoff) — no
    /// client may outlive the server run it joined.
    /// </summary>
    [Fact]
    public async Task RunAsync_StopsAtMaxReconnects_WhileWaitingForNextGame()
    {
        int over = 0;
        MockServer mock = null!;
        mock = StartMockServer(async (ws, _) =>
        {
            await SendEventAsync(ws, ObservationEvent(5, score: 42));
            await SendEventAsync(ws, """{"type":"GAME_OVER","message":"game has ended"}""");
            Volatile.Write(ref over, 1);
            while (await ReceiveFrameAsync(ws) != null) { }
        },
        _ => Volatile.Read(ref over) == 0
            ? (200, StateJson(5, score: 42))
            : (401, """{"error":"invalid or missing token"}"""),
        _ => (500, """{"error":"internal mock failure"}"""));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(100),
                eventTimeout: TimeSpan.FromMilliseconds(150));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(20));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(10)));

            Assert.True(run.IsCompleted,
                "client kept re-joining despite the exhausted reconnect budget (§13.1.5)");
            Assert.False(run.IsFaulted);
            Assert.Equal(GameLoop.GameOutcome.Stop, await run); // clean stop, exit 0
            Assert.Equal(3, mock.JoinCalls);
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// An HttpClient timeout surfaces as TaskCanceledException, which derives
    /// from OperationCanceledException — and every wait site in GameLoop
    /// reads OCE as «the user stopped the client». So a /api/v1/state that
    /// answered slower than http_timeout ended the whole client with a clean
    /// Stop (exit 0) in the middle of a match: no reconnect budget, no
    /// re-join, no second chance, while Go and Python keep playing in the
    /// same scenario. The API layer now converts the timeout to
    /// TimeoutException (the form the WS-handshake deadline already used,
    /// AGENTS §13.1.8), so the failed slice goes through the §13.2 recovery.
    /// </summary>
    [Fact]
    public async Task RunAsync_StateSliceTimeout_GoesThroughRecoveryNotStop()
    {
        MockServer mock = null!;
        mock = StartMockServer(
            (ws, index) => index == 1
                // The state channel looks alive but delivers nothing — the
                // half-open connection the HTTP slice fallback exists for.
                ? Task.Delay(TimeSpan.FromSeconds(30))
                // The recovered connection behaves: turn 2 is served and
                // every action is resolved.
                : ServeGameChannel(mock, ws, 2),
            _ => (200, StateJson(2)),
            stateSlowFirst: TimeSpan.FromSeconds(3));
        try
        {
            // http_timeout = 1 s: the 3 s state answer is a timeout, not a
            // shutdown. The event budget is small so the slice is taken soon.
            using var api = new GameApiClient(mock.BaseUrl, "tok", 1, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                eventTimeout: TimeSpan.FromMilliseconds(200));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(15));

            var outcome = await loop.RunAsync(cts.Token); // ends via cancellation

            Assert.Equal(GameLoop.GameOutcome.Stop, outcome); // the cancel, not the budget
            // The timeout was a connection failure: the recovery re-dialled
            // the state channel instead of ending the client.
            Assert.True(mock.WsHandshakes >= 2,
                $"only {mock.WsHandshakes} handshakes — the slice timeout stopped the client instead of recovering");
            Assert.True(mock.Frames >= 1,
                "no action was ever submitted — the client died on the first slow state answer");
        }
        finally
        {
            mock.Stop();
        }
    }

    /// <summary>
    /// The same timeout on the wait-for-next-game state poll (§13.4): before
    /// the fix the OCE read as a clean shutdown and the client exited 0 while
    /// the server was merely slow. After it the failure goes through the
    /// §13.2 re-join branch and the client resumes playing the next game.
    /// </summary>
    [Fact]
    public async Task RunAsync_StateTimeoutWhileWaitingForNextGame_KeepsTheClientAlive()
    {
        MockServer mock = null!;
        mock = StartMockServer(
            async (ws, index) =>
            {
                if (index == 1)
                {
                    // The match ends naturally on the first connection: the
                    // final OBSERVATION carries game_over=true (§6.1 p.7).
                    await SendEventAsync(ws, """{"type":"CONNECTED","message":"connected"}""");
                    await SendEventAsync(ws, ObservationEvent(5, gameOver: true, score: 42));
                    await Task.Delay(TimeSpan.FromSeconds(30));
                    return;
                }
                await ServeGameChannel(mock, ws, 1);
            },
            _ => (200, StateJson(5, gameOver: true)),
            stateSlowFirst: TimeSpan.FromSeconds(3));
        try
        {
            using var api = new GameApiClient(mock.BaseUrl, "tok", 1, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 10,
                reconnectDelay: TimeSpan.FromMilliseconds(200));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(15));

            var outcome = await loop.RunAsync(cts.Token); // ends via cancellation

            Assert.Equal(GameLoop.GameOutcome.Stop, outcome); // the cancel, not the budget
            // The wait survived the slow state answer: the §13.2 re-join ran
            // and the second game was dialled and played.
            Assert.True(mock.JoinCalls >= 1,
                "the state timeout ended the wait instead of re-joining for the next game");
            Assert.True(mock.WsHandshakes >= 2, "the second game was never dialled");
            Assert.True(mock.Frames >= 1, "the second game was never played");
        }
        finally
        {
            mock.Stop();
        }
    }
}
