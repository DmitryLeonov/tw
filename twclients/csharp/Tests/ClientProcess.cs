using System.Diagnostics;
using Xunit;

namespace TerritoryWars.Tests;

/// <summary>
/// Runs the client assembly as a separate process to completion. Startup
/// errors (malformed config, bad command line) must exit before the first
/// network call, so these cases terminate on their own — the timeout only
/// turns a regression that lets the client reach the game loop into a test
/// failure instead of a hang.
/// </summary>
internal static class ClientProcess
{
    internal static string ClientDll =>
        Path.Combine(AppContext.BaseDirectory, "TerritoryWars.Client.dll");

    internal static async Task<(int ExitCode, string Output)> RunToEndAsync(
        string? workingDirectory, params string[] args)
    {
        Assert.True(File.Exists(ClientDll),
            $"the client assembly is expected next to the tests: {ClientDll}");

        var startInfo = new ProcessStartInfo("dotnet")
        {
            WorkingDirectory = workingDirectory ?? AppContext.BaseDirectory,
            RedirectStandardOutput = true,
            RedirectStandardError = true,
            UseShellExecute = false,
        };
        startInfo.ArgumentList.Add(ClientDll);
        foreach (var arg in args)
            startInfo.ArgumentList.Add(arg);

        using var process = Process.Start(startInfo);
        Assert.NotNull(process);

        var stdout = process.StandardOutput.ReadToEndAsync();
        var stderr = process.StandardError.ReadToEndAsync();

        using var timeout = new CancellationTokenSource(TimeSpan.FromSeconds(30));
        try
        {
            await process.WaitForExitAsync(timeout.Token);
        }
        catch (OperationCanceledException)
        {
            try { process.Kill(entireProcessTree: true); }
            catch (InvalidOperationException) { /* already gone */ }
            throw new TimeoutException(
                "the client did not exit on its own — startup error handling regressed");
        }

        return (process.ExitCode, await stdout + Environment.NewLine + await stderr);
    }
}
