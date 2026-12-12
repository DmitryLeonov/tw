using System.Runtime.InteropServices;

namespace TerritoryWars;

/// <summary>
/// Routes OS signals to the same CancellationTokenSource as Ctrl+C.
///
/// twclients/AGENTS §13.1.7 pins SIGTERM as a documented stop path with
/// exit code 0 — run.sh stops clients with `kill` (SIGTERM). Before the
/// fix only Console.CancelKeyPress (Ctrl+C) was handled, so SIGTERM hit
/// the default disposition: the process died with status 143, without
/// closing connections or flushing the log file (audit #139).
/// </summary>
public static class ShutdownSignals
{
    /// <summary>
    /// Registers a SIGTERM handler that cancels <paramref name="cts"/>.
    /// ctx.Cancel = true suppresses the default kill so the game loop can
    /// unwind through the same cancellation path as Ctrl+C. On platforms
    /// without SIGTERM (Windows) Create returns null — nothing to do.
    /// The caller must dispose the returned registration on exit.
    /// </summary>
    public static IDisposable? RegisterTer(CancellationTokenSource cts)
    {
        return PosixSignalRegistration.Create(PosixSignal.SIGTERM, ctx =>
        {
            Logger.WriteLine("\n[SIGTERM] Shutting down...");
            ctx.Cancel = true;
            cts.Cancel();
        });
    }
}
