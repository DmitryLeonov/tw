using System;
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Text;
using System.Text.Json;
using System.Threading;
using System.Threading.Tasks;
using TerritoryWars.Api;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// WebSocket connection setup in GameApiClient: the handshake deadline
/// (AGENTS §9 — timeouts for network operations) and the WS endpoint the
/// server names in the join response (§15 — identical treatment of the
/// JSON fields by all three clients).
/// </summary>
public class WebSocketConnectionTests
{
    /// <summary>
    /// Mock that answers /api/v1/join with the given websocket_url and serves
    /// WebSocket upgrades on any path, recording the path the client asked
    /// for. Reports null until a handshake arrives.
    /// </summary>
    private static (string baseUrl, HttpListener listener, Func<string?> wsPath)
        StartJoinAndWebSocketMock(string websocketUrl)
    {
        int port;
        var probe = new TcpListener(IPAddress.Loopback, 0);
        probe.Start();
        port = ((IPEndPoint)probe.LocalEndpoint).Port;
        probe.Stop();

        var listener = new HttpListener();
        listener.Prefixes.Add($"http://127.0.0.1:{port}/");
        listener.Start();

        string? servedPath = null;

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
                    servedPath = ctx.Request.Url!.AbsolutePath;
                    await ctx.AcceptWebSocketAsync(null);
                    continue;
                }

                if (ctx.Request.Url!.AbsolutePath == "/api/v1/join")
                {
                    ctx.Response.StatusCode = 201;
                    ctx.Response.ContentType = "application/json";
                    var body = Encoding.UTF8.GetBytes(
                        """{"player_id":"p01","token":"t1","websocket_url":""" +
                        JsonSerializer.Serialize(websocketUrl) + "}");
                    await ctx.Response.OutputStream.WriteAsync(body);
                }
                else
                {
                    ctx.Response.StatusCode = 404;
                }
                ctx.Response.Close();
            }
        });

        return ($"http://127.0.0.1:{port}", listener, () => Volatile.Read(ref servedPath));
    }

    /// <summary>
    /// Audit #142: the server names its WebSocket endpoint in the join
    /// response (api-spec §3) and Go/Python dial that path. The C# client
    /// ignored the field and hardcoded "/ws", so against a server on a
    /// different endpoint it registered and then never connected — and the
    /// model field was dead code.
    /// </summary>
    [Fact]
    public async Task JoinThenConnect_DialsWebsocketUrlFromJoinResponse()
    {
        var (baseUrl, listener, wsPath) = StartJoinAndWebSocketMock("/game-socket");
        try
        {
            using var api = new GameApiClient(baseUrl, "t1", 5, "TestBot");
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            await api.JoinAsync("TestBot", cts.Token);
            await api.ConnectWebSocketAsync(cts.Token);

            Assert.Equal("/game-socket", wsPath());
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// Audit #142: the endpoint is also taken at construction — the initial
    /// join is done in Program.cs, before the client exists. An empty
    /// websocket_url in the join response overwrites it and falls back to
    /// "/ws", exactly as Go (c.wsURL + the empty check in the dial) and
    /// Python (self.websocket_url or "/ws") do.
    /// </summary>
    [Fact]
    public async Task ConstructorEndpoint_IsOverwrittenByJoin_EmptyFallsBackToWs()
    {
        var (baseUrl, listener, wsPath) = StartJoinAndWebSocketMock("");
        try
        {
            using var api = new GameApiClient(baseUrl, "t1", 5, "TestBot", "/game-socket");
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));

            await api.JoinAsync("TestBot", cts.Token);
            await api.ConnectWebSocketAsync(cts.Token);

            // Empty field in the join response → the "/ws" fallback, not the
            // endpoint the client was constructed with.
            Assert.Equal("/ws", wsPath());
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// Mock that accepts the TCP connection, reads the upgrade request and
    /// then never answers — the shape of a server whose WS handler is stuck
    /// after the TCP accept.
    /// </summary>
    private static (string baseUrl, TcpListener listener) StartStalledWebSocketHandshake()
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
                // Wait until the upgrade request actually arrives. ReadExactly
                // of one byte states that assumption explicitly; the content is
                // irrelevant here (a plain Read of the whole buffer would
                // pretend to have the full request — CA2022).
                await stream.ReadExactlyAsync(buf.AsMemory(0, 1));
                // ...and stay silent: no 101, no reset.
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
    /// Audit #141: the WS handshake must be bounded by http_timeout. The
    /// caller's CancellationToken has no deadline, so against a stalled
    /// upgrade the client waited forever and the game loop never reached its
    /// reconnect/backoff path. Go sets Dialer.HandshakeTimeout, Python relies
    /// on websockets' open_timeout; C# had neither.
    /// </summary>
    [Fact]
    public async Task ConnectWebSocketAsync_StalledUpgrade_FailsWithHttpTimeout()
    {
        var (baseUrl, listener) = StartStalledWebSocketHandshake();
        try
        {
            using var api = new GameApiClient(baseUrl, "token", timeoutSeconds: 1, "TestBot");
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(30));

            var sw = Stopwatch.StartNew();
            var ex = await Record.ExceptionAsync(() => api.ConnectWebSocketAsync(cts.Token));
            sw.Stop();

            // A connection failure, not a cancellation: GameLoop treats
            // OperationCanceledException as «stop the client» and would exit
            // instead of retrying.
            Assert.IsType<TimeoutException>(ex);

            Assert.True(sw.Elapsed >= TimeSpan.FromMilliseconds(800),
                $"gave up after {sw.Elapsed.TotalSeconds:F2}s — earlier than the configured 1s timeout");
            Assert.True(sw.Elapsed < TimeSpan.FromSeconds(10),
                $"handshake waited {sw.Elapsed.TotalSeconds:F1}s — the http_timeout deadline was not applied");
        }
        finally
        {
            listener.Stop();
        }
    }
}
