using System.Net.WebSockets;
using System.Text;
using TerritoryWars;
using TerritoryWars.Api;
using TerritoryWars.Game;
using TerritoryWars.Models;
using TerritoryWars.Strategy;

// Parse command-line arguments
var commandArgs = Environment.GetCommandLineArgs();
var configPath = "config.json";
string? serverUrl = null;
string? playerName = null;
string? strategyName = null;

for (var i = 0; i < commandArgs.Length; i++)
{
    switch (commandArgs[i].ToLower())
    {
        case "--config":
            if (i + 2 <= commandArgs.Length) configPath = commandArgs[i + 1];
            i++;
            break;
        case "--server":
            if (i + 2 <= commandArgs.Length) serverUrl = commandArgs[i + 1];
            i++;
            break;
        case "--name":
            if (i + 2 <= commandArgs.Length) playerName = commandArgs[i + 1];
            i++;
            break;
        case "--strategy":
            if (i + 2 <= commandArgs.Length) strategyName = commandArgs[i + 1];
            i++;
            break;
    }
}

// Build configuration. The --config path is resolved once, against the
// current directory, and the same resolved path feeds the JSON source and
// the "file not found" notice below: the JSON provider anchors a relative
// path at the executable's directory (where the project copies config.json)
// while File.Exists anchors it at the current directory, so the two used to
// disagree and a relative --config was applied without any warning
// (AGENTS §11.4, audit #231).
var sources = ConfigLoader.LoadSources(configPath);
var configuration = sources.Configuration;

// Resolve settings: CLI args > config file > defaults (see Config.cs, AGENTS §11.4)
var cfg = ConfigLoader.Load(configuration, serverUrl, playerName, strategyName);
var baseUrl = cfg.ServerUrl;
var name = cfg.PlayerName;
strategyName = cfg.Strategy;
var timeoutSeconds = cfg.HttpTimeoutSeconds;
var maxRetries = cfg.MaxRetries;

// Initialize dual writer for Console + log file
Logger.Init(cfg.LogFilePath);

// A missing config file is not an error — the JSON source is optional and
// the defaults apply (AGENTS §11.4, same rule as the Go client). Reported
// after the dual writer opens so the notice reaches the log file as well:
// a mistyped --config path used to change server, name and timeouts
// without any trace (audit #187). The answer comes from the same resolved
// path the JSON source was registered with (audit #231).
if (!sources.ConfigFileFound)
    Logger.WriteLine($"[CONFIG] Warning: config file {configPath} not found — using defaults.");

Logger.WriteLine($"[CONFIG] Server: {baseUrl}");
Logger.WriteLine($"[CONFIG] Player: {name}");
Logger.WriteLine($"[CONFIG] Strategy: {strategyName}");
Logger.WriteLine($"[CONFIG] Timeout: {timeoutSeconds}s");
Logger.WriteLine($"[CONFIG] Max Retries: {maxRetries}");

// Create cancellation token for Ctrl+C handling
var cts = new CancellationTokenSource();
Console.CancelKeyPress += (sender, e) =>
{
    Logger.WriteLine("\n[CTRL+C] Shutting down...");
    cts.Cancel();
    e.Cancel = true; // Prevent immediate termination to allow graceful shutdown
};

// SIGTERM = the launcher's stop path (`kill`): same graceful shutdown as
// Ctrl+C, exit code 0 (AGENTS §13.1.7, audit #139).
using var sigTerm = ShutdownSignals.RegisterTer(cts);

// Register strategy (a config mistake must exit gracefully, not crash)
IGameStrategy strategy;
try
{
    strategy = strategyName.ToLower() switch
    {
        "simple" => new SimpleStrategy(),
        _ => throw new ArgumentException(
            $"Unknown strategy: {strategyName}. Supported: Simple")
    };
}
catch (ArgumentException ex)
{
    Logger.WriteLine($"[CONFIG] {ex.Message}");
    return 1;
}

// Register player with the server. Any failure — 409 (game stopped,
// match is full, duplicate name), connection refused, timeout — must
// produce a logged graceful exit, never an unhandled exception.
Logger.WriteLine("[AUTH] Registering player...");
using var httpClient = new HttpClient
{
    Timeout = TimeSpan.FromSeconds(timeoutSeconds)
};

JoinResponse joinResult;
try
{
    var joinPayload = new { name = name };
    var joinOptions = new System.Text.Json.JsonSerializerOptions
    {
        PropertyNamingPolicy = System.Text.Json.JsonNamingPolicy.CamelCase
    };
    var joinJson = System.Text.Json.JsonSerializer.Serialize(joinPayload, joinOptions);
    var joinContent = new System.Net.Http.StringContent(joinJson, Encoding.UTF8);
    joinContent.Headers.ContentType!.MediaType = "application/json";

    var joinResponse = await httpClient.PostAsync(
        $"{baseUrl}/api/v1/join", joinContent, cts.Token);
    var joinBody = await joinResponse.Content.ReadAsStringAsync(cts.Token);
    joinResult = GameApiClient.ParseJoinResponse(
        (int)joinResponse.StatusCode, joinBody);
}
catch (OperationCanceledException) when (!cts.IsCancellationRequested)
{
    // HttpClient timeout: TaskCanceledException derives from
    // OperationCanceledException but is NOT a user interrupt.
    Logger.WriteLine($"[AUTH] Registration failed: no response within {timeoutSeconds}s");
    return 1;
}
catch (OperationCanceledException)
{
    Logger.WriteLine("[EXIT] Interrupted before the game started.");
    return 0;
}
catch (Exception ex)
{
    Logger.WriteLine($"[AUTH] Registration failed: {ex.Message}");
    if (GameApiClient.IsFatalJoinError(ex.Message))
    {
        Logger.WriteLine("[AUTH] Registration closed — cannot play this game.");
    }
    return 1;
}

Logger.WriteLine($"[AUTH] Registered as {joinResult.PlayerId}");

// Create API client with token
var apiClient = new GameApiClient(
    baseUrl,
    joinResult.Token,
    timeoutSeconds,
    name,
    // The endpoint the server reported at join (api-spec §3, audit #142).
    joinResult.WebsocketUrl);

var exitCode = 0;
try
{
    // The game loop establishes the WebSocket itself: the state channel is
    // created by the loop and re-created on every reconnect, so the first
    // observation arrives on it exactly like every later one (§6.1). Dialing
    // it here as well used to leave the loop's first state read on HTTP.
    var gameLoop = new GameLoop(apiClient, strategy, maxRetries);
    var outcome = await gameLoop.RunAsync(cts.Token);
    // A fatal join verdict (§13.2) is a failure the operator has to see in the
    // exit code; a clean stop — Ctrl+C or an exhausted reconnect budget — is
    // not (AGENTS §13.1.7, audit #206: all three clients agree on 1).
    if (outcome == GameLoop.GameOutcome.Fatal)
        exitCode = 1;
}
catch (OperationCanceledException) when (!cts.IsCancellationRequested)
{
    // HTTP timeout (TaskCanceledException), not a user interrupt.
    Logger.WriteLine("[FATAL] Request timed out");
    exitCode = 1;
}
catch (OperationCanceledException)
{
    Logger.WriteLine("[EXIT] Interrupted.");
}
catch (Exception ex)
{
    Logger.WriteLine($"[FATAL] {ex.Message}");
    exitCode = 1;
}

apiClient.Dispose();

Logger.WriteLine("[EXIT] Client shut down gracefully.");
return exitCode;
