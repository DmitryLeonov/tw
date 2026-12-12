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
    /// all tokens.
    /// </summary>
    private static (string baseUrl, HttpListener listener) StartMockServer()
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
}
