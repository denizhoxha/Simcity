package agents

import "testing"

// Issue #2 + gap 2: unused section shares are redistributed to the
// sections that overflow, in the order private, public, notes; a section
// never gets more than its demand, and the carryover share joins the
// release step: what it does not use (feature off, no entries, or demand
// below the share) is released like the others.
func TestAllocateBudgetShares(t *testing.T) {
	pb := DefaultPromptBudget() // .30 private, .45 public, .15 notes, .10 carryover

	// remainder 1000: shares are priv 300, pub 450, notes 150, carry 100.
	// Carryover off (demand 0): its whole share joins the release.
	// Private over demand, public and notes under -> everything not
	// needed goes to private (its demand is 2000, above the whole pool).
	priv, pub, notes, carry := allocateBudgetShares(pb, 1000, 2000, 100, 0, 100, 0)
	if priv != 900 || pub != 100 || notes != 0 || carry != 0 {
		t.Fatalf("allocate = %d/%d/%d/%d, want 900/100/0/0 (carryover share released)", priv, pub, notes, carry)
	}

	// Private AND public over demand: private is served first and takes
	// the whole release (100 carryover + 150 notes), public keeps its
	// share, notes get nothing.
	priv, pub, notes, carry = allocateBudgetShares(pb, 1000, 2000, 2000, 0, 100, 0)
	if priv != 550 || pub != 450 || notes != 0 || carry != 0 {
		t.Fatalf("allocate = %d/%d/%d/%d, want 550/450/0/0 (private first)", priv, pub, notes, carry)
	}

	// Everything under demand: each section keeps exactly what it needs;
	// the unused remainder stays unallocated (it goes to the tail offer).
	priv, pub, notes, carry = allocateBudgetShares(pb, 1000, 10, 20, 30, 100, 0)
	if priv != 10 || pub != 20 || notes != 30 || carry != 0 {
		t.Fatalf("allocate = %d/%d/%d/%d, want 10/20/30/0", priv, pub, notes, carry)
	}

	// A section never receives more than what is released: notes take the
	// full release (200 priv + 430 pub + 100 carryover) on top of their
	// share.
	priv, pub, notes, carry = allocateBudgetShares(pb, 1000, 100, 20, 5000, 100, 0)
	if priv != 100 || pub != 20 || notes != 880 || carry != 0 {
		t.Fatalf("allocate = %d/%d/%d/%d, want 100/20/880/0", priv, pub, notes, carry)
	}

	// Carryover ON with entries below its share: it keeps its demand and
	// releases the rest of the share; the release (60 + notes' 150) goes
	// to the over-demand private section first.
	// carryShare 100, demand 40 -> carry 40, priv 300+210.
	priv, pub, notes, carry = allocateBudgetShares(pb, 1000, 2000, 2000, 0, 100, 40)
	if priv != 510 || pub != 450 || notes != 0 || carry != 40 {
		t.Fatalf("allocate = %d/%d/%d/%d, want 510/450/0/40", priv, pub, notes, carry)
	}

	// Carryover ON over its share: it keeps min(share, demand) and
	// nothing is released from it.
	priv, pub, notes, carry = allocateBudgetShares(pb, 1000, 2000, 2000, 5000, 100, 5000)
	if priv != 300 || pub != 450 || notes != 150 || carry != 100 {
		t.Fatalf("allocate = %d/%d/%d/%d, want 300/450/150/100", priv, pub, notes, carry)
	}

	// Deterministic: the same inputs give the same result.
	for i := 0; i < 10; i++ {
		a, b, c, d := allocateBudgetShares(pb, 1000, 2000, 100, 0, 100, 0)
		if a != 900 || b != 100 || c != 0 || d != 0 {
			t.Fatalf("non-deterministic allocation: %d/%d/%d/%d", a, b, c, d)
		}
	}
}
