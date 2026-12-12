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

        Assert.Equal("http://localhost:8080", cfg.ServerUrl);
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
    // adopted in audit #187.
    [Fact]
    public void Load_MissingJsonFileFallsBackToDefaults()
    {
        var missing = Path.Combine(Path.GetTempPath(), "tw-config-tests",
            Guid.NewGuid().ToString("N"), "config.json");

        var configuration = new ConfigurationBuilder()
            .AddJsonFile(missing, optional: true, reloadOnChange: false)
            .Build();

        var cfg = ConfigLoader.Load(configuration);

        Assert.Equal("http://localhost:8080", cfg.ServerUrl);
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
    }

    [Fact]
    public void Load_ReadsTerritoryWarsEnvVarPrefix()
    {
        // The env provider strips the prefix and matches the remaining key
        // case-insensitively, so the variable must be TERRITORYWARS_PlayerName
        // (TERRITORYWARS_PLAYER_NAME would become the key PLAYER_NAME and not match).
        const string key = "TERRITORYWARS_PlayerName";
        Environment.SetEnvironmentVariable(key, "EnvBot");
        try
        {
            var configuration = new ConfigurationBuilder()
                .AddInMemoryCollection(new Dictionary<string, string?>
                {
                    ["PlayerName"] = "FileBot",
                })
                .AddEnvironmentVariables(prefix: "TERRITORYWARS_")
                .Build();

            var cfg = ConfigLoader.Load(configuration);

            // Env provider is added after the JSON provider, so it wins
            // over config.json — matching the documented precedence stack.
            Assert.Equal("EnvBot", cfg.PlayerName);
        }
        finally
        {
            Environment.SetEnvironmentVariable(key, null);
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
}
