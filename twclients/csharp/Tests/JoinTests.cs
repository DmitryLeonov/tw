using System;
using TerritoryWars.Api;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// Join error handling (AGENTS §13.2): the exception message must carry
/// the server error body so fatal failures can be classified, and fatal
/// strings must be recognised for graceful exit.
/// </summary>
public class JoinTests
{
    [Fact]
    public void ParseJoinResponse_201_ReturnsPlayerAndToken()
    {
        var body = """
            {"player_id":"p01","token":"abc123","websocket_url":"/ws"}
            """;
        var result = GameApiClient.ParseJoinResponse(201, body);
        Assert.Equal("p01", result.PlayerId);
        Assert.Equal("abc123", result.Token);
        Assert.Equal("/ws", result.WebsocketUrl);
    }

    // api-spec §3 fixes the success set as 200/201. Before the fix the
    // client accepted any 2xx (response.IsSuccessStatusCode), so a proxy
    // answering 202/204 reached the deserializer with an empty body
    // (audit #196, parity with Go and Python).
    [Fact]
    public void ParseJoinResponse_200_IsAccepted()
    {
        var body = """
            {"player_id":"p02","token":"tok200","websocket_url":"/ws"}
            """;
        var result = GameApiClient.ParseJoinResponse(200, body);
        Assert.Equal("p02", result.PlayerId);
        Assert.Equal("tok200", result.Token);
    }

    [Theory]
    [InlineData(202)]
    [InlineData(204)]
    [InlineData(206)]
    public void ParseJoinResponse_Other2xx_IsError(int status)
    {
        var ex = Assert.Throws<InvalidOperationException>(
            () => GameApiClient.ParseJoinResponse(status, ""));
        Assert.Contains($"join failed with status {status}", ex.Message);
    }

    [Fact]
    public void ParseJoinResponse_409_ErrorMessageContainsServerBody()
    {
        var body = """
            {"error":"game stopped — restart to play again"}
            """;
        var ex = Assert.Throws<InvalidOperationException>(
            () => GameApiClient.ParseJoinResponse(409, body));
        // Same format as Go/Python clients: status + raw body.
        Assert.Contains("join failed with status 409", ex.Message);
        Assert.Contains("game stopped", ex.Message);
    }

    [Fact]
    public void ParseJoinResponse_201_InvalidJsonThrows()
    {
        Assert.ThrowsAny<Exception>(
            () => GameApiClient.ParseJoinResponse(201, "not json"));
    }

    [Theory]
    // Strings the server actually returns (AGENTS §13.2)...
    [InlineData("join failed with status 409: {\"error\":\"game stopped — restart to play again\"}", true)]
    [InlineData("join failed with status 409: {\"error\":\"match is full\"}", true)]
    [InlineData("join failed with status 409: {\"error\":\"player name \\\"Alice\\\" already registered as p01\"}", true)]
    [InlineData("join failed with status 409: {\"error\":\"game already started — new players can join only before the start\"}", true)]
    // Audit #238: the operator's console removal reserves the name until
    // the match is restarted (twserver/AGENTS §15.7).
    [InlineData("join failed with status 409: {\"error\":\"player name \\\"S\\\" was removed by the operator — re-registration is closed until the match is restarted\"}", true)]
    // ...and the documented legacy one (kept for older servers).
    [InlineData("join failed with status 409: {\"error\":\"registration is closed\"}", true)]
    // Transient/other failures are NOT fatal — re-join may be retried.
    [InlineData("join failed with status 500: internal error", false)]
    [InlineData("Connection refused", false)]
    public void IsFatalJoinError_ClassifiesServerRejections(string message, bool expected)
    {
        Assert.Equal(expected, GameApiClient.IsFatalJoinError(message));
    }
}
