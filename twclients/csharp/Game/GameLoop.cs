using System.Diagnostics;
using System.Text.Json;
using TerritoryWars.Api;
using TerritoryWars.Models;
using TerritoryWars.Strategy;

namespace TerritoryWars.Game;

/// <summary>
/// The main game loop. Fetches observations, delegates to the strategy,
/// and submits actions each turn. Reconnects on WebSocket failure.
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
    /// Runs the game loop until the game ends or the cancellation token is triggered.
    /// </summary>
    public async Task RunAsync(CancellationToken ct)
    {
        Logger.WriteLine("[GAME] Starting game loop...");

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
                    break;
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
                    Logger.WriteLine("[GAME] GAME_OVER received via WebSocket");
                    var final = await _apiClient.GetObservationAsync(ct);
                    Logger.WriteLine($"[GAME] Game over! Final score: {final.Score}");
                    await PrintFinalLeaderboardAsync(ct);
                    break;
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
                break;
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
                    break;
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
                    break;
                }

                Logger.WriteLine("[GAME] Connection problem — attempting recovery...");
                try
                {
                    await _apiClient.ConnectWebSocketAsync(ct);
                    // Re-fetch observation to get current state
                    var observation = await _apiClient.GetObservationAsync(ct);
                    Logger.WriteLine($"[GAME] Reconnected at turn {observation.Turn}");
                    continue;
                }
                catch (OperationCanceledException)
                {
                    Logger.WriteLine("[GAME] Game loop cancelled.");
                    break;
                }
                catch (Exception reconnectEx)
                {
                    Logger.WriteLine($"[GAME] Reconnect failed ({reconnectEx.Message}), trying re-join...");
                    // Re-join with a fresh token (happens after game reset).
                    try
                    {
                        var joinResp = await _apiClient.JoinAsync(_apiClient.PlayerName, ct);
                        _apiClient.UpdateToken(joinResp.Token);
                        Logger.WriteLine($"[GAME] Re-joined game, player_id={joinResp.PlayerId}");
                        await _apiClient.ConnectWebSocketAsync(ct);
                        var observation = await _apiClient.GetObservationAsync(ct);
                        Logger.WriteLine($"[GAME] Reconnected at turn {observation.Turn}");
                        continue;
                    }
                    catch (OperationCanceledException)
                    {
                        Logger.WriteLine("[GAME] Game loop cancelled.");
                        break;
                    }
                    catch (Exception joinEx)
                    {
                        if (GameApiClient.IsFatalJoinError(joinEx.Message))
                        {
                            Logger.WriteLine("[GAME] Registration closed — game cannot continue, exiting");
                            break;
                        }
                        Logger.WriteLine($"[GAME] Re-join also failed: {joinEx.Message}");
                        // The backoff for this attempt was already charged
                        // above; the dial + re-join chain is one attempt
                        // (parity with Go's connectOrReconnect and Python's
                        // _recover, audit #140).
                        continue;
                    }
                }
            }
        }

        Logger.WriteLine("[GAME] Game loop finished.");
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
