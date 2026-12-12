using System;
using System.Collections.Generic;
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Net.WebSockets;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using TerritoryWars.Api;
using TerritoryWars.Game;
using TerritoryWars.Strategy;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// GameLoop error handling against a local mock HTTP server
/// (twclients/AGENTS §14): repeated non-WebSocket errors must still be
/// bounded by maxReconnects — the client must never retry forever.
/// </summary>
public class GameLoopTests
{
    /// <summary>
    /// Mock server: /api/v1/join answers 500 (transient, not fatal),
    /// everything else — including the /ws handshake and /api/v1/state —
    /// answers 401, the shape the server takes after StopGame invalidated
    /// all tokens. With liveState=true /api/v1/state answers a valid
    /// running observation instead. With serveWebSocket=true the /ws
    /// handshake succeeds and the socket stays open. The third tuple
    /// element reports how many /ws handshakes were served.
    /// </summary>
    private static (string baseUrl, HttpListener listener, Func<int> wsHandshakes)
        StartMockServer(bool liveState = false, bool serveWebSocket = false)
    {
        int port;
        var probe = new TcpListener(IPAddress.Loopback, 0);
        probe.Start();
        port = ((IPEndPoint)probe.LocalEndpoint).Port;
        probe.Stop();

        var listener = new HttpListener();
        listener.Prefixes.Add($"http://127.0.0.1:{port}/");
        listener.Start();

        int wsCount = 0;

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

                if (ctx.Request.IsWebSocketRequest)
                {
                    Interlocked.Increment(ref wsCount);
                    if (serveWebSocket)
                    {
                        // Handshake succeeds and the socket stays open —
                        // the client's recovery branch completes.
                        await ctx.AcceptWebSocketAsync(null);
                        continue;
                    }
                    ctx.Response.StatusCode = 401;
                }
                else if (ctx.Request.Url!.AbsolutePath == "/api/v1/join")
                {
                    ctx.Response.StatusCode = 500;
                    var body = Encoding.UTF8.GetBytes("""{"error":"internal mock failure"}""");
                    await ctx.Response.OutputStream.WriteAsync(body);
                }
                else if (liveState && ctx.Request.Url.AbsolutePath == "/api/v1/state")
                {
                    // A valid live observation whose turn never changes —
                    // only a submitted action can move the loop forward.
                    ctx.Response.StatusCode = 200;
                    ctx.Response.ContentType = "application/json";
                    var body = Encoding.UTF8.GetBytes("""
                        {"match_id":"m1","player_id":"p01","turn":1,"game_over":false,
                         "width":40,"height":40,"energy":5,"score":10,
                         "cells":[],"players":[],"available_actions":["pass"]}
                        """);
                    await ctx.Response.OutputStream.WriteAsync(body);
                }
                else
                {
                    ctx.Response.StatusCode = 401;
                }
                ctx.Response.Close();
            }
        });

        return ($"http://127.0.0.1:{port}", listener, () => Volatile.Read(ref wsCount));
    }

    [Fact]
    public async Task RunAsync_TerminatesAfterMaxReconnects_OnHttp401()
    {
        var (baseUrl, listener, _) = StartMockServer();
        try
        {
            using var api = new GameApiClient(baseUrl, "stale-token", 5, "TestBot");
            var loop = new GameLoop(api, new SimpleStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(60));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(45)));

            // The old code only entered the reconnect branch for messages
            // containing "connection"; a 401 from GetObservationAsync fell
            // through to the retry delay and the loop never checked
            // maxReconnects — the client retried forever (audit #48).
            Assert.True(run.IsCompleted,
                "game loop never terminated on repeated HTTP 401 errors (audit #48)");
            Assert.False(run.IsFaulted); // graceful stop, no escaped exception
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// Audit #102 parity pin: the Go client (loop.go reconnectDelay) and
    /// the Python client (game_loop.py RECONNECT_DELAY_SECONDS) use the
    /// same 2 s backoff. With max_retries=10 every client then exits
    /// ~20 s after the server disappears; the old 5 s C# delay kept the
    /// clients alive ~50 s and they re-registered into the NEXT server
    /// run while Go/Python were already dead.
    /// </summary>
    [Fact]
    public void DefaultReconnectDelay_IsTwoSeconds_ParityWithGoAndPython()
    {
        Assert.Equal(TimeSpan.FromSeconds(2), GameLoop.DefaultReconnectDelay);
    }

    /// <summary>
    /// Audit #102 behavioural check: the delay must actually be applied
    /// between failed reconnect attempts. Against the dead mock (join
    /// 500 → non-fatal, state 401) maxRetries=3 produces exactly two
    /// backoff sleeps: ~4 s with the 2 s parity value, ~10 s with the
    /// old 5 s one.
    /// </summary>
    [Fact]
    public async Task RunAsync_AppliesTwoSecondBackoff_BetweenFailedAttempts()
    {
        var (baseUrl, listener, _) = StartMockServer();
        try
        {
            using var api = new GameApiClient(baseUrl, "stale-token", 5, "TestBot");
            var loop = new GameLoop(api, new SimpleStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(60));

            var sw = Stopwatch.StartNew();
            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(30)));
            sw.Stop();

            Assert.True(run.IsCompleted, "game loop never terminated on the dead mock");
            Assert.False(run.IsFaulted);
            Assert.True(sw.Elapsed >= TimeSpan.FromSeconds(3),
                "reconnect retries ran without the backoff delay (audit #102)");
            Assert.True(sw.Elapsed < TimeSpan.FromSeconds(8),
                $"reconnect backoff took {sw.Elapsed.TotalSeconds:F1}s — longer than the 2s parity value (audit #102)");
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// Audit #140: the backoff must be charged for EVERY failed recovery
    /// attempt, not only for a failed re-join. Mock: the /ws handshake
    /// succeeds and stays open, /api/v1/state serves a valid live
    /// observation — the recovery branch (dial + observation) completes
    /// every time. What keeps failing is the loop body itself, so the old
    /// code ran attempt after attempt with no pause at all and burned
    /// max_reconnects in milliseconds instead of ~20 s (AGENTS §13.1.5).
    /// </summary>
    [Fact]
    public async Task RunAsync_AppliesBackoff_WhenRecoverySucceedsButTheLoopKeepsFailing()
    {
        var (baseUrl, listener, wsHandshakes) =
            StartMockServer(liveState: true, serveWebSocket: true);
        try
        {
            using var api = new GameApiClient(baseUrl, "some-token", 5, "TestBot");
            var loop = new GameLoop(api, new ThrowingStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(60));

            var sw = Stopwatch.StartNew();
            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(30)));
            sw.Stop();

            Assert.True(run.IsCompleted,
                "game loop never terminated on the always-failing loop body (audit #140)");
            Assert.False(run.IsFaulted); // graceful stop via max reconnects

            // The recovery branch really ran repeatedly: every failed attempt
            // re-dialled the WebSocket and re-fetched the observation.
            Assert.True(wsHandshakes() >= 2,
                $"only {wsHandshakes()} WebSocket handshakes — the recovery branch never ran");

            // maxRetries=3 → two backoff sleeps ≈ 4 s. The old code paid no
            // delay on this path and stopped within milliseconds.
            Assert.True(sw.Elapsed >= TimeSpan.FromSeconds(3),
                $"recovery attempts ran without the backoff delay: {sw.Elapsed.TotalSeconds:F1}s (audit #140)");
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// Strategy stub that fails on every turn — models the loop body
    /// breaking while the connection itself stays healthy (audit #140).
    /// </summary>
    private sealed class ThrowingStrategy : IGameStrategy
    {
        public TerritoryWars.Models.Action Decide(TerritoryWars.Models.Observation observation)
            => throw new InvalidOperationException("strategy failure");
    }

    /// <summary>
    /// Strategy stub that always passes — the action type the old loop
    /// never submitted over the WebSocket (audit #50).
    /// </summary>
    private sealed class PassStrategy : IGameStrategy
    {
        public TerritoryWars.Models.Action Decide(TerritoryWars.Models.Observation observation)
            => new() { Type = "pass" };
    }

    [Fact]
    public async Task RunAsync_PassTurn_DoesNotPollForever()
    {
        // State endpoint serves a valid live observation whose turn never
        // changes; the WebSocket handshake fails (401). The only way the
        // loop can terminate is by submitting the pass, hitting the WS
        // error, and running through the bounded recovery path.
        var (baseUrl, listener, _) = StartMockServer(liveState: true);
        try
        {
            using var api = new GameApiClient(baseUrl, "some-token", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(60));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(45)));

            // The old code skipped the send for pass ("if action.Type !=
            // pass"), so the loop polled the unchanged turn forever and
            // never reached any error path (audit #50).
            Assert.True(run.IsCompleted,
                "pass turn never resolved: the loop polled an unchanged turn forever (audit #50)");
            Assert.False(run.IsFaulted); // graceful stop via max reconnects
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }


    /// <summary>
    /// Audit #91: on game over the loop printed only the player's own
    /// score; GetLeaderboardAsync was dead code. The Go and Python
    /// clients print the final leaderboard (parity, twclients/AGENTS §15).
    /// Since audit #166 (§13.4) the loop must ALSO stay alive after the
    /// game over: the state is polled on the reconnect delay waiting for
    /// the next match, so RunAsync only finishes on cancellation here.
    /// </summary>
    [Fact]
    public async Task RunAsync_GameOver_FetchesFinalLeaderboard()
    {
        int leaderboardHits = 0;
        int stateHits = 0;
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
                try { ctx = await listener.GetContextAsync(); }
                catch { return; }

                string body;
                if (ctx.Request.Url!.AbsolutePath == "/api/v1/state")
                {
                    Interlocked.Increment(ref stateHits);
                    body = """
                        {"match_id":"m1","player_id":"p01","turn":5,"game_over":true,
                         "width":40,"height":40,"energy":0,"score":42,
                         "cells":[],"players":[],"available_actions":["pass"]}
                        """;
                }
                else if (ctx.Request.Url.AbsolutePath == "/api/v1/leaderboard")
                {
                    Interlocked.Increment(ref leaderboardHits);
                    body = """
                        {"status":{"turn":5},
                         "leaderboard":[{"player_id":"p01","score":42},{"player_id":"p02","score":30}],
                         "results":[]}
                        """;
                }
                else
                {
                    ctx.Response.StatusCode = 404;
                    ctx.Response.Close();
                    continue;
                }
                ctx.Response.StatusCode = 200;
                ctx.Response.ContentType = "application/json";
                var bytes = Encoding.UTF8.GetBytes(body);
                await ctx.Response.OutputStream.WriteAsync(bytes);
                ctx.Response.Close();
            }
        });

        try
        {
            using var api = new GameApiClient($"http://127.0.0.1:{port}", "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(500));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(15));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(3)));

            Assert.False(run.IsCompleted,
                "client exited on game over instead of waiting for the next game (§13.4)");

            cts.Cancel();
            await run;

            Assert.True(leaderboardHits >= 1,
                "final leaderboard was never fetched on game over (audit #91)");
            Assert.True(stateHits >= 3,
                $"state polled only {stateHits} times — the wait-for-next-game polling never ran (§13.4)");
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// Mock for the §13.4 wait-for-next-game contract. Phase 1: the match
    /// has just ended — /api/v1/state answers game_over=true with the
    /// still-valid token. Phase 2 (the next poll): StopGame has run, the
    /// token is invalidated → 401, and /api/v1/join reopens: 201 with a
    /// fresh token (or joinError/joinStatus to model fatal/transient join
    /// failures). resumeAfterJoin=true makes later state polls serve a
    /// live turn-0 observation. /ws is served and answers every submitted
    /// action with ACTION_ACCEPTED, counting the frames.
    /// </summary>
    private static (string baseUrl, HttpListener listener,
        Func<int> stateCalls, Func<int> joinCalls, Func<int> submittedFrames)
        StartPostGameOverMock(bool resumeAfterJoin = true,
            string? joinError = null, int joinStatus = 201)
    {
        int port;
        var probe = new TcpListener(IPAddress.Loopback, 0);
        probe.Start();
        port = ((IPEndPoint)probe.LocalEndpoint).Port;
        probe.Stop();

        var listener = new HttpListener();
        listener.Prefixes.Add($"http://127.0.0.1:{port}/");
        listener.Start();

        int stateCount = 0, joins = 0, frames = 0;

        _ = Task.Run(async () =>
        {
            while (listener.IsListening)
            {
                HttpListenerContext ctx;
                try { ctx = await listener.GetContextAsync(); }
                catch { return; }

                if (ctx.Request.IsWebSocketRequest)
                {
                    var wsCtx = await ctx.AcceptWebSocketAsync(null);
                    _ = Task.Run(async () =>
                    {
                        var ws = wsCtx.WebSocket;
                        var buf = new byte[4096];
                        try
                        {
                            while (ws.State == WebSocketState.Open)
                            {
                                var res = await ws.ReceiveAsync(buf, CancellationToken.None);
                                if (res.MessageType == WebSocketMessageType.Close) break;
                                Interlocked.Increment(ref frames);
                                var ack = Encoding.UTF8.GetBytes(
                                    """{"type":"ACTION_ACCEPTED","turn":0}""");
                                await ws.SendAsync(ack, WebSocketMessageType.Text, true,
                                    CancellationToken.None);
                            }
                        }
                        catch { /* connection torn down at test end */ }
                    });
                    continue; // upgraded: no plain response
                }

                int status = 200;
                string body;
                if (ctx.Request.Url!.AbsolutePath == "/api/v1/state")
                {
                    int n = Interlocked.Increment(ref stateCount);
                    if (n == 1)
                    {
                        body = """
                            {"match_id":"m1","player_id":"p01","turn":5,"game_over":true,
                             "width":40,"height":40,"energy":0,"score":42,
                             "cells":[],"players":[],"available_actions":["pass"]}
                            """;
                    }
                    else if (n >= 3 && resumeAfterJoin)
                    {
                        // The next match: engine reset, turn 0, token fresh.
                        body = """
                            {"match_id":"m2","player_id":"p01","turn":0,"game_over":false,
                             "width":40,"height":40,"energy":5,"score":0,
                             "cells":[],"players":[],"available_actions":["pass"]}
                            """;
                    }
                    else
                    {
                        status = 401;
                        body = """{"error":"invalid or missing token"}""";
                    }
                }
                else if (ctx.Request.Url.AbsolutePath == "/api/v1/join")
                {
                    Interlocked.Increment(ref joins);
                    if (joinError != null)
                    {
                        status = joinStatus;
                        body = $$"""{"error":"{{joinError}}"}""";
                    }
                    else
                    {
                        status = 201;
                        body = """{"player_id":"p01","token":"fresh-token","websocket_url":"/ws"}""";
                    }
                }
                else
                {
                    status = 404;
                    body = """{"error":"not found"}""";
                }

                ctx.Response.StatusCode = status;
                ctx.Response.ContentType = "application/json";
                var bytes = Encoding.UTF8.GetBytes(body);
                await ctx.Response.OutputStream.WriteAsync(bytes);
                ctx.Response.Close();
            }
        });

        return ($"http://127.0.0.1:{port}", listener,
            () => Volatile.Read(ref stateCount), () => Volatile.Read(ref joins),
            () => Volatile.Read(ref frames));
    }

    /// <summary>
    /// AGENTS §13.4 (audit #166): a game over must NOT end the client.
    /// The old code broke the loop on the game_over observation — the
    /// cross-game survival only ever happened through the §13.2 recovery
    /// path, and only when StopGame invalidated the token before the
    /// client saw game_over. Now the client must wait, re-join after the
    /// token invalidation, and play the next match.
    /// </summary>
    [Fact]
    public async Task RunAsync_SurvivesGameOver_RejoinsAndPlaysTheNextGame()
    {
        var (baseUrl, listener, stateCalls, joinCalls, submittedFrames) =
            StartPostGameOverMock();
        try
        {
            using var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 5,
                reconnectDelay: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(3));

            await loop.RunAsync(cts.Token); // cancelled while playing game 2

            Assert.True(joinCalls() >= 1,
                "client never re-joined after the game over (§13.4)");
            Assert.True(submittedFrames() >= 1,
                "client never played the second game — it exited on game over (§13.4)");
            Assert.True(stateCalls() >= 3,
                $"only {stateCalls()} state polls — the wait-for-next-game phase never ran");
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// AGENTS §13.4/§13.2: while waiting for the next game, a fatal join
    /// rejection ("game already started") must stop the client gracefully
    /// instead of retrying.
    /// </summary>
    [Fact]
    public async Task RunAsync_StopsOnFatalJoin_WhileWaitingForNextGame()
    {
        var (baseUrl, listener, _, joinCalls, _) = StartPostGameOverMock(
            resumeAfterJoin: false, joinStatus: 409,
            joinError: "game already started — new players can join only before the start");
        try
        {
            using var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 5,
                reconnectDelay: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(5)));

            Assert.True(run.IsCompleted,
                "client kept waiting despite the fatal join rejection (§13.2)");
            Assert.False(run.IsFaulted);
            Assert.Equal(1, joinCalls());
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// AGENTS §13.1.5/§13.4: waiting for the next game is unbounded while
    /// the server is up, but a server PROCESS that disappears must still
    /// stop the client within max_retries failed attempts (≈20 s with the
    /// 2 s backoff) — no client may outlive the server run it joined.
    /// </summary>
    [Fact]
    public async Task RunAsync_StopsAtMaxReconnects_WhileWaitingForNextGame()
    {
        var (baseUrl, listener, _, joinCalls, _) = StartPostGameOverMock(
            resumeAfterJoin: false, joinStatus: 500, joinError: "internal mock failure");
        try
        {
            using var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(20));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(10)));

            Assert.True(run.IsCompleted,
                "client kept re-joining despite the exhausted reconnect budget (§13.1.5)");
            Assert.False(run.IsFaulted);
            Assert.Equal(3, joinCalls());
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// AGENTS §13.2/§13.4 (audit #182): the recovery path must run the HTTP
    /// state check BEFORE re-joining. After a natural game over the server
    /// keeps the token valid, refuses the /ws handshake (api-spec §11) and
    /// answers join with the fatal "game already started" until the operator
    /// stops the match (twserver/AGENTS §15.6). The old recovery went straight
    /// from a failed dial to JoinAsync, hit that fatal verdict and exited —
    /// a client whose socket died at the end of a match died with it instead
    /// of entering the wait-for-next-game state the explicit game-over branch
    /// reaches. §13.4: both paths must land in the same state.
    /// </summary>
    [Fact]
    public async Task RunAsync_GameOverFoundDuringRecovery_WaitsForNextGameWithoutRejoin()
    {
        int port;
        var probe = new TcpListener(IPAddress.Loopback, 0);
        probe.Start();
        port = ((IPEndPoint)probe.LocalEndpoint).Port;
        probe.Stop();

        var listener = new HttpListener();
        listener.Prefixes.Add($"http://127.0.0.1:{port}/");
        listener.Start();

        int stateCount = 0, joins = 0, leaderboardHits = 0;
        _ = Task.Run(async () =>
        {
            while (listener.IsListening)
            {
                HttpListenerContext ctx;
                try { ctx = await listener.GetContextAsync(); }
                catch { return; }

                if (ctx.Request.IsWebSocketRequest)
                {
                    // api-spec §11: after a natural game over the /ws
                    // handshake is refused — the match's event loop is gone.
                    ctx.Response.StatusCode = 409;
                    ctx.Response.Close();
                    continue;
                }

                int status = 200;
                string body;
                if (ctx.Request.Url!.AbsolutePath == "/api/v1/state")
                {
                    int n = Interlocked.Increment(ref stateCount);
                    if (n == 1)
                    {
                        // The match was still running when the loop started;
                        // the socket dies and the match ends right after this
                        // poll — the loop only notices inside the recovery.
                        body = """
                            {"match_id":"m1","player_id":"p01","turn":1,"game_over":false,
                             "width":40,"height":40,"energy":5,"score":10,
                             "cells":[],"players":[],"available_actions":["pass"]}
                            """;
                    }
                    else
                    {
                        // Natural game over: the token is still valid, the
                        // operator has not stopped the match yet.
                        body = """
                            {"match_id":"m1","player_id":"p01","turn":5,"game_over":true,
                             "width":40,"height":40,"energy":0,"score":42,
                             "cells":[],"players":[],"available_actions":["pass"]}
                            """;
                    }
                }
                else if (ctx.Request.Url.AbsolutePath == "/api/v1/join")
                {
                    // Registration stays closed until the match is stopped
                    // (twserver/AGENTS §15.6) — fatal per §13.2.
                    Interlocked.Increment(ref joins);
                    status = 409;
                    body = """{"error":"game already started — new players can join only before the start"}""";
                }
                else if (ctx.Request.Url.AbsolutePath == "/api/v1/leaderboard")
                {
                    Interlocked.Increment(ref leaderboardHits);
                    body = """
                        {"status":{"turn":5},
                         "leaderboard":[{"player_id":"p01","score":42}],
                         "results":[]}
                        """;
                }
                else
                {
                    status = 404;
                    body = """{"error":"not found"}""";
                }

                ctx.Response.StatusCode = status;
                ctx.Response.ContentType = "application/json";
                var bytes = Encoding.UTF8.GetBytes(body);
                await ctx.Response.OutputStream.WriteAsync(bytes);
                ctx.Response.Close();
            }
        });

        try
        {
            using var api = new GameApiClient($"http://127.0.0.1:{port}", "tok", 5, "TestBot");
            // No WebSocket is ever connected here, so SubmitActionAsync throws
            // and the loop enters the recovery branch — the shape the client
            // takes when the socket drops at the end of the match.
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3,
                reconnectDelay: TimeSpan.FromMilliseconds(100));
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            var run = loop.RunAsync(cts.Token);
            await Task.WhenAny(run, Task.Delay(TimeSpan.FromSeconds(3)));

            Assert.False(run.IsCompleted,
                "client exited after the rejected re-join instead of waiting for the next game (§13.4)");
            Assert.Equal(0, Volatile.Read(ref joins));
            Assert.True(Volatile.Read(ref stateCount) >= 3,
                $"only {Volatile.Read(ref stateCount)} state polls — the wait-for-next-game phase never ran");
            Assert.True(Volatile.Read(ref leaderboardHits) >= 1,
                "the final leaderboard was not printed on this game-over path (#91 parity)");

            cts.Cancel();
            await run;
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

    /// <summary>
    /// Combined mock: HTTP /api/v1/state (live observation, turn never
    /// changes) and a WebSocket /ws that answers every submitted action
    /// with an ERROR, counting the frames it received.
    /// </summary>
    private static (string baseUrl, TcpListener listener, Func<int> submittedFrames) StartActionRejectingMock()
    {
        var listener = new TcpListener(IPAddress.Loopback, 0);
        listener.Start();
        int port = ((IPEndPoint)listener.LocalEndpoint).Port;
        int frames = 0;

        _ = Task.Run(async () =>
        {
            while (true)
            {
                TcpClient tcp;
                try { tcp = await listener.AcceptTcpClientAsync(); }
                catch { return; }
                _ = Task.Run(async () =>
                {
                    using (tcp)
                    {
                        var stream = tcp.GetStream();
                        var buf = new byte[4096];
                        int n = await stream.ReadAsync(buf, 0, buf.Length);
                        if (n <= 0) return;
                        var head = Encoding.ASCII.GetString(buf, 0, n);
                        if (head.Contains("Upgrade: websocket", StringComparison.OrdinalIgnoreCase))
                            await ServeRejectingWebSocket(stream, head, () => Interlocked.Increment(ref frames));
                        else
                            await ServeStateHttp(stream, head);
                    }
                });
            }
        });

        return ($"http://127.0.0.1:{port}", listener, () => Volatile.Read(ref frames));
    }

    private static async Task ServeStateHttp(NetworkStream stream, string head)
    {
        var requestLine = head.Split("\r\n")[0];
        var parts = requestLine.Split(' ');
        string path = parts.Length > 1 ? parts[1] : "";

        int status;
        string body;
        if (path.StartsWith("/api/v1/state"))
        {
            status = 200;
            body = """
                {"match_id":"m1","player_id":"p01","turn":1,"game_over":false,
                 "width":40,"height":40,"energy":5,"score":10,
                 "cells":[],"players":[],"available_actions":["pass"]}
                """;
        }
        else
        {
            status = 401;
            body = """{"error":"unauthorized"}""";
        }
        var payload = Encoding.UTF8.GetBytes(body);
        var response = Encoding.ASCII.GetBytes(
            $"HTTP/1.1 {status} {(status == 200 ? "OK" : "Unauthorized")}\r\n" +
            "Content-Type: application/json\r\n" +
            $"Content-Length: {payload.Length}\r\nConnection: close\r\n\r\n");
        await stream.WriteAsync(response);
        await stream.WriteAsync(payload);
    }

    private static async Task ServeRejectingWebSocket(NetworkStream stream, string head, Action onFrame)
    {
        string? key = null;
        foreach (var line in head.Split("\r\n"))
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
        await stream.WriteAsync(Encoding.ASCII.GetBytes(
            "HTTP/1.1 101 Switching Protocols\r\n" +
            "Upgrade: websocket\r\nConnection: Upgrade\r\n" +
            $"Sec-WebSocket-Accept: {accept}\r\n\r\n"));

        while (true)
        {
            // Client frames are masked; payloads here are far below 126 bytes.
            var header = new byte[6];
            if (!await ReadExactAsync(stream, header, 6)) return;
            int len = header[1] & 0x7F;
            if (len >= 126) return;
            var payload = new byte[len];
            if (!await ReadExactAsync(stream, payload, len)) return;
            for (int i = 0; i < len; i++) payload[i] ^= header[2 + i % 4];

            onFrame();
            var reject = Encoding.UTF8.GetBytes(
                """{"type":"ERROR","turn":1,"message":"not enough energy"}""");
            var frame = new List<byte> { 0x81, (byte)reject.Length };
            frame.AddRange(reject);
            await stream.WriteAsync(frame.ToArray());
        }
    }

    private static async Task<bool> ReadExactAsync(NetworkStream stream, byte[] buf, int count)
    {
        int off = 0;
        while (off < count)
        {
            int n = await stream.ReadAsync(buf, off, count - off);
            if (n <= 0) return false;
            off += n;
        }
        return true;
    }

    /// <summary>
    /// Audit #93: a rejected action used to trigger an immediate
    /// re-decide + re-submit of the same turn — a hot submit→ERROR loop
    /// bounded only by the server's per-player pending cap (and a ~10.5s
    /// stall per cycle while paused). One submission per turn, parity
    /// with the Go/Python clients: the verdict cannot change before the
    /// turn resolves.
    /// </summary>
    [Fact]
    public async Task RunAsync_RejectedAction_IsNotResubmittedSameTurn()
    {
        var (baseUrl, listener, submittedFrames) = StartActionRejectingMock();
        try
        {
            using var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            using var connectCts = new CancellationTokenSource(TimeSpan.FromSeconds(10));
            await api.ConnectWebSocketAsync(connectCts.Token);

            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(6));
            await loop.RunAsync(cts.Token); // ends via cancellation while polling

            int sent = submittedFrames();
            Assert.True(sent <= 1,
                $"re-submitted the same turn {sent} times while it was unresolved (audit #93)");
        }
        finally
        {
            listener.Stop();
        }
    }
}
