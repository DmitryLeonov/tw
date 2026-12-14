using TerritoryWars;
using TerritoryWars.Api;
using TerritoryWars.Game;
using TerritoryWars.Models;
using TerritoryWars.Strategy;

// Parse command-line arguments. argv[0] is the executable itself. Unknown
// options and options without a value are rejected with a message, usage
// and exit 1 — the Go client (flag package) and Python (argparse) both do,
// while this parser silently ignored a mistyped flag and the client ran on
// settings the operator never asked for.
var commandArgs = Environment.GetCommandLineArgs();
var configPath = "config.json";
string? serverUrl = null;
string? playerName = null;
string? strategyName = null;

for (var i = 1; i < commandArgs.Length; i++)
{
    switch (commandArgs[i].ToLower())
    {
        case "--config":
            if (i + 1 >= commandArgs.Length) return UsageError($"Option {commandArgs[i]} requires a value.");
            configPath = commandArgs[++i];
            break;
        case "--server":
            if (i + 1 >= commandArgs.Length) return UsageError($"Option {commandArgs[i]} requires a value.");
            serverUrl = commandArgs[++i];
            break;
        case "--name":
            if (i + 1 >= commandArgs.Length) return UsageError($"Option {commandArgs[i]} requires a value.");
            playerName = commandArgs[++i];
            break;
        case "--strategy":
            if (i + 1 >= commandArgs.Length) return UsageError($"Option {commandArgs[i]} requires a value.");
            strategyName = commandArgs[++i];
            break;
        default:
            return UsageError($"Unknown option {commandArgs[i]}.");
    }
}

// Build configuration. The --config path is resolved once, against the
// current directory, and the same resolved path feeds the JSON source and
// the "file not found" notice below: the JSON provider anchors a relative
// path at the executable's directory (where the project copies config.json)
// while File.Exists anchors it at the current directory, so the two used to
// disagree and a relative --config was applied without any warning
// (AGENTS §11.4).
//
// A malformed config file used to crash the process with an unhandled
// FormatException from the JSON provider. The Go client prints
// "Error loading config: ..." to stderr and exits 1; do the same — broken
// settings are a configuration error, and silently falling back to the
// defaults would run the student against a server they never chose.
ConfigLoader.ConfigSources sources;
try
{
    sources = ConfigLoader.LoadSources(configPath);
}
catch (Exception ex)
{
    Console.Error.WriteLine($"[CONFIG] Error loading config: {ex.Message}");
    return 1;
}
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
// without any trace. The answer comes from the same resolved
// path the JSON source was registered with.
if (!sources.ConfigFileFound)
    Logger.WriteLine($"[CONFIG] Warning: config file {configPath} not found — using defaults.");

// Keys the file carried but the loader could not use (non-positive or
// malformed numbers) kept their defaults — report each one, the same
// contract as the Go client's Config.Warnings and Python's _positive_number
// warnings. Logged after the dual writer opens so they reach the log file.
foreach (var warning in cfg.Warnings)
    Logger.WriteLine($"[CONFIG] Warning: {warning}");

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
// Ctrl+C, exit code 0 (AGENTS §13.1.7).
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
//
// The join goes through GameApiClient.JoinAsync, not a second hand-rolled
// HttpClient: the old block duplicated the request, the response parsing
// and the timeout classification in a copy that drifted from the client's
// own join — the same HTTP timeout exited 1 before the game and 0 inside
// it, and the process carried two HttpClients (AGENTS §9: one client).
// JoinAsync adopts the fresh token and websocket_url on the client itself,
// so no second construction round-trip is needed below.
Logger.WriteLine("[AUTH] Registering player...");
using var apiClient = new GameApiClient(baseUrl, "", timeoutSeconds, name);

JoinResponse joinResult;
try
{
    joinResult = await apiClient.JoinAsync(name, cts.Token);
}
catch (OperationCanceledException) when (!cts.IsCancellationRequested)
{
    // Defensive: JoinAsync reports an HttpClient timeout as
    // TimeoutException (AGENTS §13.1.8), so it lands in the Exception
    // branch below — still exit 1. OCE without a user cancel can only
    // come from a deeper layer here.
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
    // not (AGENTS §13.1.7: all three clients agree on 1).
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
// Closes the log file: the writer is AutoFlush, so no line is lost, but
// without this the descriptor stays open until the process exits and the
// public Dispose() on Logger is a method nothing ever calls.
Logger.Dispose();
return exitCode;

// Usage error: message + usage to stderr, exit 1 — the shape the Go
// client (flag) and the launchers produce for bad command lines.
static int UsageError(string message)
{
    Console.Error.WriteLine(message);
    Console.Error.WriteLine();
    Console.Error.WriteLine("Usage: TerritoryWars.Client [options]");
    Console.Error.WriteLine();
    Console.Error.WriteLine("  --config <path>      Path to config JSON file (default: config.json)");
    Console.Error.WriteLine("  --server <url>       Game server URL (e.g. http://localhost:8080)");
    Console.Error.WriteLine("  --name <name>        Player name");
    Console.Error.WriteLine("  --strategy <name>    Bot strategy");
    return 1;
}
