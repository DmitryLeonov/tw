package game

import (
	"strings"
	"testing"
)

// Operator name reservations (audit #238): POST /api/v1/remove drops a
// participant and reserves its name, so the removed client's reconnect
// re-join cannot register a fresh player under the same name until the
// match is fully restarted. The reference clients treat the verdict text
// as fatal (twclients/AGENTS §13.2), so the wording is part of the
// contract and is pinned here.

func TestRemovePlayerReserved_ReservesNameUntilReset(t *testing.T) {
	e := newTestEngine(t)

	victim, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	if !e.RemovePlayerReserved(victim.ID) {
		t.Fatal("expected RemovePlayerReserved to report the removal")
	}
	if e.RemovePlayerReserved(victim.ID) {
		t.Error("a second removal of the same id must report false")
	}

	// The slot is free but the name is not: a plain join of another name
	// succeeds, the reserved name is refused with the client-matched text.
	if _, err := e.Join("Mallory"); err != nil {
		t.Fatalf("a different name must still be able to join: %v", err)
	}
	_, err = e.Join("Alice")
	if err == nil {
		t.Fatal("the reserved name must not be able to re-register")
	}
	if !strings.Contains(err.Error(), "removed by the operator") {
		t.Errorf("verdict must carry the fatal marker the reference clients match, got: %v", err)
	}

	// The full restart behind StopGame is the end of the reservation
	// window (twserver/AGENTS §15.7).
	e.Reset()
	if _, err := e.Join("Alice"); err != nil {
		t.Errorf("Reset must lift the reservation: %v", err)
	}
}

func TestRemovePlayer_PlainVariantDoesNotReserve(t *testing.T) {
	e := newTestEngine(t)

	// The plain variant is the registration-rollback path (bot startup) —
	// there the name was never an operator removal and must stay free.
	p, err := e.Join("Bob")
	if err != nil {
		t.Fatalf("join Bob: %v", err)
	}
	if !e.RemovePlayer(p.ID) {
		t.Fatal("expected RemovePlayer to report the removal")
	}
	if _, err := e.Join("Bob"); err != nil {
		t.Errorf("RemovePlayer must not reserve the name: %v", err)
	}
}

func TestReservedName_CyrillicNameIsReservedLikeAnyOther(t *testing.T) {
	e := newTestEngine(t)

	// Names are opaque UTF-8 strings for the engine (only control runes and
	// length are checked), so the reservation matches a Cyrillic name by
	// exact bytes just like an ASCII one.
	victim, err := e.Join("Алиса")
	if err != nil {
		t.Fatalf("join Алиса: %v", err)
	}
	if !e.RemovePlayerReserved(victim.ID) {
		t.Fatal("expected RemovePlayerReserved to report the removal")
	}
	if _, err := e.Join("Алиса"); err == nil || !strings.Contains(err.Error(), "removed by the operator") {
		t.Fatalf("reserved Cyrillic name must answer the operator verdict: %v", err)
	}
	// A visually close but byte-distinct name is a different name — same
	// rule as the duplicate-name policy (case and spelling are significant).
	if _, err := e.Join("алиса"); err != nil {
		t.Errorf("a byte-distinct name must still register: %v", err)
	}
}

func TestReservedName_JoinStillReportsDuplicatesFirst(t *testing.T) {
	e := newTestEngine(t)

	// A reservation can never coexist with a live player of the same name
	// (the reservation is made when that player is removed), but the order
	// of the checks is pinned anyway: an in-roster name answers the
	// "already registered" verdict, not the operator one.
	alice, err := e.Join("Alice")
	if err != nil {
		t.Fatalf("join Alice: %v", err)
	}
	if _, err := e.Join("Alice"); err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("duplicate name while in roster: expected the already-registered verdict, got %v", err)
	}
	// And the reservation verdict is distinct from the duplicate one.
	e.RemovePlayerReserved(alice.ID)
	if _, err := e.Join("Alice"); err == nil || strings.Contains(err.Error(), "already registered") {
		t.Fatalf("reserved name must answer the operator verdict, not the duplicate one: %v", err)
	}
}
