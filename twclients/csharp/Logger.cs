using System.Text;

namespace TerritoryWars;

/// <summary>
/// Shared dual writer for Console + optional log file.
/// Set LogFile path via Init() before use.
/// </summary>
public static class Logger
{
    private static readonly object _lock = new();
    private static StreamWriter? _fileWriter;

    public static void Init(string? logFile = null)
    {
        if (string.IsNullOrWhiteSpace(logFile))
            return;

        // An unreachable log path must not kill the client. The Go client
        // warns on stderr and keeps running console-only (AGENTS §12.1);
        // CreateDirectory/File.Open used to throw before the first log
        // line — a crash for what is really a degraded logging setup.
        // The warnings mirror the Go client's wording.
        var dir = Path.GetDirectoryName(logFile);
        if (!string.IsNullOrWhiteSpace(dir))
        {
            try
            {
                Directory.CreateDirectory(dir);
            }
            catch (Exception ex)
            {
                Console.Error.WriteLine($"Warning: cannot create log directory {dir}: {ex.Message}");
            }
        }

        try
        {
            _fileWriter = new StreamWriter(File.Open(logFile, FileMode.Append, FileAccess.Write, FileShare.Read))
            {
                AutoFlush = true
            };
        }
        catch (Exception ex)
        {
            _fileWriter = null;
            Console.Error.WriteLine($"Warning: cannot open log file {logFile}: {ex.Message}");
        }
    }

    public static void WriteLine(string? value = null)
    {
        lock (_lock)
        {
            Console.WriteLine(value);
            TryWriteToFile(value);
        }
    }

    /// <summary>
    /// Extends Init's fallback to failures that appear after startup: a log
    /// write that throws (disk full, file removed, handle invalidated) must
    /// not travel out of the caller — from GameLoop it becomes [FATAL] exit
    /// 1, from the WS read-pump it is reported as a lost connection, and in
    /// both cases a logging problem is paid for as a game problem. Warn on
    /// stderr and degrade to console-only, the same shape as the
    /// unreachable-logs_dir fallback (AGENTS §12.3; Go and Python never
    /// surface writer errors either). Caller must hold _lock.
    /// </summary>
    private static void TryWriteToFile(string? line)
    {
        if (_fileWriter == null)
            return;
        try
        {
            _fileWriter.WriteLine(line);
        }
        catch (Exception ex)
        {
            // The handle is broken beyond this line: drop the writer so the
            // warning is printed once, not on every log call. Dispose is
            // best effort — it usually throws for the same reason.
            try
            {
                _fileWriter.Dispose();
            }
            catch
            {
                // Already degraded to console-only.
            }

            _fileWriter = null;
            Console.Error.WriteLine(
                $"Warning: log write failed, continuing console-only: {ex.Message}");
        }
    }

    public static void Dispose()
    {
        lock (_lock)
        {
            if (_fileWriter == null)
                return;
            // The guard lives here, not at the call site: StreamWriter.Dispose
            // flushes, so a handle broken after the last write (disk full,
            // file removed) throws from Dispose itself. An unhandled throw at
            // the end of Main would turn a clean exit into a crash and hide
            // the exit code — the writer is AutoFlush, every line already
            // reached the file, so this is a warning, not a failure.
            try
            {
                _fileWriter.Dispose();
            }
            catch (Exception ex)
            {
                Console.Error.WriteLine($"Warning: closing the log file failed: {ex.Message}");
            }
            _fileWriter = null;
        }
    }
}
