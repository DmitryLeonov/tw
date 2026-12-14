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

    [Fact]
    public void WriteLine_LogWriteFailure_DegradesToConsoleOnly()
    {
        // A log path that was fine at Init can break later — disk full, file
        // removed, handle invalidated. The write used to travel out of the
        // caller: from GameLoop it became [FATAL] exit 1, from the WS
        // read-pump a lost connection, so a logging problem was paid for as
        // a game problem. The writer must degrade to console-only with one
        // stderr warning, like the Init fallback (AGENTS §12.3).
        //
        // /dev/full is the deterministic breaker: opening it succeeds and
        // every write fails with ENOSPC. Where the device does not exist
        // (Windows/macOS) the same contract is pinned by the source-hygiene
        // test below.
        const string fullDevice = "/dev/full";
        if (!File.Exists(fullDevice))
            return;

        var savedError = Console.Error;
        var stderr = new StringWriter();
        Console.SetError(stderr);
        try
        {
            Logger.Init(fullDevice);

            Logger.WriteLine("this line cannot reach the log file"); // must not throw
            Logger.WriteLine("console {0}", "still works");          // must not throw
        }
        finally
        {
            Console.SetError(savedError);
            Logger.Dispose();
        }

        Assert.Contains("log write failed", stderr.ToString());
    }

    [Fact]
    public void WriteLine_ReachesTheFileWriterOnlyThroughTheGuard()
    {
        // The behavioral pin above needs /dev/full, which only Linux has.
        // This source-hygiene check pins the same contract everywhere:
        // both WriteLine overloads must route the file write through the
        // guarded helper, no bare _fileWriter?.WriteLine may come back —
        // one unguarded call is enough for a disk error to kill the client.
        var source = File.ReadAllText(FindSourceFile("Logger.cs"));
        Assert.DoesNotContain("_fileWriter?.WriteLine", source);
        Assert.Contains("TryWriteToFile(value)", source);
        Assert.Contains("TryWriteToFile(line)", source);
    }

    private static string FindSourceFile(string relativePath)
    {
        // Test binaries live in Tests/bin/<cfg>/<tfm>/ — walk up until the
        // client source tree is found (same pattern as ProjectHygieneTests).
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir != null)
        {
            var candidate = Path.Combine(dir.FullName, relativePath);
            if (File.Exists(candidate))
                return candidate;
            dir = dir.Parent;
        }
        throw new FileNotFoundException(relativePath + " not found");
    }
}
