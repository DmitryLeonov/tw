using Xunit;

namespace TerritoryWars.Tests;

/// <summary>
/// The client parser used to ignore unknown options and options without a
/// value (no default: branch) and never printed usage — a mistyped flag
/// meant the student ran with defaults nobody asked for. The Go client
/// exits 1 with the flag usage, Python exits 2 with argparse usage, and the
/// launchers are uniform (launcher_flags_test); the client binaries were not
/// covered. The C# client now rejects both cases with a message, usage and
/// exit 1.
/// </summary>
public class CliArgumentTests
{
    [Fact]
    public async Task ClientProcess_UnknownOption_ExitsOneWithUsage()
    {
        var (exitCode, output) = await ClientProcess.RunToEndAsync(null, "--bogus");

        Assert.Equal(1, exitCode);
        Assert.Contains("Unknown option --bogus", output);
        Assert.Contains("Usage:", output);
    }

    [Fact]
    public async Task ClientProcess_OptionWithoutValue_ExitsOneWithUsage()
    {
        var (exitCode, output) = await ClientProcess.RunToEndAsync(null, "--name");

        Assert.Equal(1, exitCode);
        Assert.Contains("Option --name requires a value", output);
        Assert.Contains("Usage:", output);
    }

    // --config "" used to abort the client before any output: the config
    // stack builder threw "File path must be a non-empty string" and the
    // process exited 1 with [CONFIG] Error loading config — while the
    // whitespace path warned and started, and §11.4 makes a missing config
    // file defaults + warning, not an error. A blank path must behave like
    // a mistyped one: the warning appears and the client gets past config
    // to the join (the stub answers the fatal "game already started").
    [Fact]
    public async Task ClientProcess_EmptyConfigPath_WarnsAndStartsOnDefaults()
    {
        int port;
        var probe = new System.Net.Sockets.TcpListener(System.Net.IPAddress.Loopback, 0);
        probe.Start();
        port = ((System.Net.IPEndPoint)probe.LocalEndpoint).Port;
        probe.Stop();

        var listener = new System.Net.HttpListener();
        listener.Prefixes.Add($"http://127.0.0.1:{port}/");
        listener.Start();
        var served = Task.Run(async () =>
        {
            while (listener.IsListening)
            {
                System.Net.HttpListenerContext ctx;
                try
                {
                    ctx = await listener.GetContextAsync();
                }
                catch
                {
                    return; // listener stopped
                }
                string body = ctx.Request.Url!.AbsolutePath == "/api/v1/join"
                    ? """{"error":"game already started"}"""
                    : "{}";
                byte[] bytes = System.Text.Encoding.UTF8.GetBytes(body);
                ctx.Response.StatusCode = 409;
                ctx.Response.ContentType = "application/json";
                await ctx.Response.OutputStream.WriteAsync(bytes);
                ctx.Response.Close();
            }
        });
        try
        {
            var (exitCode, output) = await ClientProcess.RunToEndAsync(null,
                "--config", "", "--server", $"http://127.0.0.1:{port}");

            Assert.Contains("config file  not found — using defaults", output);
            // The fatal join verdict ends the run — proof the client got
            // past configuration instead of dying on the empty path.
            Assert.Equal(1, exitCode);
        }
        finally
        {
            listener.Stop();
            listener.Close();
            await served;
        }
    }
}
