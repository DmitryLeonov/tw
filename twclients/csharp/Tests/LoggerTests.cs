using Xunit;

namespace TerritoryWars.Tests;

/// <summary>
/// An unreachable log path must degrade to console-only with a warning on
/// stderr (AGENTS §12.1, the Go client's behaviour and wording), not throw
/// before the first log line. Logger.Init used to crash the process from
/// Directory.CreateDirectory or File.Open — a traceback for what is really
/// a degraded logging setup.
/// </summary>
// Shares the process-wide Logger with the GameLoopTests warning pin.
[Collection("LoggerState")]
public class LoggerTests
{
    [Fact]
    public void Init_UnreachableLogPath_DegradesWithoutThrowing()
    {
        var dir = Path.Combine(Path.GetTempPath(), "tw-logger-tests", Guid.NewGuid().ToString("N"));
        Directory.CreateDirectory(dir);
        try
        {
            var blocker = Path.Combine(dir, "blocked");
            File.WriteAllText(blocker, "not a directory");
            var logFile = Path.Combine(blocker, "bot.log"); // parent is a regular file

            Logger.Init(logFile); // must not throw

            Assert.False(File.Exists(logFile));
            Logger.WriteLine("console-only line"); // must not throw either
        }
        finally
        {
            try { Directory.Delete(dir, true); }
            catch (IOException) { /* leftovers in temp are harmless */ }
        }
    }
}
