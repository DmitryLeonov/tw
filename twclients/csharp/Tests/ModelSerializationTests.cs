using System.Collections.Generic;
using System.Text.Json;
using TerritoryWars.Models;
using Xunit;

namespace TerritoryWarsClient.Tests;

/// <summary>
/// Wire contract of the models against the payloads the Go server actually
/// sends (twserver/internal/game/types.go json tags, api-spec §3/§11/§13).
///
/// The game-loop tests feed the mock API hand-written JSON with empty
/// "cells"/"players" arrays, so nothing pinned that a real observation —
/// snake_case keys, omitted "owner", omitted "turn", omitted "target" —
/// decodes into the model properties at all (audit #186). The options
/// mirror GameApiClient/GameLoop (PropertyNameCaseInsensitive = true),
/// because that is what makes the un-attributed properties (Turn, Cells,
/// Token, Health) match their lowercase wire keys.
/// </summary>
public class ModelSerializationTests
{
    private static readonly JsonSerializerOptions WireOptions = new()
    {
        PropertyNameCaseInsensitive = true
    };

    // Same options GameApiClient.SubmitActionAsync uses.
    private static readonly JsonSerializerOptions SendOptions = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.CamelCase
    };

    // A real /api/v1/state body, trimmed but otherwise as the server writes it.
    private const string ObservationJson = """
        {
          "match_id": "match-1",
          "player_id": "p01",
          "turn": 7,
          "game_over": false,
          "width": 40,
          "height": 30,
          "energy": 12,
          "score": 34,
          "cells": [
            {"x": 1, "y": 2, "owner": "p01", "health": 5, "type": "resource"},
            {"x": 3, "y": 4, "health": 10, "type": "base"}
          ],
          "players": [
            {"player_id": "p01", "name": "Alice", "x": 1, "y": 2, "score": 34,
             "energy": 12, "territory": 6, "connected": true, "eliminated": false},
            {"player_id": "p02", "name": "Bob", "x": 9, "y": 9, "score": 2,
             "energy": 3, "territory": 1, "connected": false, "eliminated": true}
          ],
          "available_actions": ["expand", "attack", "fortify", "pass"]
        }
        """;

    [Fact]
    public void Observation_DecodesServerWireShape()
    {
        var obs = JsonSerializer.Deserialize<Observation>(ObservationJson, WireOptions);

        Assert.NotNull(obs);
        Assert.Equal("match-1", obs.MatchId);
        Assert.Equal("p01", obs.PlayerId);
        Assert.Equal(7, obs.Turn);
        Assert.False(obs.GameOver);
        Assert.Equal(40, obs.Width);
        Assert.Equal(30, obs.Height);
        Assert.Equal(12, obs.Energy);
        Assert.Equal(34, obs.Score);
        Assert.Equal(new[] { "expand", "attack", "fortify", "pass" }, obs.AvailableActions);

        Assert.Equal(2, obs.Cells.Count);
        Assert.Equal(1, obs.Cells[0].X);
        Assert.Equal(2, obs.Cells[0].Y);
        Assert.Equal("p01", obs.Cells[0].Owner);
        Assert.Equal(5, obs.Cells[0].Health);
        Assert.Equal("resource", obs.Cells[0].Type);

        Assert.Equal(2, obs.Players.Count);
        Assert.Equal("p02", obs.Players[1].PlayerId);
        Assert.Equal(9, obs.Players[1].X);
        Assert.Equal(2, obs.Players[1].Score);
        Assert.False(obs.Players[1].Connected);
        Assert.True(obs.Players[1].Eliminated);
    }

    [Fact]
    public void Cell_OwnerKeyOmittedByServerDecodesAsEmpty()
    {
        // Go: Owner string `json:"owner,omitempty"` — an unowned cell has no
        // key at all, so the model must not end up null-referenced.
        var cell = JsonSerializer.Deserialize<Cell>(
            """{"x":0,"y":0,"health":10,"type":"plain"}""", WireOptions);

        Assert.NotNull(cell);
        Assert.Equal("", cell.Owner);
        Assert.Equal(10, cell.Health);
        Assert.Equal("plain", cell.Type);
    }

    [Fact]
    public void Observation_GameOverTrueDecodes()
    {
        // The loop's stop condition depends on this key.
        var obs = JsonSerializer.Deserialize<Observation>(
            """{"turn":200,"game_over":true,"cells":[],"players":[]}""", WireOptions);

        Assert.NotNull(obs);
        Assert.True(obs.GameOver);
    }

    [Fact]
    public void ServerEvent_TurnOmittedMeansTurnZero()
    {
        // api-spec §11 / audit #118: "turn" is omitted for turn 0 and a
        // missing key must read as turn 0, not as "no turn information".
        var evt = JsonSerializer.Deserialize<ServerEvent>(
            """{"type":"ACTION_ACCEPTED","message":"ok"}""", WireOptions);

        Assert.NotNull(evt);
        Assert.Equal("ACTION_ACCEPTED", evt.Type);
        Assert.Equal(0, evt.Turn);
        Assert.Null(evt.Observation);
        Assert.Null(evt.Results);
    }

    [Fact]
    public void ServerEvent_CarriesObservationAndResults()
    {
        var evt = JsonSerializer.Deserialize<ServerEvent>("""
            {
              "type": "GAME_OVER",
              "turn": 12,
              "observation": {"match_id":"m","player_id":"p01","turn":12,"game_over":true,
                              "cells":[{"x":1,"y":1,"owner":"p01","health":3,"type":"resource"}],
                              "players":[{"player_id":"p01","x":1,"y":1,"score":9,"connected":true}],
                              "available_actions":["pass"]},
              "results": [
                {"turn": 12, "player_id": "p01", "action": {"type": "pass"}, "accepted": true},
                {"turn": 12, "player_id": "p02", "action": {"type":"attack","target":{"x":4,"y":5}},
                 "accepted": false, "reason": "not adjacent"}
              ]
            }
            """, WireOptions);

        Assert.NotNull(evt);
        Assert.Equal(12, evt.Turn);
        Assert.NotNull(evt.Observation);
        Assert.Equal("p01", evt.Observation.Players[0].PlayerId);
        Assert.Equal("resource", evt.Observation.Cells[0].Type);

        Assert.NotNull(evt.Results);
        Assert.Equal(2, evt.Results.Count);
        Assert.True(evt.Results[0].Accepted);
        Assert.Null(evt.Results[0].Action!.Target);
        Assert.NotNull(evt.Results[1].Action!.Target);
        Assert.Equal(4, evt.Results[1].Action!.Target!.X);
        Assert.Equal("not adjacent", evt.Results[1].Reason);
    }

    [Fact]
    public void JoinResponse_DecodesServerShape()
    {
        var join = JsonSerializer.Deserialize<JoinResponse>(
            """{"player_id":"p01","token":"a1b2c3","websocket_url":"/ws"}""", WireOptions);

        Assert.NotNull(join);
        Assert.Equal("p01", join.PlayerId);
        Assert.Equal("a1b2c3", join.Token);
        Assert.Equal("/ws", join.WebsocketUrl);
    }

    [Fact]
    public void ActionMessage_RoundTripsWithServerKeyNames()
    {
        // What the client sends must be what the server reads: type/turn/
        // actions[].{type,target} (api-spec §13), with no "target" key for
        // pass. Serialized with the options GameApiClient.SubmitActionAsync
        // uses, read back with the options the response path uses.
        var message = new ActionMessage
        {
            Type = "ACTION",
            Turn = 3,
            Actions = new List<TerritoryWars.Models.Action>
            {
                new() { Type = "pass" },
                new() { Type = "attack", Target = new Point { X = 6, Y = 7 } }
            }
        };

        var json = JsonSerializer.Serialize(message, SendOptions);
        // pass carries no keys besides "type" — no phantom target.
        Assert.Contains("""[{"type":"pass"},""", json);
        Assert.Contains("\"target\":{\"x\":6,\"y\":7}", json);

        var back = JsonSerializer.Deserialize<ActionMessage>(json, WireOptions);
        Assert.NotNull(back);
        Assert.Equal("ACTION", back.Type);
        Assert.Equal(3, back.Turn);
        Assert.Null(back.Actions[0].Target);
        Assert.Equal(6, back.Actions[1].Target!.X);
        Assert.Equal(7, back.Actions[1].Target!.Y);
    }
}
