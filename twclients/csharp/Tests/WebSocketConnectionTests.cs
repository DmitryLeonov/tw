using System;
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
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
                await stream.ReadAsync(buf, 0, buf.Length); // the upgrade request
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
