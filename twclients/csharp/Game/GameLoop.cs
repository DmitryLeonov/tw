using System.Threading.Channels;
using TerritoryWars.Api;
using TerritoryWars.Models;
using TerritoryWars.Strategy;

namespace TerritoryWars.Game;

/// <summary>
/// The main game loop of the canonical client scheme (twclients/AGENTS §6.1):
/// the WebSocket is the state channel, actions go out over the same
/// connection, and the strategy is called once per turn. HTTP is not a state
/// source — it stays for join, the recovery check, the single state slice
/// taken when the event stream goes silent, the final snapshot after
/// GAME_OVER and the leaderboard.
///
/// A game over does NOT end the client (§13.4): the final state is printed,
/// then the loop waits for the server to reset the match, re-joins per §13.2
/// and plays the next game.
/// </summary>
public class GameLoop
{
    /// <summary>
    /// Pause between failed reconnect attempts. All three reference
    /// clients use the same 2 s backoff (Go loop.go, Python game_loop.py)
    /// so that with the default max_retries=10 every client exits ~20 s
    /// after the server disappears — none of them can survive into the
    /// next server run. The old 5 s delay kept C# clients alive ~50 s
    /// while the Go/Python clients were already gone.
    /// </summary>
    public static readonly TimeSpan DefaultReconnectDelay = TimeSpan.FromSeconds(2);

    /// <summary>
    /// One wait for the next OBSERVATION on the state channel.
    ///
    /// The server broadcasts STILL_ALIVE every 3 s in every wait state — the
    /// registration window, a pause and the game itself
    /// (twserver/internal/server/round_manager.go) — so a healthy connection
    /// always has traffic. Silence for longer than this means the event
    /// channel stopped delivering even though the TCP socket may still look
    /// alive, and the loop switches to the HTTP state slice instead of waiting
    /// forever (§6.1). The same 10 s bounds the Go
    /// (defaultEventTimeout) and Python (EVENT_TIMEOUT_SECONDS) clients; the
    /// C# client used to spread the same budget over a 10 s response wait plus
    /// an unbounded 500 ms HTTP polling loop.
    /// </summary>
    public static readonly TimeSpan DefaultEventTimeout = TimeSpan.FromSeconds(10);

    private readonly GameApiClient _apiClient;
    private readonly IGameStrategy _strategy;
    private readonly int _maxRetries;
    private readonly TimeSpan _reconnectDelay;
    private readonly TimeSpan _eventTimeout;

    public GameLoop(GameApiClient apiClient, IGameStrategy strategy, int maxRetries = 10,
        TimeSpan? reconnectDelay = null, TimeSpan? eventTimeout = null)
    {
        _apiClient = apiClient;
        _strategy = strategy;
        _maxRetries = maxRetries;
        _reconnectDelay = reconnectDelay ?? DefaultReconnectDelay;
        _eventTimeout = eventTimeout ?? DefaultEventTimeout;
    }

    /// <summary>
    /// Outcome of one pass of the loop: the match ended with a game over (the
    /// client then waits for the next game, §13.4), the client stopped by
    /// design (cancellation or an exhausted reconnect budget, §13.1.5 — exit
    /// code 0), or the server returned a fatal join verdict (§13.2 — exit
    /// code 1, the same verdict in all three clients).
    /// </summary>
    public enum GameOutcome { Over, Stop, Fatal }

    /// <summary>
    /// How one pass over a single WebSocket connection ended: the match is
    /// over, the connection is gone (the caller runs the §13.2 recovery), or
    /// the application is stopping.
    /// </summary>
    private enum RunOutcome { Over, ConnectionLost, Cancelled }

    /// <summary>
    /// How the §13.4 wait for the next game ended: resume playing, stop the
    /// client cleanly (cancellation or an exhausted failure budget), or stop
    /// it on a fatal join verdict (§13.2).
    /// </summary>
    private enum WaitOutcome { Resume, Stop, Fatal }

    private sealed record RunResult(RunOutcome Outcome, Observation? Observation);

    /// <summary>
    /// Runs the game loop across games until the cancellation token is
    /// triggered, a join is rejected fatally, or the reconnect budget is
    /// exhausted (the designed ~20 s stop after the server disappears).
    /// The outcome decides the process exit code (see <see cref="GameOutcome"/>).
    /// </summary>
    public async Task<GameOutcome> RunAsync(CancellationToken ct)
    {
        Logger.WriteLine("[GAME] Starting game loop...");

        var outcome = GameOutcome.Stop;
        while (!ct.IsCancellationRequested)
        {
            outcome = await PlayGameAsync(ct);
            if (outcome != GameOutcome.Over)
                break;

            // Game over — the final state was printed by PlayGameAsync.
            // Stay alive and wait for the server to reset the match.
            outcome = await WaitForNextGameAsync(ct) switch
            {
                WaitOutcome.Resume => GameOutcome.Over,
                WaitOutcome.Fatal => GameOutcome.Fatal,
                _ => GameOutcome.Stop,
            };
            if (outcome != GameOutcome.Over)
                break;
        }

        Logger.WriteLine("[GAME] Game loop finished.");
        return outcome;
    }

    /// <summary>
    /// Plays one match: dial the state channel, then
    /// observe → decide → submit until the match ends. Returns Over when the
    /// match ended, Stop when the client itself must finish by design
    /// (cancellation or an exhausted reconnect budget) and Fatal when the
    /// server rejected the re-join (§13.2). The reconnect
    /// budget is per game — a fresh game starts with a fresh connection and a
    /// fresh budget (§13.4).
    /// </summary>
    private async Task<GameOutcome> PlayGameAsync(CancellationToken ct)
    {
        int reconnects = 0;
        int lastProgressTurn = -1;

        // The state channel carries the current state on every connection:
        // the server sends CONNECTED + OBSERVATION right after the handshake
        // (round_manager.Connect), so the match starts — and resumes after a
        // reconnect — without an HTTP read. Starting with no state is what
        // removes the client's second state source (§18.1).
        Observation? current = null;

        while (!ct.IsCancellationRequested)
        {
            WebSocketConnection connection;
            try
            {
                connection = await ConnectOrRecoverAsync(ct);
            }
            catch (OperationCanceledException)
            {
                Logger.WriteLine("[GAME] Game loop cancelled.");
                return GameOutcome.Stop;
            }
            catch (GameOverFoundException found)
            {
                // §13.4: the recovery path found the match already finished
                // (api-spec §11 refuses the WS handshake after a natural game
                // over). That is a game over, not a connection failure — the
                // wait-for-next-game state is RunAsync's job.
                await ReportGameOverAsync(found.Observation, ct);
                return GameOutcome.Over;
            }
            catch (FatalJoinRejectedException fatalEx)
            {
                // §13.2: the server will not lift this verdict during the
                // match, so the whole loop stops — retrying it with backoff
                // only repeats the same rejection. It is a fatal
                // verdict, not a clean stop: the process exits with 1.
                Logger.WriteLine(
                    $"[GAME] Registration closed — game cannot continue, exiting: {fatalEx.Message}");
                return GameOutcome.Fatal;
            }
            catch (Exception ex)
            {
                Logger.WriteLine($"[GAME] Failed to connect WebSocket: {ex.Message}");
                reconnects++;
                if (reconnects >= _maxRetries)
                {
                    Logger.WriteLine($"[GAME] Max reconnects reached ({_maxRetries}), stopping.");
                    // Budget exhaustion is the designed stop (§13.1.5), so it
                    // is a clean exit with code 0 in all three clients
                    return GameOutcome.Stop;
                }
                await DelayAsync(_reconnectDelay, ct);
                continue;
            }

            // The counter is NOT reset here. A server that accepts
            // the upgrade and immediately drops the socket used to reset it on
            // every dial, so max_reconnects was unreachable and the loop ran
            // forever. Only real progress (the turn advanced) resets it.

            var result = await RunOnConnectionAsync(connection, current, ct);
            if (result.Observation != null)
            {
                current = result.Observation;
                if (current.Turn > lastProgressTurn)
                {
                    reconnects = 0;
                    lastProgressTurn = current.Turn;
                }
            }

            switch (result.Outcome)
            {
                case RunOutcome.Over:
                    // GAME_OVER arrived before any state did and the final
                    // HTTP snapshot could not be read (the (null, true) pair
                    // from the GAME_OVER branch). The match still ended:
                    // Go synthesizes models.Observation{GameOver: true} and
                    // Python Observation.final_snapshot() to print the final
                    // report; skipping it here let the client slip into the
                    // wait-for-next-game state without ever announcing the
                    // end of the match or the leaderboard (§6.1 p.7).
                    if (current == null)
                        current = new Observation { GameOver = true };
                    await ReportGameOverAsync(current, ct);
                    return GameOutcome.Over;

                case RunOutcome.Cancelled:
                    Logger.WriteLine("[GAME] Game loop cancelled.");
                    return GameOutcome.Stop;
            }

            Logger.WriteLine("[GAME] Connection lost, will reconnect.");

            // Before reconnecting, run the §13.2 state check over HTTP: if the
            // match is over, this is a game over and not a connection failure
            // (§13.4 — the same waiting state as the explicit branch).
            try
            {
                var state = await _apiClient.GetObservationAsync(ct);
                if (state.GameOver)
                {
                    Logger.WriteLine("[GAME] Game over detected via HTTP state");
                    await ReportGameOverAsync(state, ct);
                    return GameOutcome.Over;
                }
            }
            catch (OperationCanceledException)
            {
                Logger.WriteLine("[GAME] Game loop cancelled.");
                return GameOutcome.Stop;
            }
            catch (Exception ex)
            {
                // Token invalidated or the server is unreachable — ConnectOrRecoverAsync
                // repeats the same check and re-joins when needed.
                Logger.WriteLine($"[GAME] State check before reconnect failed: {ex.Message}");
            }

            reconnects++;
            if (reconnects >= _maxRetries)
            {
                Logger.WriteLine($"[GAME] Max reconnects reached ({_maxRetries}), stopping.");
                return GameOutcome.Stop;
            }
            // Backoff parity with the connect-failure path: the
            // "connection lost" path used to hammer the server.
            await DelayAsync(_reconnectDelay, ct);
        }

        return GameOutcome.Stop;
    }

    /// <summary>
    /// Plays on one WebSocket connection until the match ends, the connection
    /// breaks or the application stops. The connection is closed on the way
    /// out, so a reconnect never leaves the previous socket half-alive.
    /// </summary>
    private async Task<RunResult> RunOnConnectionAsync(WebSocketConnection connection,
        Observation? current, CancellationToken ct)
    {
        try
        {
            // notBefore = -1 accepts the first observation of this connection
            // whatever its turn (the turn rule of §6.1 compares against it).
            int notBefore = -1;

            // submittedTurn enforces "one action per turn" (§6.1). A wait can
            // end with nothing new (paused match, waiting to start);
            // re-submitting then would push a second action for the same turn
            // into the server queue and earn an ERROR verdict for it.
            int submittedTurn = -1;

            while (!ct.IsCancellationRequested)
            {
                Observation? next;
                bool gameOver;
                try
                {
                    (next, gameOver) = await AwaitNextObservationAsync(connection, notBefore, ct);
                }
                catch (ConnectionLostException lost)
                {
                    Logger.WriteLine($"[GAME] {lost.Message}: {lost.InnerException?.Message}");
                    return new RunResult(RunOutcome.ConnectionLost, current);
                }
                catch (OperationCanceledException)
                {
                    return new RunResult(RunOutcome.Cancelled, current);
                }

                // The wait reports a lost connection by throwing and the end
                // of the match by gameOver=true; a null observation comes back
                // only together with gameOver=true (the GAME_OVER branch whose
                // final snapshot could not be read), so a null here is the
                // same end of the match without a snapshot to report. The
                // paused-match case never comes through here at all — it is
                // handled inside AwaitNextObservationAsync, which keeps
                // waiting on the same connection. Checking the null together
                // with gameOver is what lets the compiler see that the rest
                // of the loop only runs on a real observation.
                if (next == null || gameOver)
                    return new RunResult(RunOutcome.Over, next ?? current);

                if (next.Turn > notBefore)
                    notBefore = next.Turn;

                if (current != null && next.Turn != current.Turn)
                    Logger.WriteLine($"[GAME] Turn resolved: {current.Turn} → {next.Turn} | " +
                        $"Score: {next.Score}");

                current = next;
                Logger.WriteLine($"[GAME] Turn {current.Turn} | Score: {current.Score} | " +
                    $"Energy: {current.Energy}");

                if (current.GameOver)
                    return new RunResult(RunOutcome.Over, current);

                // Turn 0 is the first playable turn: the engine accepts actions
                // for it even before the game starts (they wait in the action
                // queue until start). Do NOT wait for turn > 0 — that would
                // hand bots a free first turn (twclients/AGENTS §6).
                if (current.Turn == submittedTurn)
                    continue;

                TerritoryWars.Models.Action action;
                try
                {
                    action = _strategy.Decide(current);
                }
                catch (OperationCanceledException)
                {
                    return new RunResult(RunOutcome.Cancelled, current);
                }
                catch (Exception ex)
                {
                    // A strategy failure is not a protocol event. It must not
                    // escape RunAsync: the test drives this path and
                    // expects the recovery branch plus the backoff to be
                    // charged, exactly like a network failure.
                    Logger.WriteLine($"[GAME] Strategy failed: {ex.Message}");
                    return new RunResult(RunOutcome.ConnectionLost, current);
                }

                // Submit action via WebSocket — always, including pass. The old
                // code skipped the send for pass, so every pass turn resolved
                // only by the TurnDelay timeout and the protocol diverged from
                // the Go/Python clients, which always submit.
                var message = new ActionMessage
                {
                    Type = "ACTION",
                    Turn = current.Turn,
                    Actions = new List<TerritoryWars.Models.Action> { action }
                };

                try
                {
                    await connection.SubmitActionAsync(message, ct);
                }
                catch (OperationCanceledException)
                {
                    return new RunResult(RunOutcome.Cancelled, current);
                }
                catch (Exception ex)
                {
                    Logger.WriteLine($"[GAME] Failed to submit action: {ex.Message}");
                    return new RunResult(RunOutcome.ConnectionLost, current);
                }

                submittedTurn = current.Turn;
                // Target is null for pass — print it the same way
                // whether the action came without a target or as pass.
                var target = action.Target is { } t ? $"({t.X}, {t.Y})" : "none";
                Logger.WriteLine($"[GAME] Turn {current.Turn}: submitted {action.Type} → {target}");

                if (!connection.IsAlive)
                {
                    // The read pump already noticed the peer is gone (its read
                    // deadline or a failed ping). Surface it now instead of
                    // waiting out the next event budget.
                    Logger.WriteLine("[GAME] WebSocket no longer usable.");
                    return new RunResult(RunOutcome.ConnectionLost, current);
                }
            }

            return new RunResult(RunOutcome.Cancelled, current);
        }
        finally
        {
            await connection.CloseAsync();
        }
    }

    /// <summary>
    /// The turn rule of the canonical scheme (§6.1): the next state is the
    /// first OBSERVATION event whose turn is greater than notBefore; with
    /// notBefore &lt; 0 (a fresh connection) any observation is accepted.
    ///
    /// Everything else the server pushes is an ordinary event, not a turn
    /// signal: STILL_ALIVE is the heartbeat, ACTION_ACCEPTED only says the
    /// action entered the turn's queue, TURN_RESOLVED announces the verdicts
    /// and the OBSERVATION that follows it, and ERROR is the verdict of one
    /// rejected action — the turn resolves on the server clock regardless, so
    /// none of them ends the wait.
    ///
    /// If the event stream stays silent for the event budget, exactly one HTTP
    /// state slice is taken — the fallback of §6.1, not a polling loop. A slice
    /// that fails means the peer is gone even though the socket looks alive:
    /// that is reported as a lost connection so the caller runs the §13.2
    /// recovery (the old HTTP-polling loop logged such failures
    /// and kept polling, which left the client a zombie on a half-open
    /// connection).
    ///
    /// Throws ConnectionLostException when the state channel stopped or the
    /// silence could not be resolved over HTTP, OperationCanceledException on
    /// application shutdown.
    /// </summary>
    private async Task<(Observation? Observation, bool GameOver)> AwaitNextObservationAsync(
        WebSocketConnection connection, int notBefore, CancellationToken ct)
    {
        while (true)
        {
            ServerEvent evt;
            using (var wait = CancellationTokenSource.CreateLinkedTokenSource(ct))
            {
                wait.CancelAfter(_eventTimeout);

                Observation? slice;
                try
                {
                    evt = await connection.Events.ReadAsync(wait.Token);
                }
                catch (OperationCanceledException) when (!ct.IsCancellationRequested)
                {
                    // The event stream is silent and the connection has not
                    // reported a failure: take one state slice (§6.1).
                    try
                    {
                        slice = await _apiClient.GetObservationAsync(ct);
                    }
                    catch (OperationCanceledException)
                    {
                        throw;
                    }
                    catch (Exception ex)
                    {
                        throw new ConnectionLostException(
                            "event stream silent and state check failed", ex);
                    }

                    if (slice.GameOver)
                        return (slice, true);
                    if (slice.Turn > notBefore)
                    {
                        Logger.WriteLine($"[GAME] State taken from the HTTP slice: turn {slice.Turn} " +
                            $"| Score: {slice.Score} (event budget {_eventTimeout.TotalSeconds:0}s)");
                        return (slice, false);
                    }
                    Logger.WriteLine("[GAME] Event stream silent, state unchanged — game may be " +
                        $"paused or waiting to start, continuing to wait (turn {slice.Turn})");
                    continue;
                }
                catch (ChannelClosedException)
                {
                    // The read pump ended: the socket is gone (its failure
                    // carries the reason) or the connection was closed.
                    throw new ConnectionLostException("event stream closed", connection.Failure);
                }
            }

            switch (evt.Type)
            {
                case "OBSERVATION":
                    if (evt.Observation == null)
                    {
                        Logger.WriteLine($"[GAME] OBSERVATION event without a payload (turn {evt.Turn})");
                        break;
                    }
                    if (evt.Observation.GameOver || evt.Observation.Turn > notBefore)
                        return (evt.Observation, evt.Observation.GameOver);

                    Logger.WriteLine($"[GAME] Observation for an already played turn ignored: " +
                        $"turn {evt.Observation.Turn}, waiting for {notBefore + 1}");
                    break;

                case "GAME_OVER":
                    // The event carries no observation (round_manager.broadcastGameOver),
                    // so this is the one place where the HTTP slice belongs to
                    // the normal path rather than to a fallback.
                    Logger.WriteLine($"[GAME] GAME_OVER received via WebSocket: {evt.Message}");
                    Observation? final;
                    try
                    {
                        final = await _apiClient.GetObservationAsync(ct);
                    }
                    catch (OperationCanceledException)
                    {
                        throw;
                    }
                    catch (Exception ex)
                    {
                        Logger.WriteLine($"[GAME] Final state unavailable: {ex.Message}");
                        final = null;
                    }
                    return (final, true);

                case "ERROR":
                    // A rejected action (stale turn, duplicate, not enough
                    // energy) must stay diagnosable: the loop logs every send,
                    // accepted or not.
                    Logger.WriteLine($"[GAME] Server rejected action (turn {evt.Turn}): {evt.Message}");
                    break;

                case "ACTION_ACCEPTED":
                    Logger.WriteLine($"[GAME] Action accepted (turn {evt.Turn})");
                    break;

                case "TURN_RESOLVED":
                    Logger.WriteLine($"[GAME] Turn {evt.Turn} resolved " +
                        $"({evt.Results?.Count ?? 0} results)");
                    break;

                case "STILL_ALIVE":
                    // Server heartbeat — proves the connection is alive, which
                    // is all the loop needs while the match is paused or not
                    // started (the receive above already restarted the event
                    // budget). Go and Python log it at debug level; the C#
                    // Logger has no level filter (§11.2), so it is not echoed
                    // at all — one line per 3 s per client would flood the
                    // log file.
                    break;

                default:
                    Logger.WriteLine($"[GAME] Event {evt.Type} (turn {evt.Turn})");
                    break;
            }
        }
    }

    /// <summary>
    /// Prints the final report of a finished match: score line plus
    /// leaderboard (GetLeaderboardAsync used to be dead code).
    /// </summary>
    private async Task ReportGameOverAsync(Observation observation, CancellationToken ct)
    {
        Logger.WriteLine($"[GAME] Game over! Final score: {observation.Score}");
        await PrintFinalLeaderboardAsync(ct);
    }

    /// <summary>
    /// AGENTS §13.2: conditional re-join — the same flow as Go's
    /// connectOrReconnect and Python's _reconnect. A failed WS dial is decided
    /// by an HTTP state check with the CURRENT token, because during a match
    /// the server keeps a disconnected player registered with its token alive
    /// (twserver/AGENTS §15):
    ///   - the dial succeeds → the connection is returned to the loop;
    ///   - the state check succeeds and reports game_over → the match ended
    ///     while the socket was down: its event loop is gone and the /ws
    ///     handshake is refused (api-spec §11), so GameOverFoundException is
    ///     thrown and PlayGameAsync moves into the wait-for-next-game state
    ///     (§13.4);
    ///   - the state check succeeds and the match is running → the token is
    ///     alive, retry the dial with the SAME token. Re-joining here answers
    ///     "player name ... already registered" — fatal by §13.2 — and kills
    ///     the client after one recoverable disconnect.
    ///   - the state check fails (StopGame invalidated the token, or the
    ///     server is unreachable) → re-join for a fresh token and dial with it.
    /// Throws GameOverFoundException / FatalJoinRejectedException so the loop
    /// enters the matching state; any other error means "this attempt failed"
    /// and the caller charges the backoff and retries (§13.1.5).
    /// </summary>
    private async Task<WebSocketConnection> ConnectOrRecoverAsync(CancellationToken ct)
    {
        Logger.WriteLine("[GAME] Connecting WebSocket...");
        try
        {
            var connection = await _apiClient.ConnectWebSocketAsync(ct);
            Logger.WriteLine("[GAME] WebSocket connected.");
            return connection;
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
            return await RejoinAndDialAsync(ct, stateEx);
        }

        if (state.GameOver)
            throw new GameOverFoundException(state);

        // Token alive, match still running: the dial failure was transient —
        // retry the dial with the SAME token. A failure here propagates as a
        // failed attempt; re-joining instead would answer "already
        // registered".
        Logger.WriteLine("[GAME] Token still valid, reconnecting with the existing token");
        return await _apiClient.ConnectWebSocketAsync(ct);
    }

    /// <summary>
    /// Second half of §13.2: the state check with the current token failed, so
    /// the token is gone (StopGame invalidated it) or the server was restarted
    /// — take a fresh token with Join and dial with it. JoinAsync adopts the
    /// new token and endpoint on the shared client (parity with Go and
    /// Python), so no separate UpdateToken call is needed and no throwaway
    /// API client is created per attempt (§9). A fatal join
    /// verdict becomes FatalJoinRejectedException; anything else propagates as
    /// a failed attempt for the caller to retry after the backoff.
    /// </summary>
    private async Task<WebSocketConnection> RejoinAndDialAsync(CancellationToken ct, Exception stateError)
    {
        Logger.WriteLine($"[GAME] State check failed, re-joining for a fresh token: {stateError.Message}");
        try
        {
            var joinResp = await _apiClient.JoinAsync(_apiClient.PlayerName, ct);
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
            // DISCONNECTED sentinel for the same case.
            throw;
        }

        // Dial with the fresh token; a failure propagates as a failed attempt.
        return await _apiClient.ConnectWebSocketAsync(ct);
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
    /// </summary>
    private sealed class FatalJoinRejectedException : Exception
    {
        public FatalJoinRejectedException(string message, Exception cause) : base(message, cause)
        {
        }
    }

    /// <summary>
    /// The state channel of the current connection stopped: the read pump
    /// ended, or the event stream went silent and the HTTP state slice failed
    /// with it (§6.1). The caller runs the §13.2 recovery.
    /// </summary>
    private sealed class ConnectionLostException : Exception
    {
        public ConnectionLostException(string message, Exception? cause) : base(message, cause)
        {
        }
    }

    /// <summary>
    /// Backoff that reports a user interrupt as a normal stop rather than an
    /// exception escaping the loop (§13.1.7).
    /// </summary>
    private async Task DelayAsync(TimeSpan delay, CancellationToken ct)
    {
        try
        {
            await Task.Delay(delay, ct);
        }
        catch (OperationCanceledException)
        {
            // The loop re-checks the token on its next iteration.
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
    ///   - a fatal join rejection stops the client with a fatal verdict; an
    ///     exhausted failure budget stops it cleanly — a server process that
    ///     disappears is still fatal within max_retries×2 s ≈ 20 s (§13.1.5,
    ///     §13.1.7 for the exit code).
    /// Returns Resume when the client may resume playing with the current token.
    /// The next match then dials its own WebSocket in PlayGameAsync: the state
    /// channel is always established by the loop, never by the caller.
    /// </summary>
    private async Task<WaitOutcome> WaitForNextGameAsync(CancellationToken ct)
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
                return WaitOutcome.Stop;
            }

            Observation observation;
            try
            {
                observation = await _apiClient.GetObservationAsync(ct);
            }
            catch (OperationCanceledException)
            {
                Logger.WriteLine("[GAME] Game loop cancelled.");
                return WaitOutcome.Stop;
            }
            catch (Exception ex)
            {
                // Token no longer accepted (StopGame invalidated it) or the
                // server is unreachable — try a fresh join (§13.2).
                Logger.WriteLine($"[GAME] State check failed, re-joining for the next game: {ex.Message}");
                try
                {
                    var joinResp = await _apiClient.JoinAsync(_apiClient.PlayerName, ct);
                    Logger.WriteLine($"[GAME] Re-joined game, player_id={joinResp.PlayerId}");
                    return WaitOutcome.Resume;
                }
                catch (OperationCanceledException)
                {
                    Logger.WriteLine("[GAME] Game loop cancelled.");
                    return WaitOutcome.Stop;
                }
                catch (Exception joinEx)
                {
                    if (GameApiClient.IsFatalJoinError(joinEx.Message))
                    {
                        Logger.WriteLine("[GAME] Registration closed — game cannot continue, exiting");
                        return WaitOutcome.Fatal;
                    }
                    Logger.WriteLine($"[GAME] Re-join also failed: {joinEx.Message}");
                    failures++;
                    if (failures >= _maxRetries)
                    {
                        Logger.WriteLine(
                            "[GAME] Max reconnects reached while waiting for the next game, stopping.");
                        return WaitOutcome.Stop;
                    }
                    continue;
                }
            }

            if (!observation.GameOver)
            {
                // Engine reset while our token stayed valid — resume.
                Logger.WriteLine($"[GAME] Match reset, resuming at turn {observation.Turn}");
                return WaitOutcome.Resume;
            }
            failures = 0; // the server is alive: waiting here is by design
        }

        return WaitOutcome.Stop;
    }

    /// <summary>
    /// Fetches and prints the final leaderboard (parity with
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
                && raw is System.Text.Json.JsonElement element
                && element.ValueKind == System.Text.Json.JsonValueKind.Array)
            {
                Logger.WriteLine("[GAME] --- Final Leaderboard ---");
                // The rank counts every entry in the server's list, skipped
                // ones included — same numbering as Go's i+1 and Python's
                // enumerate.
                int rank = 0;
                foreach (var entry in element.EnumerateArray())
                {
                    rank++;
                    // Parity with Go (skips non-object entries, defaults a
                    // malformed score) and Python (isinstance guard + .get):
                    // TryGetProperty throws on a non-object entry and
                    // GetString throws on a non-string player_id, and the
                    // outer catch turned that data problem into a truncated
                    // table plus a false "Could not fetch leaderboard".
                    if (entry.ValueKind != System.Text.Json.JsonValueKind.Object)
                        continue;
                    var playerId = "?";
                    if (entry.TryGetProperty("player_id", out var id))
                        playerId = id.ValueKind == System.Text.Json.JsonValueKind.String
                            ? id.GetString() ?? "?" : id.GetRawText();
                    // TryGetInt32 THROWS on a non-Number element (only the
                    // value range is tried, not the type), so the type is
                    // checked first: a string score must default to 0 like
                    // Go's failed float64 assertion, not fall into the outer
                    // catch as a fake fetch failure.
                    var score = entry.TryGetProperty("score", out var s)
                        && s.ValueKind == System.Text.Json.JsonValueKind.Number
                        && s.TryGetInt32(out int v) ? v : 0;
                    Logger.WriteLine($"[GAME]   {rank}. {playerId}: score={score}");
                }
            }
            else
            {
                // The request succeeded, so the silence is about the payload:
                // without this the client announces the final leaderboard and
                // then reports nothing at all — neither an error nor a
                // warning — when the response has no "leaderboard" key or
                // holds something other than a list (parity with Go's
                // "leaderboard response has no list").
                Logger.WriteLine("[GAME] Leaderboard response has no list");
            }
        }
        catch (Exception ex)
        {
            Logger.WriteLine($"[GAME] Could not fetch leaderboard: {ex.Message}");
        }
    }
}
