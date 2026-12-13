using System.Collections.Generic;
using System.Text.Json;
using TerritoryWars;
using TerritoryWars.Models;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// Wire format of submitted actions (AGENTS §14: JSON serialization must
/// be tested; §15: all three clients send the same JSON). Go uses
/// *Point + omitempty and Python drops the key when target is None —
/// C# must not send a phantom {"x":0,"y":0} for pass.
/// Serialization uses the production Wire.SendOptions directly, so the
/// bytes pinned here are the bytes the client actually sends.
/// </summary>
public class ActionSerializationTests
{
    [Fact]
    public void PassAction_OmitsTargetKey()
    {
        var message = new ActionMessage
        {
            Type = "ACTION",
            Turn = 3,
            Actions = new List<TerritoryWars.Models.Action> { new() { Type = "pass" } }
        };

        var json = JsonSerializer.Serialize(message, Wire.SendOptions);

        Assert.DoesNotContain("\"target\"", json);
        Assert.Contains("\"type\":\"pass\"", json);
    }

    [Fact]
    public void TargetedAction_SerializesTarget()
    {
        var message = new ActionMessage
        {
            Type = "ACTION",
            Turn = 3,
            Actions = new List<TerritoryWars.Models.Action>
            {
                new()
                {
                    Type = "attack",
                    Target = new Point { X = 4, Y = 7 }
                }
            }
        };

        var json = JsonSerializer.Serialize(message, Wire.SendOptions);

        Assert.Contains("\"target\":{\"x\":4,\"y\":7}", json);
    }
}
