using System.Diagnostics;
using System.Text.Json;
using TerritoryWars.Api;
using TerritoryWars.Models;
using TerritoryWars.Strategy;

namespace TerritoryWars.Game;

/// <summary>
/// The main game loop. Fetches observations, delegates to the strategy,
/// and submits actions each turn. Reconnects on WebSocket failure.
/// A game over does NOT end the client (twclients/AGENTS §13.4): the
/// final state is printed, then the loop waits for the server to reset
/// the match, re-joins per §13.2 and plays the next game.
/// </summary>
public class GameLoop
{
    /// <summary>
    /// Pause between failed reconnect attempts. All three reference
    /// clients use the same 2 s backoff (Go loop.go, Python game_loop.py)
    /// so that with the default max_retries=10 every client exits ~20 s
    /// after the server disappears — none of them can survive into the
    /// next server run. The old 5 s delay kept C# clients alive ~50 s
    /// while the Go/Python clients were already gone (audit #102).
    /// </summary>
    public static readonly TimeSpan DefaultReconnectDelay = TimeSpan.FromSeconds(2);

    private readonly GameApiClient _apiClient;
    private readonly IGameStrategy _strategy;
    private readonly int _maxRetries;
    private readonly TimeSpan _pollInterval = TimeSpan.FromSeconds(0.5);
    private readonly TimeSpan _reconnectDelay;

    public GameLoop(GameApiClient apiClient, IGameStrategy strategy, int maxRetries = 10,
        TimeSpan? reconnectDelay = null)
    {
        _apiClient = apiClient;
        _strategy = strategy;
        _maxRetries = maxRetries;
        _reconnectDelay = reconnectDelay ?? DefaultReconnectDelay;
    }

    /// <summary>
    /// Outcome of one match: it either ended with a game over (the client
    /// then waits for the next game, §13.4) or the client must stop —
    /// cancellation, a fatal join rejection or an exhausted reconnect
    /// budget (§13.1.5).
    /// </summary>
    private enum GameOutcome { Over, Stop }

    /// <summary>
    /// Runs the game loop across games until the cancellation token is
    /// triggered, a join is rejected fatally, or the reconnect budget is
    /// exhausted (the designed ~20 s stop after the server disappears).
    /// </summary>
    public async Task RunAsync(CancellationToken ct)
    {
        Logger.WriteLine("[GAME] Starting game loop...");

        while (!ct.IsCancellationRequested)
        {
            if (await PlayGameAsync(ct) == GameOutcome.Stop)
                break;

            // Game over — the final state was printed by PlayGameAsync.
            // Stay alive and wait for the server to reset the match.
            if (!await WaitForNextGameAsync(ct))
                break;
        }

        Logger.WriteLine("[GAME] Game loop finished.");
    }

    /// <summary>
    /// Plays one match: observe → decide → submit each turn, recovering
    /// the WebSocket on failures. Returns Over when the match ended,
    /// Stop when the client itself must finish. The reconnect budget is
    /// per game — a fresh game starts with a fresh connection (§13.4).
    /// </summary>
    private async Task<GameOutcome> PlayGameAsync(CancellationToken ct)
    {
        int reconnects = 0;
        int maxReconnects = _maxRetries;

        while (!ct.IsCancellationRequested)
        {
            try
            {
                // Fetch current observation
                var observation = await _apiClient.GetObservationAsync(ct);

                // Check if game is over
                if (observation.GameOver)
                {
                    Logger.WriteLine($"[GAME] Game over! Final score: {observation.Score}");
                    await PrintFinalLeaderboardAsync(ct);
                    return GameOutcome.Over;
                }

                Logger.WriteLine(
                    $"[GAME] Turn {observation.Turn} | Score: {observation.Score} | Energy: {observation.Energy}");

                // Turn 0 is the first playable turn: the engine accepts actions
                // for it even before the game starts (they wait in the action
                // queue until start). Do NOT wait for turn > 0 — that would
                // hand bots a free first turn (twclients/AGENTS §6).

                // Delegate to strategy to decide action
                var action = _strategy.Decide(observation);

                // Submit action via WebSocket — always, including pass.
                // The old code skipped the send for pass, so every pass
                // turn resolved only by the TurnDelay timeout and the
                // protocol diverged from the Go/Python clients, which
                // always submit (audit #50).
                var message = new ActionMessage
                {
                    Type = "ACTION",
                    Turn = observation.Turn,
                    Actions = new List<TerritoryWars.Models.Action> { action }
                };

                await _apiClient.SubmitActionAsync(message, ct);
                // Target is null for pass (audit #143) — print it the same
                // way whether the action came without a target or as pass.
                var target = action.Target is { } t ? $"({t.X}, {t.Y})" : "none";
                Logger.WriteLine($"[INFO] Submitted action: {action.Type} → {target}");

                // Wait for the server verdict on this submission (ERROR or
                // ACTION_ACCEPTED, matched by turn). Without the wait the
                // client never sees a message-level rejection — stale turn,
                // duplicate submit, queue overflow — and repeats the same
                // mistake every turn (audit #125 restored the wait after it
                // had been neutralised by stale events).
                var response = await _apiClient.WaitForActionResponseAsync(observation.Turn, ct);

                if (response.GameOver)
                {
                    // The server sends GAME_OVER over the WebSocket and no
                    // final OBSERVATION; detecting it here ends the game
                    // immediately instead of waiting out the response
                    // deadline (audit #92). Fetch the final state once for
                    // the score line, then print the leaderboard (#91).
                    // The client does NOT exit — RunAsync moves into the
                    // wait-for-next-game state (§13.4).
                    Logger.WriteLine("[GAME] GAME_OVER received via WebSocket");
                    var final = await _apiClient.GetObservationAsync(ct);
                    Logger.WriteLine($"[GAME] Game over! Final score: {final.Score}");
                    await PrintFinalLeaderboardAsync(ct);
                    return GameOutcome.Over;
                }

                if (response.Rejected)
                {
                    // Audit #93: do NOT re-decide and re-submit the same
                    // turn. Energy and board state are frozen until the
                    // turn resolves, so the server's verdict cannot change
                    // within the turn — an immediate resubmit is useless
                    // and, on a response timeout, degenerates into a hot
                    // submit→ERROR loop bounded only by the server's
                    // per-player pending-action cap. Parity with the
                    // Go/Python clients: exactly one submission per turn.
                    Logger.WriteLine(
                        $"[GAME] Action rejected: {response.Reason}. Waiting for turn {observation.Turn} to resolve...");
                }

                // Wait for turn resolution by polling observations.
                // Only proceed to the next turn once the turn number changes.
                int currentTurn = observation.Turn;
                while (observation.Turn == currentTurn && !observation.GameOver)
                {
                    await Task.Delay(_pollInterval, ct);
                    observation = await _apiClient.GetObservationAsync(ct);
                    if (observation.Turn != currentTurn)
                    {
                        Logger.WriteLine(
                            $"[GAME] Turn resolved: {currentTurn} → {observation.Turn} | Score: {observation.Score}");
                    }
                }
                reconnects = 0;
            }
            catch (OperationCanceledException)
            {
                Logger.WriteLine("[GAME] Game loop cancelled.");
                return GameOutcome.Stop;
            }
            catch (Exception ex)
            {
                Logger.WriteLine($"[GAME] Error in game loop: {ex.Message}");
                reconnects++;

                // Every failure goes through the same recovery and the same
                // cap. The old code only recovered for messages containing
                // "connection", and after StopGame GetObservationAsync throws
                // 401 (token invalidated) — no match, so the error fell
                // through to the retry delay and the client looped forever
                // without ever checking maxReconnects (audit #48).
                if (reconnects >= maxReconnects)
                {
                    Logger.WriteLine($"[GAME] Max reconnects reached ({maxReconnects}), stopping.");
                    return GameOutcome.Stop;
                }

                // Backoff parity (AGENTS §13.1.5, audit #140): the delay is
                // charged for every failed attempt, not only for a failed
                // re-join. Go sleeps after each failure before the next dial
                // (loop.go), Python sleeps in _recover between recovery
                // retries. Here the sleep sat in the re-join failure branch
                // only, so a server that accepts the WS upgrade while
                // everything else keeps failing (the audit #90 shape) reached
                // max_reconnects in milliseconds instead of ~20 s.
                try
                {
                    await Task.Delay(_reconnectDelay, ct);
                }
                catch (OperationCanceledException)
                {
                    Logger.WriteLine("[GAME] Game loop cancelled.");
                    return GameOutcome.Stop;
                }

                Logger.WriteLine("[GAME] Connection problem — attempting recovery...");
                try
                {
                    await RecoverConnectionAsync(ct);
                    // Re-fetch observation to get current state
                    var observation = await _apiClient.GetObservationAsync(ct);
                    Logger.WriteLine($"[GAME] Reconnected at turn {observation.Turn}");
                    continue;
                }
                catch (OperationCanceledException)
                {
                    Logger.WriteLine("[GAME] Game loop cancelled.");
                    return GameOutcome.Stop;
                }
                catch (GameOverFoundException found)
                {
                    // §13.4: the recovery path must land in the same state as
                    // the explicit game-over branch — print the final state and
                    // wait for the next match. Spending the reconnect budget on
                    // a match that is already over ends the client instead
                    // (audit #182).
                    Logger.WriteLine($"[GAME] Game over! Final score: {found.Observation.Score}");
                    await PrintFinalLeaderboardAsync(ct);
                    return GameOutcome.Over;
                }
                catch (FatalJoinRejectedException fatalEx)
                {
                    // §13.2: the server will not lift this verdict during the
                    // match, so the whole loop stops — retrying it with backoff
                    // only repeats the same rejection (audit #127).
                    Logger.WriteLine(
                        $"[GAME] Registration closed — game cannot continue, exiting: {fatalEx.Message}");
                    return GameOutcome.Stop;
                }
                catch (Exception recEx)
                {
                    Logger.WriteLine($"[GAME] Recovery failed: {recEx.Message}");
                    // The backoff for this attempt was already charged above;
                    // dial → state check → re-join is one attempt (parity with
                    // Go's connectOrReconnect and Python's _recover, #140).
                    continue;
                }
            }
        }

        return GameOutcome.Stop;
    }

    /// <summary>
    /// AGENTS §13.2: conditional re-join — the same flow as Go's
    /// connectOrReconnect and Python's _reconnect. A failed WS dial is decided
    /// by an HTTP state check with the CURRENT token, because during a match
    /// the server keeps a disconnected player registered with its token alive
    /// (twserver/AGENTS §15):
    ///   - the dial succeeds → recovered;
    ///   - the state check succeeds and reports game_over → the match ended
    ///     while the socket was down: its event loop is gone and the /ws
    ///     handshake is refused (api-spec §11), so report it and let
    ///     PlayGameAsync move into the wait-for-next-game state (§13.4);
    ///   - the state check succeeds and the match is running → the token is
    ///     alive, retry the dial with the SAME token. Re-joining here answers
    ///     "player name ... already registered" — fatal by §13.2 — and kills
    ///     the client after one recoverable disconnect (audit #47, #145);
    ///   - the state check fails (StopGame invalidated the token, or the
    ///     server is unreachable) → re-join for a fresh token and dial with it.
    /// Throws GameOverFoundException / FatalJoinRejectedException so the loop
    /// enters the matching state; any other error means "this attempt failed"
    /// and the caller charges the backoff and retries (§13.1.5).
    /// </summary>
    private async Task RecoverConnectionAsync(CancellationToken ct)
    {
        try
        {
            await _apiClient.ConnectWebSocketAsync(ct);
            return;
        }
        catch (OperationCanceledException)
        {
            throw;
        }
        catch (Exception dialEx)
        {
            Logger.WriteLine($"[GAME] Reconnect failed ({dialEx.Message}), checking state over HTTP...");
        }

        Observation state;
        try
        {
            state = await _apiClient.GetObservationAsync(ct);
        }
        catch (OperationCanceledException)
        {
            throw;
        }
        catch (Exception stateEx)
        {
            // The state check itself failed: the token was invalidated
            // (StopGame) or the server is unreachable — only now is a
            // re-join the right move.
            await RejoinAndDialAsync(ct, stateEx);
            return;
        }

        if (state.GameOver)
            throw new GameOverFoundException(state);

        // Token alive, match still running: the dial failure was transient —
        // retry the dial with the SAME token. A failure here propagates as a
        // failed attempt; re-joining instead would answer "already
        // registered" (audit #47, #145).
        Logger.WriteLine("[GAME] Token still valid, reconnecting with the existing token");
        await _apiClient.ConnectWebSocketAsync(ct);
    }

    /// <summary>
    /// Second half of §13.2: the state check with the current token failed, so
    /// the token is gone (StopGame invalidated it) or the server was restarted
    /// — take a fresh token with Join and dial with it. A fatal join verdict
    /// becomes FatalJoinRejectedException; anything else propagates as a
    /// failed attempt for the caller to retry after the backoff.
    /// </summary>
    private async Task RejoinAndDialAsync(CancellationToken ct, Exception stateError)
    {
        Logger.WriteLine($"[GAME] State check failed, re-joining for a fresh token: {stateError.Message}");
        try
        {
            var joinResp = await _apiClient.JoinAsync(_apiClient.PlayerName, ct);
            _apiClient.UpdateToken(joinResp.Token);
            Logger.WriteLine($"[GAME] Re-joined game, player_id={joinResp.PlayerId}");
        }
        catch (OperationCanceledException)
        {
            throw;
        }
        catch (Exception joinEx)
        {
            if (GameApiClient.IsFatalJoinError(joinEx.Message))
                throw new FatalJoinRejectedException(joinEx.Message, joinEx);
            // Transient join failure (network, timeout, 5xx): one failed
            // attempt, the caller backs off and retries — Python returns its
            // DISCONNECTED sentinel for the same case (audit #88).
            throw;
        }

        // Dial with the fresh token; a failure propagates as a failed attempt.
        await _apiClient.ConnectWebSocketAsync(ct);
    }

    /// <summary>
    /// The §13.2 state check found the match already finished. The
    /// observation travels with it so the caller can print the final state.
    /// </summary>
    private sealed class GameOverFoundException : Exception
    {
        public Observation Observation { get; }

        public GameOverFoundException(Observation observation)
            : base("game over detected via HTTP state")
        {
            Observation = observation;
        }
    }

    /// <summary>
    /// A join rejection the server will not lift for this match (§13.2). It
    /// must stop the whole game loop, not just this recovery attempt
    /// (audit #127).
    /// </summary>
    private sealed class FatalJoinRejectedException : Exception
    {
        public FatalJoinRejectedException(string message, Exception cause) : base(message, cause)
        {
        }
    }

    /// <summary>
    /// AGENTS §13.4: after a game over the client stays alive and waits
    /// for the server to reset the match (StopGame invalidates all tokens
    /// and reopens the join window, twserver/AGENTS §15). The HTTP state
    /// is polled every reconnect delay:
    ///   - state still game_over → the server is up, the operator simply
    ///     has not started the next game yet: keep waiting, the failure
    ///     budget is untouched;
    ///   - state check fails (token invalidated) → re-join for a fresh
    ///     token per §13.2; success means the next game window is open;
    ///   - a fatal join rejection or an exhausted failure budget stops
    ///     the client — a server process that disappears is still fatal
    ///     within max_retries×2 s ≈ 20 s (§13.1.5, audit #102).
    /// Returns true when the client may resume playing with the current token.
    /// </summary>
    private async Task<bool> WaitForNextGameAsync(CancellationToken ct)
    {
        Logger.WriteLine("[GAME] Waiting for the server to start the next game...");
        int failures = 0;

        while (!ct.IsCancellationRequested)
        {
            try
            {
                await Task.Delay(_reconnectDelay, ct);
            }
            catch (OperationCanceledException)
            {
                Logger.WriteLine("[GAME] Game loop cancelled.");
                return false;
            }

            Observation observation;
            try
            {
                observation = await _apiClient.GetObservationAsync(ct);
            }
            catch (OperationCanceledException)
            {
                Logger.WriteLine("[GAME] Game loop cancelled.");
                return false;
            }
            catch (Exception ex)
            {
                // Token no longer accepted (StopGame invalidated it) or the
                // server is unreachable — try a fresh join (§13.2).
                Logger.WriteLine($"[GAME] State check failed, re-joining for the next game: {ex.Message}");
                try
                {
                    var joinResp = await _apiClient.JoinAsync(_apiClient.PlayerName, ct);
                    _apiClient.UpdateToken(joinResp.Token);
                    Logger.WriteLine($"[GAME] Re-joined game, player_id={joinResp.PlayerId}");
                    // StopGame closed the old WebSocket — dial the fresh
                    // token's connection before resuming. A failed dial is
                    // not fatal here: PlayGameAsync's recovery path retries
                    // it with the new token.
                    try
                    {
                        await _apiClient.ConnectWebSocketAsync(ct);
                        Logger.WriteLine("[GAME] Reconnected to WebSocket for the next game");
                    }
                    catch (OperationCanceledException)
                    {
                        Logger.WriteLine("[GAME] Game loop cancelled.");
                        return false;
                    }
                    catch (Exception wsEx)
                    {
                        Logger.WriteLine($"[GAME] WebSocket connect failed after re-join: {wsEx.Message}");
                    }
                    return true;
                }
                catch (OperationCanceledException)
                {
                    Logger.WriteLine("[GAME] Game loop cancelled.");
                    return false;
                }
                catch (Exception joinEx)
                {
                    if (GameApiClient.IsFatalJoinError(joinEx.Message))
                    {
                        Logger.WriteLine("[GAME] Registration closed — game cannot continue, exiting");
                        return false;
                    }
                    Logger.WriteLine($"[GAME] Re-join also failed: {joinEx.Message}");
                    failures++;
                    if (failures >= _maxRetries)
                    {
                        Logger.WriteLine(
                            "[GAME] Max reconnects reached while waiting for the next game, stopping.");
                        return false;
                    }
                    continue;
                }
            }

            if (!observation.GameOver)
            {
                // Engine reset while our token stayed valid — resume.
                Logger.WriteLine($"[GAME] Match reset, resuming at turn {observation.Turn}");
                return true;
            }
            failures = 0; // the server is alive: waiting here is by design
        }

        return false;
    }

    /// <summary>
    /// Fetches and prints the final leaderboard (audit #91, parity with
    /// the Go/Python clients — GetLeaderboardAsync used to be dead code).
    /// A failed fetch must not abort the shutdown path.
    /// </summary>
    private async Task PrintFinalLeaderboardAsync(CancellationToken ct)
    {
        try
        {
            var data = await _apiClient.GetLeaderboardAsync(ct);
            // The dictionary values are JsonElement: the leaderboard is an
            // array of {player_id, score} entries (see docs/api-spec.md).
            if (data.TryGetValue("leaderboard", out var raw)
                && raw is JsonElement element
                && element.ValueKind == JsonValueKind.Array)
            {
                Logger.WriteLine("[GAME] --- Final Leaderboard ---");
                int rank = 1;
                foreach (var entry in element.EnumerateArray())
                {
                    var playerId = entry.TryGetProperty("player_id", out var id)
                        ? id.GetString() ?? "?" : "?";
                    var score = entry.TryGetProperty("score", out var s)
                        && s.TryGetInt32(out int v) ? v : 0;
                    Logger.WriteLine($"[GAME]   {rank}. {playerId}: score={score}");
                    rank++;
                }
            }
        }
        catch (Exception ex)
        {
            Logger.WriteLine($"[GAME] Could not fetch leaderboard: {ex.Message}");
        }
    }
}
