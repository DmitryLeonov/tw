package strategy

import (
	"fmt"
	"log/slog"

	"twclient/internal/models"
)

// SimpleStrategy implements a basic heuristic-based decision loop.
//
// Priority order:
//  1. Attack the first adjacent enemy cell found (if energy >= 2 and weakest
//     cell health > 3) — same target-choice rule as the server simpleBot and
//     the Python/C# reference strategies (AGENTS §18.3).
//  2. Expand into an adjacent neutral cell (if energy >= 1).
//  3. Fortify the weakest owned cell (if energy >= 2).
//  4. Pass.
//
// Defensive fallback: when weakest cell health <= 3, attack is skipped.
// Priority becomes: fortify weakest > expand > pass.
type SimpleStrategy struct {
	logger *slog.Logger
}

// NewSimpleStrategy creates a SimpleStrategy with the given logger.
func NewSimpleStrategy(logger *slog.Logger) *SimpleStrategy {
	if logger == nil {
		logger = slog.Default()
	}
	return &SimpleStrategy{logger: logger}
}

// Decide evaluates the observation and returns the best action.
func (s *SimpleStrategy) Decide(obs *models.Observation) *models.Action {
	if obs == nil {
		return nil
	}

	playerID := obs.PlayerID

	// Build lookup maps for quick access.
	cellsByCoord := make(map[string]*models.Cell, len(obs.Cells))
	for i := range obs.Cells {
		c := &obs.Cells[i]
		key := fmt.Sprintf("%d,%d", c.X, c.Y)
		cellsByCoord[key] = c
	}

	// Collect our owned cells and their coordinates.
	ownedCells := make([]*models.Cell, 0)
	for i := range obs.Cells {
		c := &obs.Cells[i]
		if c.Owner == playerID {
			ownedCells = append(ownedCells, c)
		}
	}

	// Find weakest cell health and coordinate for defensive awareness.
	weakestHealth := 999
	var weakestCell *models.Cell
	for _, c := range ownedCells {
		if c.Health < weakestHealth {
			weakestHealth = c.Health
			weakestCell = c
		}
	}

	// Defensive fallback: when weakest cell health <= 3, prioritize survival.
	// Fortify weakest cell > expand > pass. Attack is skipped to prevent
	// losing all territory when under pressure from enemy counter-attacks.
	if weakestHealth <= 3 {
		// Priority 1: Fortify weakest cell (costs 2 energy).
		if obs.Energy >= 2 {
			s.logger.Info("deciding fortify (defensive)", "turn", obs.Turn, "x", weakestCell.X, "y", weakestCell.Y, "health", weakestCell.Health, "weakest", weakestHealth)
			return &models.Action{Type: "fortify", Target: &models.Point{X: weakestCell.X, Y: weakestCell.Y}}
		}
		// Priority 2: Expand to recover territory (costs 1 energy).
		expandTargets := s.findAdjacentNeutralCells(obs, playerID, cellsByCoord)
		if len(expandTargets) > 0 && obs.Energy >= 1 {
			target := expandTargets[0]
			s.logger.Info("deciding expand (recover)", "turn", obs.Turn, "x", target.X, "y", target.Y, "weakest", weakestHealth)
			return &models.Action{Type: "expand", Target: &models.Point{X: target.X, Y: target.Y}}
		}
		s.logger.Info("deciding pass (defensive)", "turn", obs.Turn, "weakest", weakestHealth)
		return &models.Action{Type: "pass"}
	}

	// Find adjacent enemy cells (attack candidates).
	attackTargets := s.findAdjacentEnemyCells(obs, playerID, cellsByCoord)
	if len(attackTargets) > 0 && obs.Energy >= 2 {
		// Attack the FIRST adjacent enemy found, not the weakest one: the
		// server simpleBot takes AttackTargets[0] ("always picks the first
		// available target") and the Python/C# reference strategies take the
		// first enemy their scan finds. Picking by health here would make
		// the Go client play differently from the other references
		// (AGENTS §18.3).
		target := attackTargets[0]
		s.logger.Info("deciding attack", "turn", obs.Turn, "x", target.X, "y", target.Y, "health", target.Health)
		return &models.Action{Type: "attack", Target: &models.Point{X: target.X, Y: target.Y}}
	}

	// Find adjacent neutral cells (expand candidates).
	expandTargets := s.findAdjacentNeutralCells(obs, playerID, cellsByCoord)
	if len(expandTargets) > 0 && obs.Energy >= 1 {
		target := expandTargets[0]
		s.logger.Info("deciding expand", "turn", obs.Turn, "x", target.X, "y", target.Y)
		return &models.Action{Type: "expand", Target: &models.Point{X: target.X, Y: target.Y}}
	}

	// Priority 3: Fortify weakest cell (costs 2 energy). A player that owns
	// nothing has no cell to fortify — pass instead of dereferencing nil
	// (an observation with no cells is malformed but must not crash the
	// client). A malformed map size (Width/Height 0 while cells exist) is a
	// strategy-level panic — the game loop recovers from Decide panics and
	// routes them through connection recovery.
	if weakestCell != nil && obs.Energy >= 2 {
		s.logger.Info("deciding fortify", "turn", obs.Turn, "x", weakestCell.X, "y", weakestCell.Y, "health", weakestCell.Health)
		return &models.Action{Type: "fortify", Target: &models.Point{X: weakestCell.X, Y: weakestCell.Y}}
	}

	s.logger.Info("deciding pass", "turn", obs.Turn, "reason", "no valid action")
	return nil
}

// findAdjacentEnemyCells returns cells adjacent to any owned cell that belong
// to an enemy player.
func (s *SimpleStrategy) findAdjacentEnemyCells(obs *models.Observation, playerID string, cellsByCoord map[string]*models.Cell) []*models.Cell {
	ownedCells := make([]*models.Cell, 0)
	for i := range obs.Cells {
		c := &obs.Cells[i]
		if c.Owner == playerID {
			ownedCells = append(ownedCells, c)
		}
	}

	seen := make(map[string]bool)
	enemies := make([]*models.Cell, 0)

	for _, own := range ownedCells {
		for _, dir := range dirs {
			// Wrap around edges (toroidal map)
			x := (own.X + dir[0] + obs.Width) % obs.Width
			y := (own.Y + dir[1] + obs.Height) % obs.Height
			key := fmt.Sprintf("%d,%d", x, y)
			if neighbor, ok := cellsByCoord[key]; ok {
				if neighbor.Owner != "" && neighbor.Owner != playerID && !seen[key] {
					seen[key] = true
					enemies = append(enemies, neighbor)
				}
			}
		}
	}

	return enemies
}

// findAdjacentNeutralCells returns cells adjacent to any owned cell that are
// neutral (no owner).
func (s *SimpleStrategy) findAdjacentNeutralCells(obs *models.Observation, playerID string, cellsByCoord map[string]*models.Cell) []*models.Cell {
	ownedCells := make([]*models.Cell, 0)
	for i := range obs.Cells {
		c := &obs.Cells[i]
		if c.Owner == playerID {
			ownedCells = append(ownedCells, c)
		}
	}

	seen := make(map[string]bool)
	neutrals := make([]*models.Cell, 0)

	for _, own := range ownedCells {
		for _, dir := range dirs {
			// Wrap around edges (toroidal map)
			x := (own.X + dir[0] + obs.Width) % obs.Width
			y := (own.Y + dir[1] + obs.Height) % obs.Height
			key := fmt.Sprintf("%d,%d", x, y)
			if neighbor, ok := cellsByCoord[key]; ok {
				if neighbor.Owner == "" && !seen[key] {
					seen[key] = true
					neutrals = append(neutrals, neighbor)
				}
			}
		}
	}

	return neutrals
}

// dirs are the four cardinal directions (dx, dy).
var dirs = [][2]int{
	{-1, 0}, // left
	{1, 0},  // right
	{0, -1}, // up
	{0, 1},  // down
}
