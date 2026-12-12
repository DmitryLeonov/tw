using Microsoft.Extensions.Configuration;

namespace TerritoryWars;

/// <summary>
/// Resolved client settings. Priority: CLI args > config.json / env vars >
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
}

/// <summary>
/// Builds a <see cref="ClientConfig"/> from an IConfiguration source stack
/// (config.json + TERRITORYWARS_* env vars) plus optional CLI overrides.
/// Invalid or non-numeric numeric settings fall back to defaults instead of
/// crashing the client (same policy as the Go client's config loader).
/// </summary>
public static class ConfigLoader
{
    public const string DefaultServerUrl = "http://localhost:8080";
    public const string DefaultPlayerName = "StudentBot";
    public const string DefaultStrategy = "Simple";
    public const int DefaultHttpTimeoutSeconds = 10;
    public const int DefaultMaxRetries = 10;

    public static ClientConfig Load(
        IConfiguration configuration,
        string? cliServerUrl = null,
        string? cliPlayerName = null,
        string? cliStrategy = null)
    {
        return new ClientConfig
        {
            ServerUrl = cliServerUrl ?? configuration["ServerUrl"] ?? DefaultServerUrl,
            PlayerName = cliPlayerName ?? configuration["PlayerName"] ?? DefaultPlayerName,
            Strategy = cliStrategy ?? configuration["Strategy"] ?? DefaultStrategy,
            HttpTimeoutSeconds = ParsePositiveInt(configuration["HttpTimeoutSeconds"], DefaultHttpTimeoutSeconds),
            MaxRetries = ParsePositiveInt(configuration["MaxRetries"], DefaultMaxRetries),
            LogsDir = configuration["LogsDir"],
        };
    }

    private static int ParsePositiveInt(string? value, int fallback) =>
        int.TryParse(value, out var parsed) && parsed > 0 ? parsed : fallback;
}
