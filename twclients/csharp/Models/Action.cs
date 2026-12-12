using System.Text.Json.Serialization;

namespace TerritoryWars.Models;

public class Action
{
    public string Type { get; set; } = string.Empty;

    // Null for pass: Go uses *Point + omitempty and Python omits the key
    // when target is None, so the wire format must not carry a phantom
    // {"x":0,"y":0} target for pass actions (AGENTS §15, api-spec §13,
    // audit #143). The server handles pass before target validation, so
    // the phantom value was harmless but protocol-divergent.
    [JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)]
    public Point? Target { get; set; }
}

public class Point
{
    public int X { get; set; }

    public int Y { get; set; }
}
