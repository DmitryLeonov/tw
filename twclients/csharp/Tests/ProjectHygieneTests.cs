using System;
using System.IO;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// The client carried Microsoft.Extensions.Logging.Console as a
/// package reference and a matching using, but never created an
/// ILoggerFactory/ILogger — Logger.cs is a plain Console+file writer.
/// A dead dependency inflates publish output and student install time, so
/// its removal is pinned here against the project file itself.
/// </summary>
public class ProjectHygieneTests
{
    private static string FindClientProjectFile()
    {
        // Test binaries live in Tests/bin/<cfg>/<tfm>/ — walk up until the
        // client project file is found next to its sources.
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir != null)
        {
            var candidate = Path.Combine(dir.FullName, "TerritoryWars.Client.csproj");
            if (File.Exists(candidate))
                return candidate;
            dir = dir.Parent;
        }
        throw new FileNotFoundException("TerritoryWars.Client.csproj not found");
    }

    [Fact]
    public void ClientProject_HasNoUnusedLoggingPackage()
    {
        var csproj = File.ReadAllText(FindClientProjectFile());

        // Configuration packages stay (Config.cs uses them); the logging
        // stack does not.
        Assert.DoesNotContain("Microsoft.Extensions.Logging", csproj);
    }

    [Fact]
    public void ClientProject_HasNoUnusedConfigurationBinderPackage()
    {
        // ConfigLoader reads settings through the IConfiguration
        // indexer, never through Bind/GetValue, so the Binder package only
        // added a download for students.
        var csproj = File.ReadAllText(FindClientProjectFile());

        Assert.DoesNotContain("Microsoft.Extensions.Configuration.Binder", csproj);
    }

    [Fact]
    public void ClientProject_HasNoUnusedEnvironmentVariablesPackage()
    {
        // The TERRITORYWARS_* env override was removed from the client by
        // user decision (AGENTS §11.4, 14.12.2026), but its provider package
        // survived the cleanup: a dead download in the publish output that
        // also hints to students that env configuration is one call away.
        var csproj = File.ReadAllText(FindClientProjectFile());

        Assert.DoesNotContain("Microsoft.Extensions.Configuration.EnvironmentVariables", csproj);
    }
}
