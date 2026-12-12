using System.Runtime.InteropServices;
using TerritoryWars;
using Xunit;

namespace TerritoryWars.Tests;

/// <summary>
/// SIGTERM is the launcher's stop path (run.sh sends `kill`), and
/// AGENTS §13.1.7 pins it to a graceful exit with code 0. Before the
/// fix only Ctrl+C was handled: SIGTERM hit the default disposition and
/// killed the process (143) without closing connections or flushing the
/// log (audit #139).
/// </summary>
public class SignalTests
{
    private const int SigTerm = 15;

    [DllImport("libc", SetLastError = true)]
    private static extern int kill(int pid, int sig);

    [Fact]
    public void SigTerm_CancelsToken_InsteadOfKillingProcess()
    {
        using var cts = new CancellationTokenSource();
        using var registration = ShutdownSignals.RegisterTer(cts);

        if (!OperatingSystem.IsLinux() && !OperatingSystem.IsMacOS())
        {
            // Windows has no SIGTERM: Create returns null, nothing to wire.
            Assert.Null(registration);
            return;
        }

        Assert.NotNull(registration);

        var cancelled = new ManualResetEventSlim(false);
        using var link = cts.Token.Register(() => cancelled.Set());

        Assert.Equal(0, kill(Environment.ProcessId, SigTerm));

        // With the fix the handler cancels the token and suppresses the
        // default disposition (the test host survives). Without it the
        // signal kills the process and the test run dies with 143.
        Assert.True(
            cancelled.Wait(TimeSpan.FromSeconds(5)),
            "SIGTERM did not cancel the cancellation token");
    }
}
