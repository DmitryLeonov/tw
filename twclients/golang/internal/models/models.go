package models

// Cell represents a single cell on the game map.
type Cell struct {
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Owner  string `json:"owner,omitempty"`
	Health int    `json:"health"`
	Type   string `json:"type"`
}

// PublicPlayer represents a player as seen in the observation.
type PublicPlayer struct {
	PlayerID   string `json:"player_id"`
	X          int    `json:"x"`
	Y          int    `json:"y"`
	Score      int    `json:"score"`
	Connected  bool   `json:"connected"`
	Eliminated bool   `json:"eliminated"`
}

// Observation is the full game state snapshot returned by the server.
type Observation struct {
	MatchID          string         `json:"match_id"`
	PlayerID         string         `json:"player_id"`
	Turn             int            `json:"turn"`
	GameOver         bool           `json:"game_over"`
	Width            int            `json:"width"`
	Height           int            `json:"height"`
	Energy           int            `json:"energy"`
	Score            int            `json:"score"`
	Cells            []Cell         `json:"cells"`
	Players          []PublicPlayer `json:"players"`
	AvailableActions []string       `json:"available_actions"`
}

// Action represents a single game action to submit.
type Action struct {
	Type   string `json:"type"`
	Target *Point `json:"target,omitempty"`
}

// Point is a coordinate on the game map.
type Point struct {
	X int `json:"x"`
	Y int `json:"y"`
}

// ActionMessage is the JSON payload sent over WebSocket each turn.
type ActionMessage struct {
	Type    string   `json:"type"`
	Turn    int      `json:"turn"`
	Actions []Action `json:"actions"`
}

// JoinResponse is returned by POST /api/v1/join.
type JoinResponse struct {
	PlayerID     string `json:"player_id"`
	Token        string `json:"token"`
	WebsocketURL string `json:"websocket_url"`
}

// Event is a server-to-client event received over WebSocket.
//
// Observation is the payload of the OBSERVATION event — the state channel of
// the canonical interaction scheme (twclients/AGENTS §6.1). The server sends
// it on connect and after every TURN_RESOLVED
// (twserver/internal/server/round_manager.go); GAME_OVER carries none, which
// is why the final state is read over HTTP instead.
type Event struct {
	Type        string       `json:"type"`
	Turn        int          `json:"turn,omitempty"`
	Message     string       `json:"message,omitempty"`
	Observation *Observation `json:"observation,omitempty"`
	Results     []Result     `json:"results,omitempty"`
}

// Result is a single action result in a turn.
// Mirrors the server's Result (twserver/internal/game/types.go): the
// action itself is a nested object, not a flat "action_type" string
// (audit #55 — the old tag never matched any server field).
type Result struct {
	Turn     int    `json:"turn"`
	PlayerID string `json:"player_id"`
	Action   Action `json:"action"`
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}
