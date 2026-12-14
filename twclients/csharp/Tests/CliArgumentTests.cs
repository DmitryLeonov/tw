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
}
