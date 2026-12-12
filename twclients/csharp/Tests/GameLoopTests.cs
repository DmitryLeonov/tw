using System;
using System.Net;
using System.Net.Sockets;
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
    /// running observation instead.
    /// </summary>
    private static (string baseUrl, HttpListener listener) StartMockServer(bool liveState = false)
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

                if (ctx.Request.Url!.AbsolutePath == "/api/v1/join")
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

        return ($"http://127.0.0.1:{port}", listener);
    }

    [Fact]
    public async Task RunAsync_TerminatesAfterMaxReconnects_OnHttp401()
    {
        var (baseUrl, listener) = StartMockServer();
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
        var (baseUrl, listener) = StartMockServer(liveState: true);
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
    /// </summary>
    [Fact]
    public async Task RunAsync_GameOver_FetchesFinalLeaderboard()
    {
        int leaderboardHits = 0;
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
            var loop = new GameLoop(api, new PassStrategy(), maxRetries: 3);
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(30));

            await loop.RunAsync(cts.Token);

            Assert.True(leaderboardHits >= 1,
                "final leaderboard was never fetched on game over (audit #91)");
        }
        finally
        {
            listener.Stop();
            listener.Close();
        }
    }

}
