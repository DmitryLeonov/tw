package server

import (
	"context"
	"fmt"
	"log"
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
	agents       []PlayerAgent     // current roster (rebuilt per start when agentFactory is set)
	// agentFactory rebuilds the roster from configuration on every
	// StartBotsOnDemand call, so no strategy state (RNG streams) survives
	// a match. Without it the manager keeps the list it was built with.
	agentFactory func() ([]PlayerAgent, error)
	// decisionTimeout bounds each bot Decide call (0 -> default).
	decisionTimeout time.Duration
}

// NewBotManager creates a new BotManager with an initial list of agents.
// Bots are NOT started here — they are started on demand via
// StartBotsOnDemand. Production wires a factory (SetAgentFactory) so each
// match starts with freshly built agents; the static list stays for
// hand-built managers in tests.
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

// SetAgentFactory installs a factory that rebuilds the agent list from
// configuration on every StartBotsOnDemand call. The production server
// uses it so every match begins with fresh agents — a rebuilt list carries
// the same names, strategies and seeds, but each agent's RNG stream starts
// from the configured seed again (no state crosses matches).
func (bm *BotManager) SetAgentFactory(f func() ([]PlayerAgent, error)) {
	bm.mu.Lock()
	defer bm.mu.Unlock()
	bm.agentFactory = f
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

// ResetContext creates a fresh context for bots after Shutdown. The bot
// action history belongs to a match, so it starts empty with the new
// context.
func (bm *BotManager) ResetContext() {
	ctx, cancel := context.WithCancel(context.Background())
	bm.mu.Lock()
	bm.ctx = ctx
	bm.cancel = cancel
	bm.mu.Unlock()
	bm.logger.Reset()
}

// StartBotsOnDemand registers `count` bots from the current agent list.
// Bots start playing immediately. When an agent factory is installed
// (production), the roster is rebuilt from config here — on every call —
// so each match starts with fresh agents and fresh RNG streams.
// StartBotsOnDemand registers and starts up to count built-in bots.
//
// A name already held by another player (a human who legitimately took a
// name from the bot rotation, or an operator reservation) only skips that
// one agent — the rest of the roster still starts.
//
// For every other registration failure the operation is all-or-nothing:
// everything this call did is undone — the started decision loops are
// stopped and waited for, the engine players and their cells are removed,
// and the RoundManager bookkeeping is dropped. A half-registered bot would
// occupy a slot and leave the engine waiting for an action that never
// arrives (twserver/AGENTS §3.1, §7).
func (bm *BotManager) StartBotsOnDemand(count int) error {
	// Unlocked explicitly rather than deferred: the rollback path has to
	// wait for bot goroutines, and bm.mu must not be held while it does
	// (see the rollback below).
	bm.mu.Lock()

	// Fresh roster per match: rebuild before selecting agents, so a
	// strategy's state never leaks from one match into the next. A
	// factory failure leaves the previous roster untouched and aborts
	// the start (the caller logs it and the match runs without bots).
	if bm.agentFactory != nil {
		list, err := bm.agentFactory()
		if err != nil {
			bm.mu.Unlock()
			return fmt.Errorf("bot setup failed: %w", err)
		}
		bm.agents = list
	}

	if count <= 0 || len(bm.agents) == 0 {
		bm.mu.Unlock()
		return nil
	}
	// Never slice past the available agents: an oversized request starts
	// what exists instead of panicking.
	if count > len(bm.agents) {
		count = len(bm.agents)
	}

	firstNew := len(bm.bots)
	type startedBot struct {
		playerID string
		cancel   context.CancelFunc
	}
	var started []startedBot
	var startErr error

	for i := 0; i < count; i++ {
		agent := bm.agents[i]

		// A human may have registered this exact name before the match
		// started — /join does not forbid names from the bot rotation.
		// Such a collision skips just this agent; the rest of the roster
		// still starts. The pre-check is race-free: both
		// /join and StartGame hold the server mutex.
		if bm.engine.NameTaken(agent.Name()) {
			log.Printf("Bot %s skipped: name already taken", agent.Name())
			continue
		}

		player, err := bm.engine.Join(agent.Name())
		if err != nil {
			startErr = fmt.Errorf("failed to register bot %s: %w", agent.Name(), err)
			break
		}
		// Bots are participants too, so the log has to show their
		// registration the same way it shows a REST join (AGENTS §12).
		log.Printf("Player %s (%s) registered (bot)", player.ID, agent.Name())

		bm.roundManager.ConnectBot(player.ID)

		bp := newBotPlayer(agent, player.ID, bm.roundManager, bm.engine, bm.decisionTimeout, bm.logger)
		bm.bots = append(bm.bots, bp)
		bm.botIDs[player.ID] = true
		bm.botNames[player.ID] = agent.Name()

		// Each bot loop gets a context derived from the manager context so
		// a rollback can stop exactly the bots started by this call. The
		// goroutine releases it when Run returns.
		runCtx, cancelRun := context.WithCancel(bm.ctx)
		started = append(started, startedBot{playerID: player.ID, cancel: cancelRun})

		bm.wg.Add(1)
		go func(bp *botPlayer, ctx context.Context, cancel context.CancelFunc) {
			defer bm.wg.Done()
			defer cancel()
			bp.Run(ctx)
		}(bp, runCtx, cancelRun)
	}

	if startErr == nil {
		bm.mu.Unlock()
		return nil
	}

	// Rollback: stop the loops of this call, then remove their engine and
	// RoundManager state. Same order as Shutdown: cancel, release bm.mu,
	// wg.Wait, relock, tear state down. bm.mu is not held while waiting —
	// a bot goroutine can be inside RoundManager.SubmitAction, and the
	// event loop reaches bm.mu through the outcome handler
	// (rm.SetActionOutcome -> recordOutcome), so holding it across the
	// wait would stall the match for as long as that send blocks.
	for _, b := range started {
		b.cancel()
	}
	bm.mu.Unlock()
	bm.wg.Wait()
	bm.mu.Lock()
	for _, b := range started {
		bm.roundManager.Forget(b.playerID)
		bm.engine.RemovePlayer(b.playerID)
		delete(bm.botIDs, b.playerID)
		delete(bm.botNames, b.playerID)
	}
	bm.bots = bm.bots[:firstNew]
	bm.mu.Unlock()

	return startErr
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
