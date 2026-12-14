using Microsoft.Extensions.Configuration;

namespace TerritoryWars;

/// <summary>
/// Resolved client settings. Priority: CLI args > env vars (TERRITORYWARS_*,
/// added after the JSON source so they beat config.json) > config.json >
/// defaults (AGENTS §11.4).
/// </summary>
public sealed class ClientConfig
{
    public required string ServerUrl { get; init; }
    public required string PlayerName { get; init; }
    public required string Strategy { get; init; }
    public int HttpTimeoutSeconds { get; init; }
    public int MaxRetries { get; init; }
    public string? LogsDir { get; init; }

    /// <summary>Log file path (logs_dir/player_name.log) or null when disabled.</summary>
    public string? LogFilePath =>
        string.IsNullOrWhiteSpace(LogsDir) ? null : Path.Combine(LogsDir, $"{PlayerName}.log");

    /// <summary>
    /// Keys the config file carried but the loader could not use — each one
    /// kept its default and reports itself here, the same contract as the Go
    /// client's Config.Warnings. Program.cs writes them to the log after the
    /// dual writer opens.
    /// </summary>
    public IReadOnlyList<string> Warnings { get; init; } = System.Array.Empty<string>();
}

/// <summary>
/// Builds a <see cref="ClientConfig"/> from an IConfiguration source stack
/// (config.json + TERRITORYWARS_* env vars) plus optional CLI overrides.
/// Invalid or non-numeric numeric settings fall back to defaults instead of
/// crashing the client (same policy as the Go client's config loader).
/// </summary>
public static class ConfigLoader
{
    public const string DefaultServerUrl = "http://127.0.0.1:8080";
    public const string DefaultPlayerName = "StudentBot";
    public const string DefaultStrategy = "Simple";
    public const int DefaultHttpTimeoutSeconds = 10;
    public const int DefaultMaxRetries = 10;

    /// <summary>
    /// Source stack for one run: the config file plus TERRITORYWARS_* env
    /// vars, and whether the config file itself was found — Program.cs turns
    /// a missing file into a warning (§11.4), so the loader and the warning
    /// must look at the same file.
    /// </summary>
    public sealed record ConfigSources(IConfiguration Configuration, bool ConfigFileFound);

    /// <summary>
    /// Builds the source stack for the path given by --config. The path is
    /// resolved once (<see cref="ResolveConfigPath"/>) and the same resolved
    /// value feeds the JSON source and the "was the file found" answer, so
    /// the settings and the warning about a missing file can never come from
    /// two different files (AGENTS §11.4).
    /// </summary>
    public static ConfigSources LoadSources(string configPath)
    {
        // A blank --config value is not a path: AddJsonFile("") throws
        // "File path must be a non-empty string", so `--config ""` died
        // with exit 1 while `--config "   "` warned and started on the
        // defaults. §11.4 makes a missing config file defaults + warning,
        // so a blank path gets the same treatment as a mistyped one:
        // no JSON source, ConfigFileFound=false, and Program.cs prints
        // the existing "config file ... not found" notice.
        if (string.IsNullOrWhiteSpace(configPath))
        {
            return new ConfigSources(new ConfigurationBuilder()
                .AddEnvironmentVariables(prefix: "TERRITORYWARS_")
                .Build(), false);
        }
        var resolved = ResolveConfigPath(configPath);
        var configuration = new ConfigurationBuilder()
            .AddJsonFile(resolved, optional: true, reloadOnChange: true)
            .AddEnvironmentVariables(prefix: "TERRITORYWARS_")
            .Build();
        return new ConfigSources(configuration, File.Exists(resolved));
    }

    /// <summary>
    /// Turns the --config path into an absolute one anchored at the current
    /// directory — the anchor the Go (os.Open) and Python (open) clients use.
    /// ConfigurationBuilder anchors a relative path at AppContext.BaseDirectory,
    /// where the project keeps its own copy of config.json, while File.Exists
    /// anchors it at the current directory: the same --config value was read
    /// from one place and checked in another, so a relative path that exists
    /// in the current directory was silently replaced by the copy next to the
    /// executable with no warning at all.
    /// A malformed path is returned unchanged; the caller then reports the
    /// file as missing instead of throwing during startup.
    /// </summary>
    public static string ResolveConfigPath(string configPath)
    {
        try
        {
            return Path.GetFullPath(configPath);
        }
        catch (ArgumentException)
        {
            return configPath;
        }
    }

    public static ClientConfig Load(
        IConfiguration configuration,
        string? cliServerUrl = null,
        string? cliPlayerName = null,
        string? cliStrategy = null)
    {
        // A numeric key that decodes to a bad value keeps its default — but
        // the substitution must not be silent: Go reports every replaced key
        // through Config.Warnings and Python warns in _positive_number, while
        // here a typo like "MaxRetries": 0 used to change the client's
        // behaviour with no trace at all.
        var warnings = new List<string>();
        return new ClientConfig
        {
            ServerUrl = WithFallback(cliServerUrl, WithFallback(configuration["ServerUrl"], DefaultServerUrl)),
            PlayerName = WithFallback(cliPlayerName, WithFallback(configuration["PlayerName"], DefaultPlayerName)),
            Strategy = WithFallback(cliStrategy, WithFallback(configuration["Strategy"], DefaultStrategy)),
            HttpTimeoutSeconds = ParsePositiveInt(configuration["HttpTimeoutSeconds"], DefaultHttpTimeoutSeconds, "HttpTimeoutSeconds", warnings),
            MaxRetries = ParsePositiveInt(configuration["MaxRetries"], DefaultMaxRetries, "MaxRetries", warnings),
            LogsDir = configuration["LogsDir"],
            Warnings = warnings,
        };
    }

    // Empty or whitespace-only values fall back like null ones: Go's
    // config.Load "applies defaults for empty fields" and Python matches it.
    // A bare ?? let "ServerUrl": "" through — an empty strategy then exits 1
    // ("Unknown strategy"), an empty server breaks the Uri, an empty player
    // name registers a 409.
    private static string WithFallback(string? value, string fallback) =>
        string.IsNullOrWhiteSpace(value) ? fallback : value;

    private static int ParsePositiveInt(string? value, int fallback, string key, List<string> warnings)
    {
        if (int.TryParse(value, out var parsed) && parsed > 0)
            return parsed;
        // A key the file never carried is not a substitution worth
        // reporting; a key whose value could not be used is.
        if (!string.IsNullOrWhiteSpace(value))
            warnings.Add($"config key {key} = \"{value}\" is not a positive integer — using the default {fallback}");
        return fallback;
    }
}
