using System.Text.Json;

namespace TerritoryWars;

/// <summary>
/// The two JsonSerializerOptions the client uses, one per direction, as
/// shared instances: options cache their metadata per instance, so a new
/// instance per request only pays for re-caching. The two are not
/// interchangeable:
///
/// - <see cref="SendOptions"/> — outbound frames. The property names of
///   ActionMessage/Point are single words fixed by [JsonPropertyName], so
///   camelCase and the default policy produce the same bytes; the policy
///   is kept because it is what the client has always sent and what
///   ActionSerializationTests pins (twclients/AGENTS §19.1 — the server
///   parses the action without regard to case).
/// - <see cref="ReceiveOptions"/> — inbound JSON. Multi-word wire keys
///   (snake_case) are matched by [JsonPropertyName]; this option is what
///   makes the un-attributed single-word properties (Turn, Cells, Token,
///   Health) match their lowercase wire keys. It is also a superset of
///   what the naming-policy matching would do on receive, so the WS read
///   pump and the HTTP client share it.
/// </summary>
public static class Wire
{
    public static readonly JsonSerializerOptions SendOptions = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.CamelCase,
    };

    public static readonly JsonSerializerOptions ReceiveOptions = new()
    {
        PropertyNameCaseInsensitive = true,
    };
}
