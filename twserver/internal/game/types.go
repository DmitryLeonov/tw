package game

import "time"

type Config struct {
	MaxPlayers    int
	MaxTurns      int
	TurnDelay     time.Duration
	Width         int
	Height        int
	MarkRate      int
	MarkThreshold int
}

// Mark converts a territory count into the final grade ("mark"):
// territory rounded by MarkRate (MarkRate <= 0 means 1:1), clamped to
// [0, MarkThreshold]. This is the single scoring rule; presentation
// layers must not recompute it (AGENTS §3.3).
func (c Config) Mark(territory int) int {
	mark := territory
	if c.MarkRate > 0 {
		mark = (territory + c.MarkRate/2) / c.MarkRate
	}
	if mark > c.MarkThreshold {
		mark = c.MarkThreshold
	}
	if mark < 0 {
		mark = 0
	}
	return mark
}

// Player is the engine's internal participant state. It is never
// serialized to JSON: public views are PublicPlayer and Observation,
// built field by field by the engine (AGENTS §11).
type Player struct {
	ID         string
	Name       string
	Token      string
	X          int
	Y          int
	Energy     int
	Score      int
	Connected  bool
	Eliminated bool
}

// Status is the public match summary returned by /api/v1/leaderboard and
// /api/v1/results (api-spec §5). The JSON keys are part of the API
// contract consumed by the reference clients — change only via the spec.
type Status struct {
	MatchID        string `json:"match_id"`
	Turn           int    `json:"turn"`
	MaxTurns       int    `json:"max_turns"`
	GameOver       bool   `json:"game_over"`
	Players        int    `json:"players"`
	MaxPlayers     int    `json:"max_players"`
	PendingActions int    `json:"pending_actions"`
}

type Cell struct {
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Owner  string `json:"owner,omitempty"`
	Health int    `json:"health"`
	Type   string `json:"type"`
}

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
	ExpandTargets    []Point        `json:"expand_targets,omitempty"`
	AttackTargets    []Point        `json:"attack_targets,omitempty"`
	FortifyTargets   []Point        `json:"fortify_targets,omitempty"`
}

type PublicPlayer struct {
	ID         string `json:"player_id"`
	Name       string `json:"name"`
	X          int    `json:"x"`
	Y          int    `json:"y"`
	Score      int    `json:"score"`
	Energy     int    `json:"energy"`
	Territory  int    `json:"territory"`
	Connected  bool   `json:"connected"`
	Eliminated bool   `json:"eliminated"`
}

type Action struct {
	Type   string `json:"type"`
	Target *Point `json:"target,omitempty"`
}

type Point struct {
	X int `json:"x"`
	Y int `json:"y"`
}

type ActionMessage struct {
	Type    string   `json:"type"`
	Turn    int      `json:"turn"`
	Actions []Action `json:"actions"`
}

// Event is the event envelope sent to a player over WebSocket.
//
// Turn has `omitempty`, so events of turn 0 (the first turn, and the actions
// accepted before the match started) carry no "turn" field: a client must read
// a missing "turn" as 0, not as "this event has no turn" — turn 0 is a real
// playable turn (api-spec §11, audit #118). Events that never carry a turn
// (CONNECTED, GAME_OVER, STILL_ALIVE) are sent without the field.
type Event struct {
	Type        string       `json:"type"`
	Turn        int          `json:"turn,omitempty"`
	Message     string       `json:"message,omitempty"`
	Observation *Observation `json:"observation,omitempty"`
	Results     []Result     `json:"results,omitempty"`
}

type Result struct {
	Turn     int    `json:"turn"`
	PlayerID string `json:"player_id"`
	Action   Action `json:"action"`
	Accepted bool   `json:"accepted"`
	Reason   string `json:"reason,omitempty"`
}
