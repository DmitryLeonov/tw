using System.Net.WebSockets;
using System.Text;
using System.Text.Json;
using TerritoryWars.Models;

namespace TerritoryWars.Api;

/// <summary>
/// HTTP binding of the canonical client scheme (twclients/AGENTS §6.1): join,
/// the state slice used by recovery and the final snapshot, and the
/// leaderboard. The state channel itself is the WebSocket
/// (<see cref="WebSocketConnection"/>), not these endpoints — the old
/// per-turn GetObservationAsync polling was removed by the refactoring.
/// </summary>
public class GameApiClient : IDisposable
{
    private readonly HttpClient _httpClient;
    private readonly TimeSpan _httpTimeout;
    private string _token;
    private readonly string _baseUrl;
    private string _playerName;

    // WebSocket endpoint reported by the server in the join response. The
    // server owns this path (api-spec §3); hardcoding "/ws" broke clients
    // against a server configured with a different endpoint
    // Go stores JoinResponse.WebsocketURL and Python keeps
    // GameApiClient.websocket_url, both fall back to "/ws" when the field
    // is empty.
    private string _wsPath;
    private WebSocketConnection? _wsConnection;
    private bool _disposed;

    public GameApiClient(string baseUrl, string token, int timeoutSeconds, string playerName,
        string? websocketUrl = null)
    {
        _baseUrl = baseUrl.TrimEnd('/');
        _token = token;
        // Real player name is required: GameLoop uses it for re-joining
        // with a fresh token after the server invalidated the old one.
        _playerName = playerName;
        // Endpoint from the join response that created this client. Program.cs
        // joins through JoinAsync on this same client, so the parameter is
        // only a fallback for callers that already hold a join response
        // (empty value falls back to "/ws" at dial time).
        _wsPath = string.IsNullOrWhiteSpace(websocketUrl) ? "/ws" : websocketUrl!;

        _httpTimeout = TimeSpan.FromSeconds(timeoutSeconds);
        _httpClient = new HttpClient
        {
            Timeout = _httpTimeout
        };
        // No DefaultRequestHeaders.Authorization: the join request must go
        // without credentials (parity with Go's Join and Python's register —
        // Go builds the request without the header, Python's httpx client has
        // no default auth). A default header would ride along on every
        // re-join and leak the token the server just invalidated. Bearer
        // tokens are set per request instead.
    }

    /// <summary>
    /// Builds a request carrying the current bearer token. Only the endpoints
    /// that authenticate (state, leaderboard) use it — join does not.
    /// </summary>
    private HttpRequestMessage AuthenticatedRequest(HttpMethod method, string path)
    {
        var request = new HttpRequestMessage(method, $"{_baseUrl}{path}");
        request.Headers.Authorization =
            new System.Net.Http.Headers.AuthenticationHeaderValue("Bearer", _token);
        return request;
    }

    /// <summary>
    /// Player name used for re-joining after a game reset.
    /// </summary>
    public string PlayerName => _playerName;

    /// <summary>
    /// Fetches the current game state observation from the server.
    /// </summary>
    public async Task<Observation> GetObservationAsync(CancellationToken ct)
    {
        try
        {
            var response = await _httpClient.SendAsync(
                AuthenticatedRequest(HttpMethod.Get, "/api/v1/state"), ct);

            response.EnsureSuccessStatusCode();

            var json = await response.Content.ReadAsStringAsync(ct);
            return JsonSerializer.Deserialize<Observation>(json, Wire.ReceiveOptions)
                   ?? throw new InvalidOperationException(
                       "Server returned null observation.");
        }
        catch (HttpRequestException ex)
        {
            Logger.WriteLine($"[ERROR] HTTP request failed: {ex.Message}");
            throw;
        }
        catch (TaskCanceledException) when (!ct.IsCancellationRequested)
        {
            // HttpClient reports its Timeout as TaskCanceledException, which
            // derives from OperationCanceledException — and GameLoop reads
            // OCE as «stop the client» (exit 0). A slow server is a
            // connection failure, not a shutdown (AGENTS §13.1.8 formulates
            // the same rule for the WS handshake): report it as
            // TimeoutException so the existing recovery branches
            // (catch Exception) retry through the reconnect budget. A real
            // cancellation still propagates as OCE.
            Logger.WriteLine("[ERROR] Request timed out.");
            throw new TimeoutException(
                $"HTTP request timed out after {_httpTimeout.TotalSeconds:F0}s");
        }
    }

    /// <summary>
    /// Fetches the current leaderboard from the server.
    /// </summary>
    public async Task<Dictionary<string, object>> GetLeaderboardAsync(
        CancellationToken ct)
    {
        try
        {
            var response = await _httpClient.SendAsync(
                AuthenticatedRequest(HttpMethod.Get, "/api/v1/leaderboard"), ct);

            response.EnsureSuccessStatusCode();

            var json = await response.Content.ReadAsStringAsync(ct);
            var result = JsonSerializer.Deserialize<
                Dictionary<string, object>>(json, Wire.ReceiveOptions)
                ?? throw new InvalidOperationException(
                    "Server returned null leaderboard.");
            return result;
        }
        catch (HttpRequestException ex)
        {
            Logger.WriteLine($"[ERROR] Leaderboard request failed: {ex.Message}");
            throw;
        }
        catch (TaskCanceledException) when (!ct.IsCancellationRequested)
        {
            // Same conversion as GetObservationAsync: an HttpClient timeout
            // is a connection failure (TimeoutException), not a shutdown
            // (OCE), so the wait-for-next-game loop keeps waiting instead of
            // ending the client (AGENTS §13.1.8).
            Logger.WriteLine("[ERROR] Leaderboard request timed out.");
            throw new TimeoutException(
                $"Leaderboard request timed out after {_httpTimeout.TotalSeconds:F0}s");
        }
    }

    /// <summary>
    /// Registers a player with the server and returns the join response.
    /// </summary>
    public async Task<JoinResponse> JoinAsync(string playerName,
        CancellationToken ct)
    {
        var payload = new { name = playerName };
        var json = JsonSerializer.Serialize(payload, Wire.SendOptions);
        var content = new StringContent(json, Encoding.UTF8,
            "application/json");

        // Join carries no Authorization header on purpose (parity with Go's
        // Join and Python's register): a re-join happens exactly when the old
        // token was invalidated, and sending it would leak a revoked
        // credential.
        var request = new HttpRequestMessage(HttpMethod.Post, $"{_baseUrl}/api/v1/join")
        {
            Content = content
        };
        JoinResponse join;
        try
        {
            var response = await _httpClient.SendAsync(request, ct);
            var responseJson = await response.Content.ReadAsStringAsync(ct);
            join = ParseJoinResponse((int)response.StatusCode, responseJson);
        }
        catch (TaskCanceledException) when (!ct.IsCancellationRequested)
        {
            // Same conversion as the other endpoints: an HttpClient timeout
            // is a TimeoutException (retryable connection failure), not an
            // OperationCanceledException — GameLoop reads OCE as «stop the
            // client», so a slow server during a re-join would end the
            // client instead of burning one reconnect-budget attempt
            // (AGENTS §13.2: timeouts are not fatal, re-join repeats).
            Logger.WriteLine("[ERROR] Join request timed out.");
            throw new TimeoutException(
                $"Join request timed out after {_httpTimeout.TotalSeconds:F0}s");
        }

        // The server names the WebSocket endpoint it serves (api-spec §3) —
        // remember it for ConnectWebSocketAsync instead of assuming "/ws"
        // (parity with Go's c.wsURL and Python's self.websocket_url: the
        // join response always wins, an empty value falls back to "/ws" at
        // dial time).
        //
        // A successful join also adopts the new token on this client, so the
        // recovery path needs no separate UpdateToken round-trip: every later
        // authenticated call picks the new bearer up through
        // AuthenticatedRequest (parity with Go's Join and Python's register).
        // A failed join leaves token and endpoint untouched.
        _wsPath = join.WebsocketUrl;
        _token = join.Token;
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
    /// (parity with Go and Python).
    /// </summary>
    public static JoinResponse ParseJoinResponse(int statusCode, string body)
    {
        if (statusCode != 200 && statusCode != 201)
        {
            throw new InvalidOperationException(
                $"join failed with status {statusCode}: {body}");
        }

        return JsonSerializer.Deserialize<JoinResponse>(body, Wire.ReceiveOptions)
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
        message.Contains("game already started") ||
        message.Contains("removed by the operator");

    /// <summary>
    /// Establishes the WebSocket that carries the state channel and the
    /// actions (twclients/AGENTS §6.1) and returns its binding. The game loop
    /// owns the returned connection and closes it when the connection is
    /// replaced or the game ends; the client keeps the reference only to
    /// release it on Dispose.
    /// </summary>
    public async Task<WebSocketConnection> ConnectWebSocketAsync(CancellationToken ct)
    {
        // Release the previous connection before creating the new one: only
        // the newest one is reachable from Dispose, so every reconnect used
        // to leave the abandoned socket (and its TCP descriptor) open until
        // the finalizer ran.
        if (_wsConnection != null)
        {
            try
            {
                _wsConnection.Dispose();
            }
            catch (Exception ex)
            {
                // Best effort: the connection is unreachable either way.
                Logger.WriteLine($"[WS] Previous connection teardown: {ex.Message}");
            }
            _wsConnection = null;
        }

        var wsBase = _baseUrl.Replace("http://", "ws://").Replace("https://", "wss://");
        wsBase = wsBase.TrimEnd('/');

        // Endpoint from the join response, not a hardcoded "/ws"
        // (api-spec §3). Normalised as in Go (client.go) and Python
        // (_build_ws_url): empty falls back to "/ws", a leading slash is
        // added when the server reports a bare path.
        var wsPath = string.IsNullOrWhiteSpace(_wsPath) ? "/ws" : _wsPath;
        if (!wsPath.StartsWith("/", StringComparison.Ordinal))
        {
            wsPath = "/" + wsPath;
        }

        var wsUri = $"{wsBase}{wsPath}?token={_token}";

        var socket = new ClientWebSocket();

        // Keepalive parity (§13.3): ClientWebSocket pings at
        // KeepAliveInterval and answers the server's pings, but the library
        // default is 30 s while the Go and Python clients ping every 20 s.
        // The interval is therefore set explicitly, and WebSocketConnection
        // adds the matching read deadline so a peer that stops answering is
        // detected instead of leaving the loop waiting forever.
        socket.Options.KeepAliveInterval = WebSocketConnection.WsPingInterval;

        // The handshake gets its own deadline (AGENTS §9 «использовать
        // таймауты сетевых операций»): the caller's token has no
        // deadline, so a server that accepts the TCP connection but never
        // completes the upgrade hung the client forever. Go sets
        // Dialer.HandshakeTimeout and Python relies on websockets'
        // open_timeout — C# bounds the handshake with the same http_timeout
        // value used for the HTTP calls.
        using (var handshakeCts = CancellationTokenSource.CreateLinkedTokenSource(ct))
        {
            handshakeCts.CancelAfter(_httpTimeout);
            try
            {
                await socket.ConnectAsync(new Uri(wsUri), handshakeCts.Token);
            }
            catch (OperationCanceledException) when (!ct.IsCancellationRequested)
            {
                // The deadline expired — the application is not shutting
                // down. Report it as a connection failure (not as a
                // cancellation: GameLoop treats OperationCanceledException as
                // «stop the client») so the recovery/backoff path handles it
                // like any other dial error.
                socket.Abort();
                socket.Dispose();
                throw new TimeoutException(
                    $"WebSocket handshake timed out after {_httpTimeout.TotalSeconds:F0}s");
            }
            catch
            {
                socket.Abort();
                socket.Dispose();
                throw;
            }
        }

        Logger.WriteLine("[INFO] WebSocket connected.");

        // The binding starts the read pump: every server frame becomes a
        // ServerEvent on its channel, and the events of a previous connection
        // cannot leak into this one because this connection owns a fresh
        // channel (the old shared queue had to be drained).
        _wsConnection = new WebSocketConnection(socket);
        return _wsConnection;
    }

    /// <summary>
    /// Disposes the WebSocket connection and HttpClient.
    /// </summary>
    public void Dispose()
    {
        if (_disposed) return;

        // No close handshake here: this runs on the application-exit path,
        // and waiting for a peer that never answers the close frame used to
        // hang Dispose forever. WebSocketConnection.
        // Dispose aborts the socket instead; the loop's normal exit path
        // calls CloseAsync, which does send the close frame under a deadline.
        _wsConnection?.Dispose();
        _wsConnection = null;
        _httpClient.Dispose();

        _disposed = true;
    }
}
