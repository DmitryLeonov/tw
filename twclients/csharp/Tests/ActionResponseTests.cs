using System;
using System.Collections.Concurrent;
using System.Diagnostics;
using System.Net;
using System.Net.Sockets;
using System.Reflection;
using System.Security.Cryptography;
using System.Text;
using System.Threading;
using System.Threading.Tasks;
using TerritoryWars.Api;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// Action-response bookkeeping in GameApiClient (audit #51): a missing
/// server response must never be reported as accepted, and reconnecting
/// must not carry over messages buffered by the previous connection.
/// </summary>
public class ActionResponseTests
{
    private static ConcurrentQueue<string> GetQueue(GameApiClient api)
    {
        // The read loop fills this private queue; tests fill it directly.
        var field = typeof(GameApiClient).GetField("_messageQueue",
            BindingFlags.NonPublic | BindingFlags.Instance)!;
        return (ConcurrentQueue<string>)field.GetValue(api)!;
    }

    /// <summary>
    /// Minimal mock WebSocket server: completes the client handshake over
    /// raw TCP and then keeps the connection idle.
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
    /// Mock WebSocket server that serves any number of connections and
    /// counts how many of them the client has actually torn down at the TCP
    /// level (EOF or reset), so tests can observe socket leaks.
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

    [Fact]
    public async Task WaitForActionResponseAsync_TimeoutIsNotReportedAsAccepted()
    {
        // No WebSocket, empty queue: no response can ever arrive.
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");

        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);

        // The old code returned Accepted = true on the queue timeout, so a
        // lost/rejected action silently looked like a successful turn
        // (audit #51).
        Assert.True(resp.Rejected);
        Assert.False(resp.Accepted);
        Assert.Equal("Timeout waiting for response", resp.Reason);
    }

    [Fact]
    public async Task WaitForActionResponseAsync_ReturnQueuedError()
    {
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");
        GetQueue(api).Enqueue("""{"type":"ERROR","turn":1,"message":"not enough energy"}""");

        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);

        Assert.True(resp.Rejected);
        Assert.Equal("not enough energy", resp.Reason);
    }

    [Fact]
    public async Task ConnectWebSocketAsync_ClearsMessagesFromPreviousConnection()
    {
        var (baseUrl, listener) = StartMockWebSocket();
        try
        {
            using var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");

            // Simulate a message buffered by the previous connection.
            GetQueue(api).Enqueue("""{"type":"ACTION_ACCEPTED","turn":7}""");

            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));
            await api.ConnectWebSocketAsync(cts.Token);

            // The old code kept the stale message, so the next
            // WaitForActionResponseAsync attributed it to the current
            // turn of the new connection (audit #51).
            Assert.Equal(0, api.BufferedMessageCount);
        }
        finally
        {
            listener.Stop();
        }
    }

    /// <summary>
    /// Audit #126: ConnectWebSocketAsync overwrote the socket field with the
    /// new connection, so the ClientWebSocket of the previous one stayed open
    /// until the finalizer ran — one leaked TCP descriptor per reconnect.
    /// The mock server counts the connections it has seen closed; after a
    /// reconnect the abandoned one must already be gone.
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

    [Fact]
    public async Task Dispose_DoesNotHangWhenServerIgnoresCloseHandshake()
    {
        var (baseUrl, listener) = StartMockWebSocket();
        try
        {
            var api = new GameApiClient(baseUrl, "tok", 5, "TestBot");
            using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(10));
            await api.ConnectWebSocketAsync(cts.Token);

            // The mock keeps the socket open for 30s and never echoes the
            // close frame. The old Dispose() awaited CloseAsync with
            // CancellationToken.None and could not return until the peer
            // vanished (~30s here); the fix bounds the close handshake
            // with a 2s timeout (audit #57, C6).
            var dispose = Task.Run(api.Dispose);
            var finished = await Task.WhenAny(
                dispose, Task.Delay(TimeSpan.FromSeconds(15)));
            Assert.True(ReferenceEquals(finished, dispose),
                "Dispose() stuck in the WebSocket close handshake (audit #57)");
            await dispose; // surface any unexpected exception
        }
        finally
        {
            listener.Stop();
        }
    }


    /// <summary>
    /// Audit #92: GAME_OVER used to fall into default: in
    /// WaitForActionResponseAsync — the caller waited out the full 10s
    /// response deadline before the game loop could notice game over via
    /// HTTP. The event must end the wait immediately.
    /// </summary>
    [Fact]
    public async Task WaitForActionResponseAsync_GameOverEndsWaitImmediately()
    {
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");
        GetQueue(api).Enqueue("""{"type":"GAME_OVER","turn":1,"message":"game over"}""");

        var sw = Stopwatch.StartNew();
        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);
        sw.Stop();

        Assert.True(resp.GameOver);
        Assert.True(sw.Elapsed < TimeSpan.FromSeconds(5),
            $"GAME_OVER waited {sw.Elapsed.TotalSeconds:F1}s for the response deadline");
    }

    /// <summary>
    /// Audit #93: the server fills ERROR.Turn from the submitted
    /// message/result, so an ERROR from another turn belongs to an earlier
    /// submission. The old code attributed it to the awaited action and
    /// reported a bogus rejection (the OBSERVATION branch already did
    /// this turn check; the ERROR branch did not).
    /// </summary>
    [Fact]
    public async Task WaitForActionResponseAsync_StaleErrorIsNotAttributedToAwaitedTurn()
    {
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");
        var queue = GetQueue(api);
        queue.Enqueue("""{"type":"ERROR","turn":0,"message":"stale rejection"}""");
        queue.Enqueue("""{"type":"ACTION_ACCEPTED","turn":1}""");

        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);

        Assert.True(resp.Accepted);
        Assert.False(resp.Rejected);
    }

    /// <summary>
    /// Audit #125: the game loop polls turns over HTTP, so the WS queue is
    /// never drained between turns, and the server broadcasts TURN_RESOLVED +
    /// OBSERVATION for every turn. From the second turn on, the awaited turn
    /// is preceded in the queue by the previous turn's pair of events. The old
    /// code answered any OBSERVATION/TURN_RESOLVED whose turn merely DIFFERED
    /// from the awaited one with "Accepted", so the leftover TURN_RESOLVED of
    /// turn 0 ended the wait for turn 1 before the real verdict arrived —
    /// rejections were silently lost.
    /// </summary>
    [Fact]
    public async Task WaitForActionResponseAsync_EventsOfEarlierTurnsAreDropped()
    {
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");
        var queue = GetQueue(api);
        // Leftovers of the previous turn.
        queue.Enqueue("""{"type":"TURN_RESOLVED","turn":0,"results":[]}""");
        queue.Enqueue("""{"type":"OBSERVATION","turn":0,"score":0}""");
        // The verdict for the turn being awaited.
        queue.Enqueue("""{"type":"ERROR","turn":1,"message":"not enough energy"}""");

        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);

        Assert.True(resp.Rejected);
        Assert.False(resp.Accepted);
        Assert.Equal("not enough energy", resp.Reason);
    }

    /// <summary>
    /// Audit #125: ACTION_ACCEPTED carries the turn the engine queued the
    /// action for, so an acceptance of an earlier turn is a leftover of a
    /// previous iteration and must not answer the current wait.
    /// </summary>
    [Fact]
    public async Task WaitForActionResponseAsync_StaleActionAcceptedIsDropped()
    {
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");
        var queue = GetQueue(api);
        queue.Enqueue("""{"type":"ACTION_ACCEPTED","turn":0}""");
        queue.Enqueue("""{"type":"ERROR","turn":1,"message":"stale turn: current turn is 1"}""");

        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);

        Assert.True(resp.Rejected);
        Assert.Equal("stale turn: current turn is 1", resp.Reason);
    }

    /// <summary>
    /// Audit #125: the turn moving PAST the awaited one is the implicit
    /// verdict — the turn resolved without an ERROR for this player. Only a
    /// strictly greater turn says that; a smaller one is a leftover.
    /// </summary>
    [Fact]
    public async Task WaitForActionResponseAsync_TurnAdvancedPastAwaitedMeansAccepted()
    {
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");
        GetQueue(api).Enqueue("""{"type":"OBSERVATION","turn":2,"score":7}""");

        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);

        Assert.True(resp.Accepted);
        Assert.False(resp.Rejected);
    }

    /// <summary>
    /// Audit #125: an ERROR whose turn is the awaited one is the verdict for
    /// the submitted action even when the engine had already moved on — the
    /// server stamps rejections with the engine's current turn
    /// (round_manager.go:571-576). Dropping it (the old != check) cost the
    /// full 10 s response deadline before the loop learned the turn was gone.
    /// </summary>
    [Fact]
    public async Task WaitForActionResponseAsync_StaleTurnRejectionIsReported()
    {
        using var api = new GameApiClient("http://127.0.0.1:9", "", 5, "TestBot");
        GetQueue(api).Enqueue("""{"type":"ERROR","turn":2,"message":"stale turn: current turn is 2"}""");

        var sw = Stopwatch.StartNew();
        var resp = await api.WaitForActionResponseAsync(1, CancellationToken.None);
        sw.Stop();

        Assert.True(resp.Rejected);
        Assert.Equal("stale turn: current turn is 2", resp.Reason);
        Assert.True(sw.Elapsed < TimeSpan.FromSeconds(5),
            $"ERROR waited {sw.Elapsed.TotalSeconds:F1}s for the response deadline");
    }
}
