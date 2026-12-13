package strategy

import (
	"io"
	"log/slog"
	"testing"

	"twclient/internal/models"
)

func newTestStrategy() *SimpleStrategy {
	return NewSimpleStrategy(slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// obs builds an observation from a cell list on a width x height map.
func obs(width, height, energy int, cells ...models.Cell) *models.Observation {
	return &models.Observation{
		MatchID:  "m1",
		PlayerID: "p01",
		Turn:     1,
		Width:    width,
		Height:   height,
		Energy:   energy,
		Cells:    cells,
	}
}

func cell(x, y int, owner string, health int) models.Cell {
	return models.Cell{X: x, Y: y, Owner: owner, Health: health, Type: "plains"}
}

func mustTarget(t *testing.T, a *models.Action) *models.Point {
	t.Helper()
	if a == nil {
		t.Fatal("expected action, got nil")
	}
	if a.Target == nil {
		t.Fatalf("expected target on %s action", a.Type)
	}
	return a.Target
}

func TestDecide_NilObservation(t *testing.T) {
	if got := newTestStrategy().Decide(nil); got != nil {
		t.Errorf("expected nil for nil observation, got %+v", got)
	}
}

// A player that owns nothing must pass, not panic: there is no cell to
// fortify (this previously dereferenced a nil weakestCell at energy >= 2).
func TestDecide_NoOwnedCellsPasses(t *testing.T) {
	o := obs(10, 10, 5,
		cell(2, 2, "p02", 10),
		cell(7, 7, "", 5),
	)
	got := newTestStrategy().Decide(o)
	if got != nil {
		t.Errorf("expected nil (pass) with no owned cells, got %+v", got)
	}
}

// Priority 1: attack the FIRST adjacent enemy found — parity with the server
// simpleBot (AttackTargets[0]) and the Python/C# strategies, not the weakest
// one (AGENTS §18.3, audit #184). Scan order is the dirs list over owned
// cells: left of (5,5) comes before right.
func TestDecide_AttacksFirstAdjacentEnemy(t *testing.T) {
	o := obs(10, 10, 5,
		cell(5, 5, "p01", 10),
		cell(4, 5, "p02", 8),
		cell(6, 5, "p02", 2),
		cell(5, 6, "", 5),
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "attack" {
		t.Fatalf("expected attack, got %+v", got)
	}
	pt := mustTarget(t, got)
	if pt.X != 4 || pt.Y != 5 {
		t.Errorf("expected attack on first enemy found (4,5), got (%d,%d)", pt.X, pt.Y)
	}
}

// Attack requires energy >= 2; with 1 energy expand (cost 1) wins instead.
func TestDecide_AttackNeedsTwoEnergy(t *testing.T) {
	o := obs(10, 10, 1,
		cell(5, 5, "p01", 10),
		cell(4, 5, "p02", 1),
		cell(6, 5, "", 5),
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "expand" {
		t.Fatalf("expected expand at energy 1, got %+v", got)
	}
	pt := mustTarget(t, got)
	if pt.X != 6 || pt.Y != 5 {
		t.Errorf("expected expand into (6,5), got (%d,%d)", pt.X, pt.Y)
	}
}

// Defensive fallback: weakest owned health <= 3 skips attack and fortifies.
func TestDecide_DefensiveFortify(t *testing.T) {
	o := obs(10, 10, 5,
		cell(5, 5, "p01", 3),
		cell(4, 5, "p02", 1),
		cell(6, 5, "", 5),
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "fortify" {
		t.Fatalf("expected defensive fortify, got %+v", got)
	}
	pt := mustTarget(t, got)
	if pt.X != 5 || pt.Y != 5 {
		t.Errorf("expected fortify of weakest owned (5,5), got (%d,%d)", pt.X, pt.Y)
	}
}

// Defensive, not enough to fortify: expand to recover territory instead.
func TestDecide_DefensiveExpand(t *testing.T) {
	o := obs(10, 10, 1,
		cell(5, 5, "p01", 2),
		cell(4, 5, "p02", 1),
		cell(6, 5, "", 5),
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "expand" {
		t.Fatalf("expected defensive expand at energy 1, got %+v", got)
	}
}

// Defensive, no energy at all: explicit pass action.
func TestDecide_DefensivePass(t *testing.T) {
	o := obs(10, 10, 0,
		cell(5, 5, "p01", 2),
		cell(6, 5, "", 5),
	)
	got := newTestStrategy().Decide(o)
	if got == nil || got.Type != "pass" {
		t.Fatalf("expected pass action, got %+v", got)
	}
	if got.Target != nil {
		t.Errorf("pass must not carry a target, got %+v", got.Target)
	}
}

// No adjacent enemies: expand into adjacent neutral cell.
func TestDecide_ExpandsIntoAdjacentNeutral(t *testing.T) {
	o := obs(10, 10, 5,
		cell(5, 5, "p01", 10),
		cell(5, 6, "", 5),
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "expand" {
		t.Fatalf("expected expand, got %+v", got)
	}
	pt := mustTarget(t, got)
	if pt.X != 5 || pt.Y != 6 {
		t.Errorf("expected expand into (5,6), got (%d,%d)", pt.X, pt.Y)
	}
}

// Nothing adjacent: fortify the weakest owned cell.
func TestDecide_FortifiesWeakestWhenIsolated(t *testing.T) {
	o := obs(20, 20, 2,
		cell(5, 5, "p01", 8),
		cell(15, 15, "p01", 6), // weakest, far away
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "fortify" {
		t.Fatalf("expected fortify, got %+v", got)
	}
	pt := mustTarget(t, got)
	if pt.X != 15 || pt.Y != 15 {
		t.Errorf("expected fortify of weakest (15,15), got (%d,%d)", pt.X, pt.Y)
	}
}

// No affordable action at all (energy 0): pass is reported as nil.
func TestDecide_PassWhenNoEnergy(t *testing.T) {
	o := obs(10, 10, 0,
		cell(5, 5, "p01", 10),
		cell(4, 5, "p02", 5),
		cell(6, 5, "", 5),
	)
	if got := newTestStrategy().Decide(o); got != nil {
		t.Errorf("expected nil (pass) at energy 0, got %+v", got)
	}
}

// Map is toroidal: a cell at (0,0) is adjacent to (width-1, 0).
func TestDecide_ToroidalAdjacency(t *testing.T) {
	o := obs(10, 10, 5,
		cell(0, 0, "p01", 10),
		cell(9, 0, "p02", 7),
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "attack" {
		t.Fatalf("expected attack across the wrap edge, got %+v", got)
	}
	pt := mustTarget(t, got)
	if pt.X != 9 || pt.Y != 0 {
		t.Errorf("expected attack on (9,0), got (%d,%d)", pt.X, pt.Y)
	}
}

// Enemy cells of other players are valid targets, own cells are not.
func TestDecide_IgnoresOwnAndNonAdjacentCells(t *testing.T) {
	o := obs(10, 10, 5,
		cell(5, 5, "p01", 10),
		cell(0, 0, "p02", 1), // far away, must not be targeted
		cell(4, 5, "p01", 9), // own cell, must not be attacked
	)
	got := newTestStrategy().Decide(o)
	if got.Type != "fortify" {
		t.Fatalf("expected fortify (no adjacent enemies/neutrals), got %+v", got)
	}
	pt := mustTarget(t, got)
	if pt.X != 4 || pt.Y != 5 {
		t.Errorf("expected fortify of weakest owned (4,5), got (%d,%d)", pt.X, pt.Y)
	}
}
