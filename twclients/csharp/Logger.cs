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
            _fileWriter?.WriteLine(value);
        }
    }

    public static void WriteLine(string format, params object?[] args)
    {
        var line = string.Format(format, args);
        lock (_lock)
        {
            Console.WriteLine(line);
            _fileWriter?.WriteLine(line);
        }
    }

    public static void Dispose()
    {
        lock (_lock)
        {
            _fileWriter?.Dispose();
            _fileWriter = null;
        }
    }
}
