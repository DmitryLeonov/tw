using System.Diagnostics;
using Microsoft.Extensions.Configuration;
using Xunit;

namespace TerritoryWars.Tests;

public class ConfigTests
{
    private static IConfiguration EmptyConfig() =>
        new ConfigurationBuilder().Build();

    [Fact]
    public void Load_UsesDefaultsWhenNothingIsConfigured()
    {
        var cfg = ConfigLoader.Load(EmptyConfig());

        Assert.Equal("http://127.0.0.1:8080", cfg.ServerUrl);
        Assert.Equal("StudentBot", cfg.PlayerName);
        Assert.Equal("Simple", cfg.Strategy);
        Assert.Equal(10, cfg.HttpTimeoutSeconds);
        Assert.Equal(10, cfg.MaxRetries);
        Assert.Null(cfg.LogsDir);
        Assert.Null(cfg.LogFilePath);
    }

    // api-spec/AGENTS §11.4: the config file is optional in every client.
    // The JSON source is registered with optional: true, so an absent file
    // (or a --config path that does not exist) must fall back to the
    // defaults instead of throwing — the behaviour the Python client
    // already has.
    [Fact]
    public void Load_MissingJsonFileFallsBackToDefaults()
    {
        var missing = Path.Combine(Path.GetTempPath(), "tw-config-tests",
            Guid.NewGuid().ToString("N"), "config.json");

        var configuration = new ConfigurationBuilder()
            .AddJsonFile(missing, optional: true, reloadOnChange: false)
            .Build();

        var cfg = ConfigLoader.Load(configuration);

        Assert.Equal("http://127.0.0.1:8080", cfg.ServerUrl);
        Assert.Equal("StudentBot", cfg.PlayerName);
        Assert.Equal(10, cfg.HttpTimeoutSeconds);
        Assert.Equal(10, cfg.MaxRetries);
    }

    [Fact]
    public void Load_ReadsValuesFromJsonFile()
    {
        var dir = Path.Combine(Path.GetTempPath(), "tw-config-tests", Guid.NewGuid().ToString("N"));
        Directory.CreateDirectory(dir);
        try
        {
            File.WriteAllText(Path.Combine(dir, "config.json"), """
                {
                  "ServerUrl": "http://example.test:9090",
                  "PlayerName": "FileBot",
                  "Strategy": "Aggressive",
                  "HttpTimeoutSeconds": 5,
                  "MaxRetries": 3,
                  "LogsDir": "logs"
                }
                """);

            var configuration = new ConfigurationBuilder()
                .AddJsonFile(Path.Combine(dir, "config.json"))
                .Build();
            var cfg = ConfigLoader.Load(configuration);

            Assert.Equal("http://example.test:9090", cfg.ServerUrl);
            Assert.Equal("FileBot", cfg.PlayerName);
            Assert.Equal("Aggressive", cfg.Strategy);
            Assert.Equal(5, cfg.HttpTimeoutSeconds);
            Assert.Equal(3, cfg.MaxRetries);
            Assert.Equal(Path.Combine("logs", "FileBot.log"), cfg.LogFilePath);
        }
        finally
        {
            Directory.Delete(dir, recursive: true);
        }
    }

    [Fact]
    public void Load_CliArgsOverrideConfigValues()
    {
        var configuration = new ConfigurationBuilder()
            .AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["ServerUrl"] = "http://from-file:8080",
                ["PlayerName"] = "FileBot",
                ["Strategy"] = "Simple",
            })
            .Build();

        var cfg = ConfigLoader.Load(configuration,
            cliServerUrl: "http://from-cli:8080",
            cliPlayerName: "CliBot",
            cliStrategy: "Aggressive");

        Assert.Equal("http://from-cli:8080", cfg.ServerUrl);
        Assert.Equal("CliBot", cfg.PlayerName);
        Assert.Equal("Aggressive", cfg.Strategy);
    }

    // Parity with Go (config.Load "applies defaults for empty fields") and
    // Python (empty strings from the file fall back to the defaults): a bare
    // "" in config.json or an empty CLI value must not reach the client.
    // An empty Strategy used to exit 1 ("Unknown strategy"), an empty
    // ServerUrl broke the Uri in GameApiClient and an empty PlayerName
    // registered a 409.
    [Fact]
    public void Load_EmptyStringsFallBackToDefaults()
    {
        var configuration = new ConfigurationBuilder()
            .AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["ServerUrl"] = "",
                ["PlayerName"] = "",
                ["Strategy"] = "   ",
            })
            .Build();

        var cfg = ConfigLoader.Load(configuration);

        Assert.Equal("http://127.0.0.1:8080", cfg.ServerUrl);
        Assert.Equal("StudentBot", cfg.PlayerName);
        Assert.Equal("Simple", cfg.Strategy);
    }

    [Fact]
    public void Load_EmptyCliArgsFallBackToFileThenDefaults()
    {
        var configuration = new ConfigurationBuilder()
            .AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["ServerUrl"] = "http://from-file:8080",
            })
            .Build();

        var cfg = ConfigLoader.Load(configuration,
            cliServerUrl: "",
            cliPlayerName: "   ",
            cliStrategy: "");

        Assert.Equal("http://from-file:8080", cfg.ServerUrl);
        Assert.Equal("StudentBot", cfg.PlayerName);
        Assert.Equal("Simple", cfg.Strategy);
    }

    [Fact]
    public void Load_InvalidOrNonPositiveNumbersFallBackToDefaults()
    {
        var configuration = new ConfigurationBuilder()
            .AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["HttpTimeoutSeconds"] = "not-a-number",
                ["MaxRetries"] = "-1",
            })
            .Build();

        var cfg = ConfigLoader.Load(configuration);

        Assert.Equal(10, cfg.HttpTimeoutSeconds);
        Assert.Equal(10, cfg.MaxRetries);
        // The substitution must not be silent (parity with Go's
        // Config.Warnings and Python's warning in _positive_number).
        Assert.Equal(2, cfg.Warnings.Count);
        Assert.Contains(cfg.Warnings, w => w.Contains("HttpTimeoutSeconds"));
        Assert.Contains(cfg.Warnings, w => w.Contains("MaxRetries"));
    }

    [Fact]
    public void Load_UsableFileReportsNoWarnings()
    {
        var configuration = new ConfigurationBuilder()
            .AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["HttpTimeoutSeconds"] = "5",
                ["MaxRetries"] = "3",
            })
            .Build();

        var cfg = ConfigLoader.Load(configuration);

        // A file that is read completely must not produce warnings — the
        // missing-key case is not a substitution either.
        Assert.Empty(cfg.Warnings);
    }

    [Fact]
    public void Load_FractionalNumbersFallBackToDefaults()
    {
        // The numeric keys are integers in every binding: Go decodes them
        // into int (encoding/json rejects 2.5 and 10.0 alike), Python
        // refuses every float form, so the string-typed JSON stack must
        // refuse them here too — int.TryParse does.
        var configuration = new ConfigurationBuilder()
            .AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["HttpTimeoutSeconds"] = "2.5",
                ["MaxRetries"] = "10.0",
            })
            .Build();

        var cfg = ConfigLoader.Load(configuration);

        Assert.Equal(10, cfg.HttpTimeoutSeconds);
        Assert.Equal(10, cfg.MaxRetries);
    }

    // AGENTS §11.4 (user decision, 14.12.2026): clients read no environment
    // variables at all — Go and Python never did, and the env-override
    // scenario (containerization, systemd) applies to the server, not to the
    // student-run clients. The production stack from LoadSources must ignore
    // TERRITORYWARS_*: config.json wins, and keys the file omits keep their
    // code defaults.
    [Fact]
    public void Load_IgnoresTerritoryWarsEnvVars()
    {
        var dir = Path.Combine(Path.GetTempPath(), "twclient-env-" + Guid.NewGuid().ToString("N"));
        Directory.CreateDirectory(dir);
        var file = Path.Combine(dir, "config.json");
        File.WriteAllText(file, "{\"PlayerName\": \"FileBot\", \"MaxRetries\": 7}");
        const string nameKey = "TERRITORYWARS_PlayerName";
        const string retriesKey = "TERRITORYWARS_MaxRetries";
        const string serverKey = "TERRITORYWARS_ServerUrl";
        Environment.SetEnvironmentVariable(nameKey, "EnvBot");
        Environment.SetEnvironmentVariable(retriesKey, "3");
        Environment.SetEnvironmentVariable(serverKey, "http://env.invalid");
        try
        {
            var sources = ConfigLoader.LoadSources(file);
            var cfg = ConfigLoader.Load(sources.Configuration);

            Assert.True(sources.ConfigFileFound);
            Assert.Equal("FileBot", cfg.PlayerName);
            Assert.Equal(7, cfg.MaxRetries);
            // ServerUrl is absent from the file: with an env provider in the
            // stack this would be the env value, so it pins the absence.
            Assert.Equal("http://127.0.0.1:8080", cfg.ServerUrl);
        }
        finally
        {
            Environment.SetEnvironmentVariable(nameKey, null);
            Environment.SetEnvironmentVariable(retriesKey, null);
            Environment.SetEnvironmentVariable(serverKey, null);
            Directory.Delete(dir, recursive: true);
        }
    }

    [Fact]
    public void Load_LogFilePathUsesPlayerNameWhenLogsDirSet()
    {
        var configuration = new ConfigurationBuilder()
            .AddInMemoryCollection(new Dictionary<string, string?>
            {
                ["PlayerName"] = "Alice",
                ["LogsDir"] = "logs",
            })
            .Build();

        var cfg = ConfigLoader.Load(configuration, cliPlayerName: "Bob");

        // Log file follows the effective (CLI-overridden) player name.
        Assert.Equal(Path.Combine("logs", "Bob.log"), cfg.LogFilePath);
    }

    // ---: the --config path has one anchor, the current directory
    // (Go: os.Open, Python: open()). ConfigurationBuilder anchors a relative
    // path at AppContext.BaseDirectory, where the project copies its own
    // config.json, while the "file not found" notice used File.Exists — the
    // current directory. Two anchors meant one --config value was read from
    // one file and reported against another.

    [Fact]
    public void ResolveConfigPath_RelativePath_IsAnchoredAtTheCurrentDirectory()
    {
        var resolved = ConfigLoader.ResolveConfigPath("cfg.json");

        Assert.True(Path.IsPathRooted(resolved));
        Assert.Equal(Path.Combine(Directory.GetCurrentDirectory(), "cfg.json"), resolved);
    }

    [Fact]
    public void ResolveConfigPath_AbsolutePath_IsKeptAsIs()
    {
        var absolute = Path.Combine(Path.GetTempPath(), "tw-config-tests", "config.json");

        Assert.Equal(absolute, ConfigLoader.ResolveConfigPath(absolute));
    }

    [Fact]
    public void ResolveConfigPath_MalformedPath_IsReturnedUnchanged()
    {
        // GetFullPath rejects an empty path. Throwing here would stop the
        // client during startup; returning it unchanged makes the caller
        // report the file as missing, which is the documented behaviour for a
        // --config path that does not name a file (§11.4).
        Assert.Equal("", ConfigLoader.ResolveConfigPath(""));
    }

    [Fact]
    public void LoadSources_RelativePath_ReadsTheFileAndReportsItFound()
    {
        var dir = CreateTempDir();
        try
        {
            var file = Path.Combine(dir, "client.json");
            File.WriteAllText(file, """
                { "ServerUrl": "http://localhost:9", "PlayerName": "RelativeBot" }
                """);
            var relative = Path.GetRelativePath(Directory.GetCurrentDirectory(), file);

            var sources = ConfigLoader.LoadSources(relative);
            var cfg = ConfigLoader.Load(sources.Configuration);

            // The settings and the "was the file found" answer must come from
            // the same resolved path — a split is what made a mistyped
            // --config silent and a relative one misapplied.
            Assert.True(sources.ConfigFileFound);
            Assert.Equal("RelativeBot", cfg.PlayerName);
        }
        finally
        {
            DeleteTempDir(dir);
        }
    }

    [Fact]
    public void LoadSources_MissingFile_ReportsNotFoundAndKeepsDefaults()
    {
        var missing = Path.Combine(Path.GetTempPath(), "tw-config-tests",
            Guid.NewGuid().ToString("N"), "config.json");

        var sources = ConfigLoader.LoadSources(missing);
        var cfg = ConfigLoader.Load(sources.Configuration);

        Assert.False(sources.ConfigFileFound);
        Assert.Equal(ConfigLoader.DefaultPlayerName, cfg.PlayerName);
    }

    // A malformed config file must not crash the process with an unhandled
    // FormatException from the JSON provider (the old behaviour: a traceback
    // before the first log line). The Go client prints
    // "Error loading config: ..." to stderr and exits 1 — the client must
    // do the same; silently defaulting would run the student against a
    // server they never chose.
    [Fact]
    public async Task ClientProcess_MalformedConfig_ExitsOneWithNotice()
    {
        var dir = CreateTempDir();
        try
        {
            File.WriteAllText(Path.Combine(dir, "config.json"), "{ not json :::");

            var (exitCode, output) = await ClientProcess.RunToEndAsync(dir, "--config", "config.json");

            Assert.Equal(1, exitCode);
            Assert.Contains("[CONFIG] Error loading config", output);
        }
        finally
        {
            DeleteTempDir(dir);
        }
    }

    [Fact]
    public async Task ClientProcess_RelativeConfigPath_IsReadFromTheCurrentDirectory()
    {
        // Inside one test process the two anchors coincide (the test host runs
        // in its own output directory), so the mismatch is only visible in a
        // real process: start the client from a temporary working directory
        // and read what it reports. Without the single resolution the JSON
        // provider would look next to the executable, find the copy of
        // config.json the project keeps there, and the client would run as
        // "StudentBot" against 127.0.0.1:8080 with no warning at all.
        var dir = CreateTempDir();
        try
        {
            File.WriteAllText(Path.Combine(dir, "client.json"), """
                { "ServerUrl": "http://127.0.0.1:1", "PlayerName": "AnchorBot" }
                """);

            var clientDll = Path.Combine(AppContext.BaseDirectory, "TerritoryWars.Client.dll");
            Assert.True(File.Exists(clientDll),
                $"the client assembly is expected next to the tests: {clientDll}");

            var startInfo = new ProcessStartInfo("dotnet")
            {
                ArgumentList = { clientDll, "--config", "client.json" },
                WorkingDirectory = dir,
                RedirectStandardOutput = true,
                RedirectStandardError = true,
                UseShellExecute = false,
            };
            using var process = Process.Start(startInfo);
            Assert.NotNull(process);

            var lines = new List<string>();
            var pump = Task.Run(() =>
            {
                string? line;
                while ((line = process.StandardOutput.ReadLine()) is not null)
                {
                    lines.Add(line);
                    // Everything the config resolution produces is printed
                    // before the first network call.
                    if (line.StartsWith("[CONFIG] Max Retries", StringComparison.Ordinal))
                        break;
                }
            });

            try
            {
                var finished = await Task.WhenAny(pump, Task.Delay(TimeSpan.FromSeconds(20)));
                Assert.True(finished == pump, "the client printed no configuration block within 20 s");

                var output = string.Join(Environment.NewLine, lines);
                Assert.Contains("[CONFIG] Player: AnchorBot", output);
                Assert.DoesNotContain("not found", output);
            }
            finally
            {
                try { process.Kill(entireProcessTree: true); }
                catch (InvalidOperationException) { /* already gone */ }
            }
        }
        finally
        {
            DeleteTempDir(dir);
        }
    }

    private static string CreateTempDir()
    {
        var dir = Path.Combine(Path.GetTempPath(), "tw-config-tests", Guid.NewGuid().ToString("N"));
        Directory.CreateDirectory(dir);
        return dir;
    }

    private static void DeleteTempDir(string dir)
    {
        try { Directory.Delete(dir, true); }
        catch (IOException) { /* leftovers in temp are harmless */ }
    }

    // §11.4: a missing config file is defaults + warning, never a startup
    // error. An explicit `--config ""` used to die inside AddJsonFile("")
    // with "File path must be a non-empty string" (exit 1) while
    // `--config "   "` warned and started on the defaults — one blank path
    // form crashing, the other warning. LoadSources must treat a blank
    // path as "no JSON source" so the existing missing-file notice fires.
    [Fact]
    public void LoadSources_EmptyConfigPathIsTreatedAsMissing()
    {
        var sources = ConfigLoader.LoadSources("");
        Assert.False(sources.ConfigFileFound);
        Assert.Null(sources.Configuration["ServerUrl"]);

        // The whitespace form already resolved to a nonexistent path and
        // warned; pin both blank forms as one behavior.
        var blank = ConfigLoader.LoadSources("   ");
        Assert.False(blank.ConfigFileFound);
    }
}
