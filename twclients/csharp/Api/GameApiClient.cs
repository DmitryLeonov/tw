using System.Collections.Concurrent;
using System.Net.WebSockets;
using System.Text;
using System.Text.Json;
using TerritoryWars.Models;

namespace TerritoryWars.Api;

public class GameApiClient : IDisposable
{
    private readonly HttpClient _httpClient;
    private readonly TimeSpan _httpTimeout;
    private string _token;
    private readonly string _baseUrl;
    private string _playerName;

    // WebSocket endpoint reported by the server in the join response. The
    // server owns this path (api-spec §3); hardcoding "/ws" broke clients
    // against a server configured with a different endpoint (audit #142) —
    // Go stores JoinResponse.WebsocketURL and Python keeps
    // GameApiClient.websocket_url, both fall back to "/ws" when the field
    // is empty.
    private string _wsPath;
    private ClientWebSocket? _webSocket;
    private readonly ConcurrentQueue<string> _messageQueue = new();
    private Task? _readLoopTask;
    private CancellationTokenSource? _readLoopCts;
    private bool _disposed;

    public GameApiClient(string baseUrl, string token, int timeoutSeconds, string playerName,
        string? websocketUrl = null)
    {
        _baseUrl = baseUrl.TrimEnd('/');
        _token = token;
        // Real player name is required: GameLoop uses it for re-joining
        // with a fresh token after the server invalidated the old one.
        _playerName = playerName;
        // Endpoint from the join response that created this client — the
        // initial join happens in Program.cs, before the client exists
        // (audit #142).
        _wsPath = string.IsNullOrWhiteSpace(websocketUrl) ? "/ws" : websocketUrl!;

        _httpTimeout = TimeSpan.FromSeconds(timeoutSeconds);
        _httpClient = new HttpClient
        {
            Timeout = _httpTimeout
        };
        _httpClient.DefaultRequestHeaders.Authorization =
            new System.Net.Http.Headers.AuthenticationHeaderValue("Bearer", token);
    }

    /// <summary>
    /// Player name used for re-joining after a game reset.
    /// </summary>
    public string PlayerName => _playerName;

    /// <summary>
    /// Updates the bearer token and refreshes the Authorization header.
    /// Called after re-joining the game with a fresh token.
    /// </summary>
    public void UpdateToken(string newToken)
    {
        _token = newToken;
        _httpClient.DefaultRequestHeaders.Authorization =
            new System.Net.Http.Headers.AuthenticationHeaderValue("Bearer", newToken);
    }

    /// <summary>
    /// Fetches the current game state observation from the server.
    /// </summary>
    public async Task<Observation> GetObservationAsync(CancellationToken ct)
    {
        try
        {
            var response = await _httpClient.GetAsync(
                $"{_baseUrl}/api/v1/state", ct);

            response.EnsureSuccessStatusCode();

            var json = await response.Content.ReadAsStringAsync(ct);
            var options = new JsonSerializerOptions
            {
                PropertyNameCaseInsensitive = true
            };
            return JsonSerializer.Deserialize<Observation>(json, options)
                   ?? throw new InvalidOperationException(
                       "Server returned null observation.");
        }
        catch (HttpRequestException ex)
        {
            Logger.WriteLine($"[ERROR] HTTP request failed: {ex.Message}");
            throw;
        }
        catch (TaskCanceledException)
        {
            Logger.WriteLine("[ERROR] Request timed out.");
            throw;
        }
    }

    /// <summary>
    /// Submits an action message to the server via WebSocket.
    /// </summary>
    public async Task SubmitActionAsync(ActionMessage message, CancellationToken ct)
    {
        if (_webSocket == null || _webSocket.State != System.Net.WebSockets.WebSocketState.Open)
        {
            throw new InvalidOperationException(
                "WebSocket is not connected. Call ConnectWebSocketAsync first.");
        }

        var options = new JsonSerializerOptions
        {
            PropertyNamingPolicy = JsonNamingPolicy.CamelCase
        };
        var json = JsonSerializer.Serialize(message, options);
        var bytes = Encoding.UTF8.GetBytes(json);

        var segment = new ArraySegment<byte>(bytes);
        await _webSocket.SendAsync(segment, WebSocketMessageType.Text,
            true, ct);

        Logger.WriteLine($"[INFO] Submitted action: {json}");
    }

    /// <summary>
    /// Fetches the current leaderboard from the server.
    /// </summary>
    public async Task<Dictionary<string, object>> GetLeaderboardAsync(
        CancellationToken ct)
    {
        try
        {
            var response = await _httpClient.GetAsync(
                $"{_baseUrl}/api/v1/leaderboard", ct);

            response.EnsureSuccessStatusCode();

            var json = await response.Content.ReadAsStringAsync(ct);
            var options = new JsonSerializerOptions
            {
                PropertyNameCaseInsensitive = true
            };
            var result = JsonSerializer.Deserialize<
                Dictionary<string, object>>(json, options)
                ?? throw new InvalidOperationException(
                    "Server returned null leaderboard.");
            return result;
        }
        catch (HttpRequestException ex)
        {
            Logger.WriteLine($"[ERROR] Leaderboard request failed: {ex.Message}");
            throw;
        }
        catch (TaskCanceledException)
        {
            Logger.WriteLine("[ERROR] Leaderboard request timed out.");
            throw;
        }
    }

    /// <summary>
    /// Registers a player with the server and returns the join response.
    /// </summary>
    public async Task<JoinResponse> JoinAsync(string playerName,
        CancellationToken ct)
    {
        var payload = new { name = playerName };
        var options = new JsonSerializerOptions
        {
            PropertyNamingPolicy = JsonNamingPolicy.CamelCase
        };
        var json = JsonSerializer.Serialize(payload, options);
        var content = new StringContent(json, Encoding.UTF8,
            "application/json");

        var response = await _httpClient.PostAsync(
            $"{_baseUrl}/api/v1/join", content, ct);

        var responseJson = await response.Content.ReadAsStringAsync(ct);
        var join = ParseJoinResponse((int)response.StatusCode, responseJson);

        // The server names the WebSocket endpoint it serves (api-spec §3) —
        // remember it for ConnectWebSocketAsync instead of assuming "/ws"
        // (parity with Go's c.wsURL and Python's self.websocket_url: the
        // join response always wins, an empty value falls back to "/ws" at
        // dial time — audit #142).
        _wsPath = join.WebsocketUrl;
        return join;
    }

    /// <summary>
    /// Parses a join HTTP response. On failure the exception message
    /// includes the status code AND the server error body (same format as
    /// the Go/Python clients), so callers can classify the failure via
    /// IsFatalJoinError (AGENTS §13.2). EnsureSuccessStatusCode alone
    /// discards the body and breaks that classification.
    ///
    /// Success is the pair 200/201 fixed by api-spec §3, not "any 2xx":
    /// the server always answers 201, and a proxy that rewrites the code to
    /// 202/204 must surface as a join error instead of an empty response
    /// (audit #196, parity with Go and Python).
    /// </summary>
    public static JoinResponse ParseJoinResponse(int statusCode, string body)
    {
        if (statusCode != 200 && statusCode != 201)
        {
            throw new InvalidOperationException(
                $"join failed with status {statusCode}: {body}");
        }

        var joinOptions = new JsonSerializerOptions
        {
            PropertyNameCaseInsensitive = true
        };
        return JsonSerializer.Deserialize<JoinResponse>(body, joinOptions)
               ?? throw new InvalidOperationException(
                   "Server returned null join response.");
    }

    /// <summary>
    /// True when a join error is fatal — the server will not accept this
    /// client again in this match, so re-join must stop and the client
    /// exits gracefully (AGENTS §13.2).
    /// </summary>
    public static bool IsFatalJoinError(string message) =>
        message.Contains("registration is closed") ||
        message.Contains("game stopped") ||
        message.Contains("match is full") ||
        message.Contains("already registered") ||
        message.Contains("game already started");

    /// <summary>
    /// Connects a WebSocket to the server for action submission.
    /// Also starts a background read loop to keep the connection alive
    /// (responds to server pings and buffers incoming messages).
    /// </summary>
    public async Task ConnectWebSocketAsync(CancellationToken ct)
    {
        // Stop the old read loop if running: cancel, wait for the task to
        // actually finish, and only then dispose the CTS. Disposing the
        // source while the loop still runs races the token the loop is
        // using, and a live old loop could enqueue messages from the
        // previous connection after the queue drain below (audit #57, C5).
        if (_readLoopCts != null)
        {
            _readLoopCts.Cancel();
            if (_readLoopTask != null)
            {
                try
                {
                    _readLoopTask.Wait(TimeSpan.FromSeconds(2));
                }
                catch (AggregateException)
                {
                    // ReadLoopAsync swallows its own errors; a fault here
                    // must not block reconnection.
                }
            }
            _readLoopCts.Dispose();
            _readLoopCts = null;
        }

        var wsBase = _baseUrl.Replace("http://", "ws://").Replace("https://", "wss://");
        wsBase = wsBase.TrimEnd('/');

        // Endpoint from the join response, not a hardcoded "/ws" (audit
        // #142, api-spec §3). Normalised as in Go (client.go) and Python
        // (_build_ws_url): empty falls back to "/ws", a leading slash is
        // added when the server reports a bare path.
        var wsPath = string.IsNullOrWhiteSpace(_wsPath) ? "/ws" : _wsPath;
        if (!wsPath.StartsWith("/", StringComparison.Ordinal))
        {
            wsPath = "/" + wsPath;
        }

        var wsUri = $"{wsBase}{wsPath}?token={_token}";

        // Tear down the socket of the previous connection before the field is
        // overwritten. Only the newest socket is ever reachable from Dispose,
        // so every reconnect left the abandoned ClientWebSocket (and its TCP
        // descriptor) open until the finalizer ran (audit #126).
        if (_webSocket != null)
        {
            try
            {
                // Abort() is valid in every state; CloseAsync would throw
                // here — the reconnect path arrives with the socket already
                // Aborted/Closed, and cancelling the read loop above aborts a
                // live one. The server sees the closed socket on its side.
                _webSocket.Abort();
                _webSocket.Dispose();
            }
            catch (Exception ex)
            {
                // Best effort: the socket is unreachable either way.
                Logger.WriteLine($"[WS] Previous socket teardown: {ex.Message}");
            }
            _webSocket = null;
        }

        _webSocket = new ClientWebSocket();

        // The handshake gets its own deadline (AGENTS §9 «использовать
        // таймауты сетевых операций», audit #141): the caller's token has no
        // deadline, so a server that accepts the TCP connection but never
        // completes the upgrade hung the client forever. Go sets
        // Dialer.HandshakeTimeout and Python relies on websockets'
        // open_timeout — C# now bounds the handshake with the same
        // http_timeout value used for the HTTP calls.
        using (var handshakeCts = CancellationTokenSource.CreateLinkedTokenSource(ct))
        {
            handshakeCts.CancelAfter(_httpTimeout);
            try
            {
                await _webSocket.ConnectAsync(new Uri(wsUri), handshakeCts.Token);
            }
            catch (OperationCanceledException) when (!ct.IsCancellationRequested)
            {
                // The deadline expired — the application is not shutting
                // down. Report it as a connection failure (not as a
                // cancellation: GameLoop treats OperationCanceledException as
                // «stop the client») so the recovery/backoff path handles it
                // like any other dial error.
                _webSocket.Abort();
                _webSocket.Dispose();
                _webSocket = null;
                throw new TimeoutException(
                    $"WebSocket handshake timed out after {_httpTimeout.TotalSeconds:F0}s");
            }
        }

        Logger.WriteLine("[INFO] WebSocket connected.");

        // Drop messages buffered by the previous connection — attributing
        // a stale ACTION_ACCEPTED/ERROR to the new connection's turn would
        // misreport action results (audit #51).
        while (_messageQueue.TryDequeue(out _)) { }

        // Start background read loop to handle pings and buffer messages.
        // ClientWebSocket auto-responds to pings, but only if Receive is called.
        _readLoopCts = new CancellationTokenSource();
        _readLoopTask = Task.Run(() => ReadLoopAsync(_readLoopCts.Token));
    }

    /// <summary>
    /// Background loop that continuously reads from the WebSocket.
    /// This keeps the connection alive (server pings are auto-answered)
    /// and buffers messages for WaitForActionResponseAsync.
    /// </summary>
    private async Task ReadLoopAsync(CancellationToken ct)
    {
        var buffer = new byte[65536];
        while (!ct.IsCancellationRequested && _webSocket != null)
        {
            if (_webSocket.State != System.Net.WebSockets.WebSocketState.Open)
                break;

            try
            {
                var result = await _webSocket.ReceiveAsync(
                    new ArraySegment<byte>(buffer), ct);

                if (result.CloseStatus != null)
                {
                    Logger.WriteLine("[WS] Connection closed by server.");
                    break;
                }

                // Handle pings automatically (ClientWebSocket does this, but we need
                // to keep calling Receive to let it process them).
                if (result.MessageType == WebSocketMessageType.Close)
                    break;

                // Accumulate fragmented messages
                var sb = new StringBuilder();
                sb.Append(Encoding.UTF8.GetString(buffer, 0, result.Count));

                while (!result.EndOfMessage)
                {
                    result = await _webSocket.ReceiveAsync(
                        new ArraySegment<byte>(buffer), ct);
                    if (result.CloseStatus != null)
                    {
                        Logger.WriteLine("[WS] Connection closed during fragment.");
                        return;
                    }
                    sb.Append(Encoding.UTF8.GetString(buffer, 0, result.Count));
                }

                var json = sb.ToString();
                if (!string.IsNullOrEmpty(json))
                {
                    _messageQueue.Enqueue(json);
                }
            }
            catch (OperationCanceledException)
            {
                break;
            }
            catch (Exception ex)
            {
                Logger.WriteLine($"[WS] Read loop error: {ex.Message}");
                break;
            }
        }
    }

    /// <summary>
    /// Dequeues the next buffered message from the WebSocket.
    /// Returns null if no message is available.
    /// </summary>
    public string? DequeueWebSocketMessage()
    {
        if (_messageQueue.TryDequeue(out var msg))
            return msg;
        return null;
    }

    /// <summary>
    /// Checks if there are buffered messages available.
    /// </summary>
    public int BufferedMessageCount => _messageQueue.Count;

    /// <summary>
    /// Waits for the server to respond to the last submitted action.
    /// Reads from the background read loop's message queue.
    /// Times out after 10 seconds if no response is received.
    /// Events are matched by turn: a verdict of an earlier turn is a leftover
    /// of a previous iteration (the queue is not drained between turns) and is
    /// dropped, and only a turn that moved past the awaited one counts as an
    /// implicit acceptance (audit #125).
    /// </summary>
    public async Task<ActionResponse> WaitForActionResponseAsync(int turn, CancellationToken ct)
    {
        // Disposed with the method (§8 «все горутины имеют определённый
        // жизненный цикл»): the linked source registers itself on the
        // match-lifetime token, so an undisposed one stays reachable until
        // the parent is released — one registration per turn for the whole
        // match (audit #195).
        using var cts = CancellationTokenSource.CreateLinkedTokenSource(ct);
        cts.CancelAfter(TimeSpan.FromSeconds(10));

        var options = new JsonSerializerOptions
        {
            PropertyNameCaseInsensitive = true
        };

        try
        {
            while (true)
            {
                // Wait for a message in the queue
                var msg = await DequeueWithTimeoutAsync(cts.Token);
                if (msg == null)
                {
                    // No response arrived before the deadline. This must NOT
                    // be reported as accepted (audit #51): the loop re-fetches
                    // state and re-decides; a dead socket surfaces there as an
                    // error and goes through recovery.
                    if (ct.IsCancellationRequested)
                        throw new OperationCanceledException(ct);
                    return new ActionResponse
                    {
                        Rejected = true,
                        Reason = "Timeout waiting for response"
                    };
                }

                var evt = JsonSerializer.Deserialize<ServerEvent>(msg, options);
                if (evt == null) continue;

                switch (evt.Type)
                {
                    case "ERROR":
                        // An ERROR of an EARLIER turn is a leftover of a
                        // previous iteration — the queue is not drained
                        // between turns (audit #125). Attributing it to the
                        // awaited action reported bogus rejections (audit #93).
                        // An ERROR of the awaited turn or of a later one IS
                        // the verdict: the server stamps rejections with the
                        // engine's current turn (round_manager.go:571-576), so
                        // "stale turn: current turn is N" arrives with N > turn.
                        if (evt.Turn < turn)
                        {
                            Logger.WriteLine(
                                $"[WS] Stale ERROR (turn {evt.Turn}, expected {turn}): {evt.Message}");
                            break;
                        }
                        Logger.WriteLine($"[WS] ERROR (turn {evt.Turn}): {evt.Message}");
                        return new ActionResponse
                        {
                            Rejected = true,
                            Reason = evt.Message
                        };

                    case "GAME_OVER":
                        // The server sends no final OBSERVATION after this
                        // event. Falling into default: made the caller wait
                        // out the full 10s response deadline before the
                        // loop could notice game over via HTTP (audit #92).
                        Logger.WriteLine("[WS] GAME_OVER received");
                        return new ActionResponse
                        {
                            GameOver = true,
                            Reason = "Game over"
                        };

                    case "ACTION_ACCEPTED":
                        // The acceptance is stamped with the turn the engine
                        // queued the action for, so an older turn means a
                        // leftover of a previous iteration — it must not
                        // answer for the awaited one (audit #125).
                        if (evt.Turn < turn)
                        {
                            Logger.WriteLine(
                                $"[WS] Stale ACTION_ACCEPTED (turn {evt.Turn}, expected {turn})");
                            break;
                        }
                        Logger.WriteLine($"[WS] Action accepted at turn {evt.Turn}");
                        return new ActionResponse { Accepted = true };

                    case "OBSERVATION":
                    case "TURN_RESOLVED":
                        // Turn-level events. Only a turn that moved PAST the
                        // awaited one is a verdict: that turn resolved without
                        // an ERROR for this player, so the action was accepted
                        // implicitly. The same turn means "not resolved yet"
                        // (TURN_RESOLVED carries the resolved turn number and
                        // the OBSERVATION that follows it the next one), and an
                        // EARLIER turn is a leftover of a previous iteration —
                        // the loop polls turns over HTTP, so the queue keeps
                        // the previous turn's TURN_RESOLVED + OBSERVATION pair.
                        // Treating any different turn as "accepted" ended the
                        // wait on that leftover from the second turn on and
                        // lost the real verdict (audit #125).
                        if (evt.Turn > turn)
                        {
                            return new ActionResponse { Accepted = true };
                        }
                        break;

                    default:
                        // Ignore other events, keep waiting
                        break;
                }
            }
        }
        catch (OperationCanceledException)
        {
            return new ActionResponse { Rejected = true, Reason = "Timeout waiting for response" };
        }
    }

    /// <summary>
    /// Dequeues a message from the queue with a timeout.
    /// </summary>
    private async Task<string?> DequeueWithTimeoutAsync(CancellationToken ct)
    {
        // Try non-blocking dequeue first
        if (_messageQueue.TryDequeue(out var msg))
            return msg;

        // Poll the queue; the caller's token owns the deadline. The old
        // duplicate internal 10s deadline raced the caller's timeout and
        // produced a null that the caller misread as success (audit #51).
        while (!ct.IsCancellationRequested)
        {
            try
            {
                await Task.Delay(50, ct);
            }
            catch (OperationCanceledException)
            {
                break;
            }
            if (_messageQueue.TryDequeue(out var m))
                return m;
        }
        return null; // Caller's deadline elapsed with no message.
    }

    /// <summary>
    /// Disposes the WebSocket and HttpClient.
    /// </summary>
    public void Dispose()
    {
        if (_disposed) return;

        // Stop the background read loop before dropping the socket:
        // wait for the task to finish before disposing its CTS (#57, C5).
        if (_readLoopCts != null)
        {
            _readLoopCts.Cancel();
            if (_readLoopTask != null)
            {
                try
                {
                    _readLoopTask.Wait(TimeSpan.FromSeconds(2));
                }
                catch (AggregateException)
                {
                    // ReadLoopAsync swallows its own errors.
                }
            }
            _readLoopCts.Dispose();
            _readLoopCts = null;
        }

        // CloseAsync throws on a socket that never completed the handshake
        // (Created/Aborted states) — only run it on an open connection and
        // treat the close handshake as best-effort.
        if (_webSocket != null && _webSocket.State == System.Net.WebSockets.WebSocketState.Open)
        {
            try
            {
                // CloseAsync waits for the server to echo the close frame.
                // Against a peer that holds the connection open but never
                // answers, CancellationToken.None hangs forever — bound the
                // close handshake (audit #57, C6).
                using var closeCts = new CancellationTokenSource(TimeSpan.FromSeconds(2));
                _webSocket.CloseAsync(WebSocketCloseStatus.NormalClosure,
                    "Client shutting down", closeCts.Token).Wait();
            }
            catch
            {
                // Server already gone or the close handshake timed out —
                // disposing the socket below tears the connection down.
            }
        }
        _webSocket?.Dispose();
        _httpClient.Dispose();

        _disposed = true;
    }
}

/// <summary>
/// Result of waiting for an action response from the server.
/// </summary>
public class ActionResponse
{
    public bool Accepted { get; set; }
    public bool Rejected { get; set; }
    public string Reason { get; set; } = string.Empty;

    /// <summary>
    /// The match ended (GAME_OVER event arrived on the WebSocket while
    /// waiting for the action verdict). The game loop must stop, not
    /// retry (audit #92).
    /// </summary>
    public bool GameOver { get; set; }
}
