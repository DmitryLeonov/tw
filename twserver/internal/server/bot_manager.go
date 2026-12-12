package server

import (
	"context"
	"fmt"
	"sync"
	"time"

	"twserver/internal/game"
)

// BotManager creates and manages built-in bot players.
// Bots are registered with the engine and RoundManager, then run
// their decision loops in separate goroutines.
type BotManager struct {
	engine       *game.Engine
	roundManager *RoundManager
	bots         []*botPlayer
	logger       *botLogger
	mu           sync.Mutex
	ctx          context.Context
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	botIDs       map[string]bool
	botNames     map[string]string // playerID -> agent name (for outcome logging)
	agents       []PlayerAgent     // pre-built agent list from config
	// decisionTimeout bounds each bot Decide call (0 -> default).
	decisionTimeout time.Duration
}

// NewBotManager creates a new BotManager with a pre-built list of agents.
// Bots are NOT started here — they are started on demand via StartBotsOnDemand.
func NewBotManager(engine *game.Engine, rm *RoundManager, agents []PlayerAgent) *BotManager {
	ctx, cancel := context.WithCancel(context.Background())
	bm := &BotManager{
		engine:       engine,
		roundManager: rm,
		logger:       &botLogger{},
		ctx:          ctx,
		cancel:       cancel,
		botIDs:       make(map[string]bool),
		botNames:     make(map[string]string),
		agents:       agents,
	}
	// The RoundManager is the only component that sees the engine verdict
	// for submitted actions; route it into the bot history so accepted/
	// rejected reflects reality (twserver/AGENTS §9).
	rm.SetActionOutcome(bm.recordOutcome)
	return bm
}

// Shutdown stops all bots and waits for their loops to finish.
// After Shutdown, a new context must be created via ResetContext() before
// calling StartBotsOnDemand again.
func (bm *BotManager) Shutdown() {
	// ctx/cancel are guarded by bm.mu (twserver/AGENTS §7); wg.Wait runs
	// outside the lock — bot goroutines never take bm.mu.
	bm.mu.Lock()
	cancel := bm.cancel
	bm.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	bm.wg.Wait()
	bm.mu.Lock()
	bm.bots = nil
	bm.botIDs = make(map[string]bool)
	bm.botNames = make(map[string]string)
	bm.mu.Unlock()
}

// recordOutcome logs the factual engine verdict for an action into the bot
// history. Registered with the RoundManager as the action outcome handler;
// ignored for WS players (they receive ERROR / TURN_RESOLVED events instead).
func (bm *BotManager) recordOutcome(playerID string, turn int, actionType string, accepted bool, reason string) {
	bm.mu.Lock()
	name, isBot := bm.botNames[playerID]
	bm.mu.Unlock()
	if !isBot {
		return
	}

	bm.logger.Log(BotLogEntry{
		Turn:       turn,
		PlayerID:   playerID,
		PlayerName: name,
		ActionType: actionType,
		Accepted:   accepted,
		Reason:     reason,
	})
}

// SetDecisionTimeout bounds every bot's single Decide call.
func (bm *BotManager) SetDecisionTimeout(d time.Duration) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.decisionTimeout = d
}

// ResetContext creates a fresh context for bots after Shutdown.
func (bm *BotManager) ResetContext() {
	ctx, cancel := context.WithCancel(context.Background())
	bm.mu.Lock()
	bm.ctx = ctx
	bm.cancel = cancel
	bm.mu.Unlock()
}

// StartBotsOnDemand registers `count` bots from the pre-built agent list.
// Bots start playing immediately.
func (bm *BotManager) StartBotsOnDemand(count int) error {
	bm.mu.Lock()
	defer bm.mu.Unlock()

	if count <= 0 || len(bm.agents) == 0 {
		return nil
	}

	// Take only the first `count` agents.
	agents := bm.agents[:count]

	// Snapshot the bot context under bm.mu and hand it to the goroutines
	// directly: reading bm.ctx later from the goroutine would race with
	// ResetContext (twserver/AGENTS §7).
	ctx := bm.ctx

	for i, agent := range agents {
		player, err := bm.engine.Join(agent.Name())
		if err != nil {
			// Roll back already-registered bots.
			for j := 0; j < i; j++ {
				bm.bots[j].roundManager.Disconnect(bm.bots[j].playerID, 0)
			}
			return fmt.Errorf("failed to register bot %s: %w", agent.Name(), err)
		}

		bm.roundManager.ConnectBot(player.ID)

		bp := newBotPlayer(agent, player.ID, bm.roundManager, bm.engine, bm.decisionTimeout, bm.logger, 0, nil)
		bm.bots = append(bm.bots, bp)
		bm.botIDs[player.ID] = true
		bm.botNames[player.ID] = agent.Name()

		bm.wg.Add(1)
		go func(bp *botPlayer, ctx context.Context) {
			defer bm.wg.Done()
			bp.Run(ctx)
		}(bp, ctx)
	}

	return nil
}

// HumanPlayerCount returns the number of non-bot players currently in the engine.
func (bm *BotManager) HumanPlayerCount() int {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	return len(bm.engine.Players()) - len(bm.botIDs)
}

// LogEntries returns all bot action log entries.
func (bm *BotManager) LogEntries() []BotLogEntry {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	return bm.logger.Entries()
}

// Count returns the number of active bots.
func (bm *BotManager) Count() int {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	return len(bm.bots)
}

// BotIDs returns the set of player IDs that belong to bots.
func (bm *BotManager) BotIDs() map[string]bool {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	out := make(map[string]bool, len(bm.botIDs))
	for k, v := range bm.botIDs {
		out[k] = v
	}
	return out
}

// BuildBotList creates a list of PlayerAgents for bots.
// Strategies rotate through the 5 available types.
// Each bot gets a unique seed = baseSeed + index.
// BuildBotList creates built-in bot agents from configuration: one per
// player slot (bots fill the slots left empty by human players).
// Strategies rotate sequentially (aggressive, defensive, expansion,
// random, simple); each agent gets an independent generator seeded
// with bot_seed+i (bot_seed defaults to 42).
func BuildBotList(cfg *GameConfig) ([]PlayerAgent, error) {
	if cfg == nil || !cfg.BotsEnabled {
		return nil, nil
	}

	count := cfg.MaxPlayers
	seed := int64(42)
	if cfg.BotSeed != nil {
		seed = *cfg.BotSeed
	}

	strategies := []BotStrategy{
		StrategyAggressive,
		StrategyDefensive,
		StrategyExpansion,
		StrategyRandom,
		StrategySimple,
	}

	var agents []PlayerAgent
	for i := 0; i < count; i++ {
		strategy := strategies[i%len(strategies)]
		name := fmt.Sprintf("Bot-%s-%d", strategy, i+1)
		agent, err := CreateBot(name, strategy, seed+int64(i))
		if err != nil {
			return nil, err
		}
		agents = append(agents, agent)
	}

	return agents, nil
}
