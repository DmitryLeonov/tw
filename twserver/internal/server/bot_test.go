package server

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"twserver/internal/game"
)

// --- CreateBot ---

func TestCreateBot_UnknownStrategy(t *testing.T) {
	_, err := CreateBot("test", BotStrategy("unknown"), 0)
	if err == nil {
		t.Fatal("expected error for unknown strategy")
	}
}

func TestCreateBot_AllStrategies(t *testing.T) {
	strategies := []BotStrategy{
		StrategyRandom,
		StrategyAggressive,
		StrategyDefensive,
		StrategyExpansion,
		StrategySimple,
	}
	for _, s := range strategies {
		agent, err := CreateBot("test-"+string(s), s, 42)
		if err != nil {
			t.Fatalf("CreateBot(%s): %v", s, err)
		}
		if agent.Name() != "test-"+string(s) {
			t.Errorf("expected name test-%s, got %s", s, agent.Name())
		}
		if agent.Strategy() != string(s) {
			t.Errorf("expected strategy %s, got %s", s, agent.Strategy())
		}
	}
}

// --- randomBot ---

func TestRandomBot_Decide(t *testing.T) {
	agent, err := CreateBot("random-test", StrategyRandom, 42)
	if err != nil {
		t.Fatal(err)
	}
	rng, ok := agent.(*randomBot)
	if !ok {
		t.Fatal("expected *randomBot")
	}

	obs := &game.Observation{Turn: 0, GameOver: false, Cells: []game.Cell{
		{X: 0, Y: 0, Owner: "p01", Type: "base", Health: 5},
	}}

	action, err := rng.Decide(context.Background(), obs)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if action == nil {
		t.Fatal("expected non-nil action")
	}
	valid := map[string]bool{"pass": true, "expand": true, "attack": true, "fortify": true}
	if !valid[action.Type] {
		t.Errorf("unexpected action type: %s", action.Type)
	}
}

func TestRandomBot_ContextCancelled(t *testing.T) {
	agent, _ := CreateBot("random-cancel", StrategyRandom, 42)
	rng := agent.(*randomBot)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	obs := &game.Observation{Turn: 0, GameOver: false, Cells: []game.Cell{
		{X: 0, Y: 0, Owner: "p01", Type: "base", Health: 5},
	}}

	// randomBot.Decide does not check context, so it should still return an action.
	action, err := rng.Decide(ctx, obs)
	if err != nil {
		t.Fatalf("expected no error on cancelled context, got: %v", err)
	}
	if action == nil {
		t.Fatal("expected non-nil action")
	}
}

// --- aggressiveBot ---

func TestAggressiveBot_Decide(t *testing.T) {
	agent, _ := CreateBot("agg-test", StrategyAggressive, 42)
	agg := agent.(*aggressiveBot)

	obs := &game.Observation{Turn: 0, GameOver: false, Cells: []game.Cell{
		{X: 0, Y: 0, Owner: "p01", Type: "base", Health: 5},
	}}

	action, err := agg.Decide(context.Background(), obs)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if action == nil {
		t.Fatal("expected non-nil action")
	}
	valid := map[string]bool{"pass": true, "expand": true, "attack": true, "fortify": true}
	if !valid[action.Type] {
		t.Errorf("unexpected action type: %s", action.Type)
	}
}

// --- defensiveBot ---

func TestDefensiveBot_Decide(t *testing.T) {
	agent, _ := CreateBot("def-test", StrategyDefensive, 42)
	def := agent.(*defensiveBot)

	obs := &game.Observation{Turn: 0, GameOver: false, Cells: []game.Cell{
		{X: 0, Y: 0, Owner: "p01", Type: "base", Health: 5},
	}}

	action, err := def.Decide(context.Background(), obs)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if action == nil {
		t.Fatal("expected non-nil action")
	}
	valid := map[string]bool{"pass": true, "expand": true, "attack": true, "fortify": true}
	if !valid[action.Type] {
		t.Errorf("unexpected action type: %s", action.Type)
	}
}

// --- expansionBot ---

func TestExpansionBot_Decide(t *testing.T) {
	agent, _ := CreateBot("exp-test", StrategyExpansion, 42)
	exp := agent.(*expansionBot)

	obs := &game.Observation{Turn: 0, GameOver: false, Cells: []game.Cell{
		{X: 0, Y: 0, Owner: "p01", Type: "base", Health: 5},
	}}

	action, err := exp.Decide(context.Background(), obs)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if action == nil {
		t.Fatal("expected non-nil action")
	}
	valid := map[string]bool{"pass": true, "expand": true, "attack": true, "fortify": true}
	if !valid[action.Type] {
		t.Errorf("unexpected action type: %s", action.Type)
	}
}

// --- BuildBotList ---

func TestBuildBotList_Disabled(t *testing.T) {
	agents, err := BuildBotList(&GameConfig{BotsEnabled: false, MaxPlayers: 20})
	if err != nil {
		t.Fatalf("BuildBotList: %v", err)
	}
	if agents != nil {
		t.Errorf("expected nil agents for disabled bots, got %d", len(agents))
	}
}

func TestBuildBotList_FillsMaxPlayers(t *testing.T) {
	agents, err := BuildBotList(&GameConfig{BotsEnabled: true, MaxPlayers: 20})
	if err != nil {
		t.Fatalf("BuildBotList: %v", err)
	}
	if len(agents) != 20 {
		t.Fatalf("expected 20 agents, got %d", len(agents))
	}
	for _, a := range agents {
		// Names are "Bot-aggressive-1", "Bot-defensive-2", "Bot-expansion-3", ...
		_ = a.Name()
	}
}

func TestBuildBotList_StrategyRotation(t *testing.T) {
	agents, err := BuildBotList(&GameConfig{BotsEnabled: true, MaxPlayers: 5})
	if err != nil {
		t.Fatalf("BuildBotList: %v", err)
	}
	if len(agents) != 5 {
		t.Fatalf("expected 5 agents, got %d", len(agents))
	}
	names := []string{"Bot-aggressive-1", "Bot-defensive-2", "Bot-expansion-3", "Bot-random-4", "Bot-simple-5"}
	for i, a := range agents {
		if a.Name() != names[i] {
			t.Errorf("agent %d: expected %s, got %s", i, names[i], a.Name())
		}
	}
}

// botRng returns the agent's private generator, or nil for strategies that
// do not use randomness (simpleBot).
func botRng(agent PlayerAgent) *rand.Rand {
	switch b := agent.(type) {
	case *randomBot:
		return b.rng
	case *aggressiveBot:
		return b.rng
	case *defensiveBot:
		return b.rng
	case *expansionBot:
		return b.rng
	default:
		return nil
	}
}

// TestBuildBotList_SeedUniqueness: every agent must own an independent
// generator seeded with bot_seed+i (default 42) — checking name uniqueness
// proves nothing about the seeds.
func TestBuildBotList_SeedUniqueness(t *testing.T) {
	agents, err := BuildBotList(&GameConfig{BotsEnabled: true, MaxPlayers: 5})
	if err != nil {
		t.Fatalf("BuildBotList: %v", err)
	}
	if len(agents) != 5 {
		t.Fatalf("got %d agents, want 5", len(agents))
	}
	for i, a := range agents {
		rng := botRng(a)
		if _, ok := a.(*simpleBot); ok {
			if rng != nil {
				t.Errorf("agent %d (%s): simpleBot must not carry a generator", i, a.Name())
			}
			continue
		}
		if rng == nil {
			t.Fatalf("agent %d (%s): expected a seeded generator", i, a.Name())
		}
		want := rand.New(rand.NewSource(int64(42 + i)))
		for k := 0; k < 5; k++ {
			if got, exp := rng.Int63(), want.Int63(); got != exp {
				t.Errorf("agent %d (%s): draw %d = %d, want %d (seed must be 42+%d)",
					i, a.Name(), k, got, exp, i)
				break
			}
		}
	}
}

// --- BotStrategy constants ---

func TestBotStrategyConstants(t *testing.T) {
	if StrategyRandom != "random" {
		t.Errorf("StrategyRandom = %q, want %q", StrategyRandom, "random")
	}
	if StrategyAggressive != "aggressive" {
		t.Errorf("StrategyAggressive = %q, want %q", StrategyAggressive, "aggressive")
	}
	if StrategyDefensive != "defensive" {
		t.Errorf("StrategyDefensive = %q, want %q", StrategyDefensive, "defensive")
	}
	if StrategyExpansion != "expansion" {
		t.Errorf("StrategyExpansion = %q, want %q", StrategyExpansion, "expansion")
	}
	if StrategySimple != "simple" {
		t.Errorf("StrategySimple = %q, want %q", StrategySimple, "simple")
	}
}

// --- Bot decision timeout ---

func TestBot_DecideWithTimeout(t *testing.T) {
	agent, _ := CreateBot("timeout-test", StrategyRandom, 42)

	obs := &game.Observation{Turn: 0, GameOver: false, Cells: []game.Cell{
		{X: 0, Y: 0, Owner: "p01", Type: "base", Health: 5},
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	action, err := agent.Decide(ctx, obs)
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if action == nil {
		t.Fatal("expected non-nil action")
	}
}

// --- botPlayer decision timeout (twserver/AGENTS §6.1: per-bot timeout) ---

// blockingAgent never returns until its context is cancelled.
type blockingAgent struct{}

func (blockingAgent) Name() string     { return "blocker" }
func (blockingAgent) Strategy() string { return "blocking" }
func (a blockingAgent) Decide(ctx context.Context, obs *game.Observation) (*game.Action, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// ignoringAgent hangs for up to 10s regardless of ctx (simulating a truly
// stuck strategy) — the wrapper must still bound the decision so the bot
// loop cannot block; the goroutine self-exits to avoid leaking in tests.
type ignoringAgent struct{}

func (ignoringAgent) Name() string     { return "hanger" }
func (ignoringAgent) Strategy() string { return "hanging" }
func (a ignoringAgent) Decide(ctx context.Context, obs *game.Observation) (*game.Action, error) {
	time.Sleep(10 * time.Second)
	return nil, fmt.Errorf("hanger finished late")
}

func TestBotPlayer_DecisionTimeout_BlockedByContext(t *testing.T) {
	engine := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 5, TurnDelay: 50 * time.Millisecond, Width: 5, Height: 5})
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	bp := newBotPlayer(blockingAgent{}, "p01", rm, engine, 100*time.Millisecond, &botLogger{})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := bp.decide(ctx, &game.Observation{Turn: 0})
	if err == nil {
		t.Fatal("expected error for blocked decision")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("decide blocked too long: %v", time.Since(start))
	}
}

func TestBotPlayer_DecisionTimeout_HungStrategyTimedOut(t *testing.T) {
	engine := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 5, TurnDelay: 50 * time.Millisecond, Width: 5, Height: 5})
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	bp := newBotPlayer(ignoringAgent{}, "p01", rm, engine, 100*time.Millisecond, &botLogger{})

	start := time.Now()
	_, err := bp.decide(context.Background(), &game.Observation{Turn: 0})
	if err == nil {
		t.Fatal("expected timeout error for ctx-ignoring strategy")
	}
	if d := time.Since(start); d < 90*time.Millisecond || d > 1*time.Second {
		t.Fatalf("decision timeout not enforced, elapsed=%v", d)
	}
}

func TestBotPlayer_DecisionTimeout_NormalAgent(t *testing.T) {
	agent, _ := CreateBot("simple-test", StrategySimple, 42)
	engine := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 5, TurnDelay: 50 * time.Millisecond, Width: 5, Height: 5})
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	bp := newBotPlayer(agent, "p01", rm, engine, 2*time.Second, &botLogger{})

	action, err := bp.decide(context.Background(), &game.Observation{Turn: 0, Energy: 5})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if action == nil {
		t.Fatal("expected non-nil action")
	}
}

func TestBotPlayer_DefaultDecisionTimeout(t *testing.T) {
	engine := game.NewEngine(game.Config{MaxPlayers: 2, MaxTurns: 5, TurnDelay: 50 * time.Millisecond, Width: 5, Height: 5})
	gameStarted := make(chan struct{})
	rm := NewRoundManager(engine, gameStarted)
	rm.SetResultsDir(t.TempDir())
	bp := newBotPlayer(ignoringAgent{}, "p01", rm, engine, 0, &botLogger{})
	if bp.decisionTimeout != defaultBotDecisionTimeout {
		t.Errorf("expected default %v, got %v", defaultBotDecisionTimeout, bp.decisionTimeout)
	}
}

// TestBuildBotList_SeedFromConfig: bot_seed from config makes bot
// decisions reproducible across runs — same seed, same observation,
// same action (twserver AGENTS §6.2: воспроизводимость при одинаковом
// seed).
func TestBuildBotList_SeedFromConfig(t *testing.T) {
	seed := int64(7)
	cfg := &GameConfig{BotsEnabled: true, MaxPlayers: 5, BotSeed: &seed}
	list1, err := BuildBotList(cfg)
	if err != nil {
		t.Fatalf("BuildBotList: %v", err)
	}
	list2, err := BuildBotList(cfg)
	if err != nil {
		t.Fatalf("BuildBotList: %v", err)
	}
	// Rotation: aggressive, defensive, expansion, random, simple.
	// The random bot consumes its rng the most visibly.
	b1, b2 := list1[3], list2[3]
	if b1.Name() != "Bot-random-4" || b2.Name() != "Bot-random-4" {
		t.Fatalf("expected Bot-random-4, got %s / %s", b1.Name(), b2.Name())
	}
	obs := &game.Observation{
		Turn:          0,
		Energy:        10,
		ExpandTargets: []game.Point{{X: 1, Y: 0}, {X: 0, Y: 1}, {X: 2, Y: 2}, {X: 3, Y: 3}, {X: 4, Y: 4}},
		AttackTargets: []game.Point{{X: 5, Y: 5}, {X: 6, Y: 6}},
	}
	ctx := context.Background()
	a1, err := b1.Decide(ctx, obs)
	if err != nil {
		t.Fatalf("Decide 1: %v", err)
	}
	a2, err := b2.Decide(ctx, obs)
	if err != nil {
		t.Fatalf("Decide 2: %v", err)
	}
	if a1.Type != a2.Type {
		t.Fatalf("same seed must reproduce action type: %s vs %s", a1.Type, a2.Type)
	}
	t1, t2 := "-", "-"
	if a1.Target != nil {
		t1 = fmt.Sprintf("%d,%d", a1.Target.X, a1.Target.Y)
	}
	if a2.Target != nil {
		t2 = fmt.Sprintf("%d,%d", a2.Target.X, a2.Target.Y)
	}
	if t1 != t2 {
		t.Fatalf("same seed must reproduce target: %s vs %s", t1, t2)
	}
}
